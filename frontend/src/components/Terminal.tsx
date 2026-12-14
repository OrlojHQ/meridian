import { FitAddon } from "@xterm/addon-fit";
import { WebglAddon } from "@xterm/addon-webgl";
import { Terminal } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import { useEffect, useId, useLayoutEffect, useRef, useState } from "react";

import { api, normalizeAPIError } from "../api/client";
import type { AttachTicket } from "../api/generated/types.gen";

type TerminalStatus =
  | "connecting"
  | "attached"
  | "reconnecting"
  | "closed"
  | "expired"
  | "unavailable"
  | "exited";

const terminalStatusLabel: Record<TerminalStatus, string> = {
  connecting: "Connecting…",
  attached: "Connected",
  reconnecting: "Reconnecting…",
  closed: "Connection closed",
  expired: "Connection expired",
  unavailable: "Terminal unavailable",
  exited: "Shell exited",
};

const permanentCodes = new Set([
  "not_found",
  "attach_unavailable",
  "shell_unavailable",
  "unsupported",
  "illegal_transition",
]);

const compactFontSize = 13;
const compactLineHeight = 1.2;

function cssPx(value: string, rootPx: number) {
  const trimmed = value.trim();
  const size = Number.parseFloat(trimmed);
  if (!Number.isFinite(size) || size <= 0) return undefined;
  if (trimmed.endsWith("rem") || trimmed.endsWith("em")) return size * rootPx;
  return size;
}

// xterm paints with canvas, which does not resolve CSS variables. The stack
// is the computed --font-mono value so the app mono face stays first.
export function terminalTextMetrics(
  styles = getComputedStyle(document.documentElement),
) {
  const rootPx = Number.parseFloat(styles.fontSize) || 16;
  const small = cssPx(styles.getPropertyValue("--text-sm"), rootPx);
  const mono = cssPx(styles.getPropertyValue("--text-xs"), rootPx);
  const preferred = small ?? mono ?? compactFontSize;
  // Compact at the default 16px root; the Appearance font size scales it.
  const scale = rootPx / 16;
  const fontSize = Math.min(Math.round(13 * scale), Math.max(Math.round(12 * scale), Math.round(preferred)));
  const leading = Number.parseFloat(styles.getPropertyValue("--leading-tight"));
  const lineHeight =
    Number.isFinite(leading) && leading >= 1.2 && leading <= 1.3
      ? leading
      : compactLineHeight;
  const family = styles.getPropertyValue("--font-mono").trim();
  return {
    fontFamily: family || "ui-monospace, SFMono-Regular, Menlo, Consolas, monospace",
    fontSize,
    lineHeight,
  };
}

export function terminalTheme(styles = getComputedStyle(document.documentElement)) {
  const background = styles.getPropertyValue("--terminal").trim() || "#121614";
  const foreground = styles.getPropertyValue("--terminal-text").trim() || "#e7eee9";
  return { background, foreground, cursor: foreground };
}

export function ticketExpired(ticket: AttachTicket, now = Date.now()) {
  return Date.parse(ticket.expiresAt) <= now;
}

export function terminalSocketURL(ticket: AttachTicket, runId?: string) {
  const base = new URL(api.baseUrl);
  const target = new URL(ticket.webSocketPath, base);
  const expectedPath = runId
    ? `/runs/${encodeURIComponent(runId)}/attach`
    : undefined;
  const shell = /^\/capsules\/[^/]+\/shell\/attach$/.test(target.pathname);
  if (
    target.origin !== base.origin ||
    !(target.pathname.startsWith("/runs/") || shell) ||
    (expectedPath !== undefined && !shell && target.pathname !== expectedPath)
  ) {
    throw new Error("Attach ticket returned an invalid WebSocket path");
  }
  target.protocol = target.protocol === "https:" ? "wss:" : "ws:";
  target.searchParams.set("ticket", ticket.ticket);
  return target.toString();
}

interface TerminalViewProps {
  runId?: string;
  reconnect: boolean;
  supported: boolean;
  /** When set, this mints the attach ticket instead of the harness Run. */
  requestTicket?: (signal: AbortSignal) => Promise<AttachTicket>;
  /** After the shell exits, offer another one instead of reconnecting. */
  restartable?: boolean;
  label?: string;
}

export function TerminalView({
  runId,
  reconnect,
  supported,
  requestTicket,
  restartable = false,
  label = "Run terminal",
}: TerminalViewProps) {
  const hostRef = useRef<HTMLDivElement>(null);
  const hintId = useId();
  const cursorRef = useRef(0);
  const activeRef = useRef(true);
  const socketRef = useRef<WebSocket | null>(null);
  const reconnectRef = useRef(reconnect);
  useLayoutEffect(() => {
    reconnectRef.current = reconnect;
  }, [reconnect]);
  const [status, setStatus] = useState<TerminalStatus>("connecting");
  const [gap, setGap] = useState<number>();
  const [generation, setGeneration] = useState(0);

  // react-doctor-disable-next-line react-doctor/effect-needs-cleanup -- WebSocket is created after async ticket fetch inside connect(); cleanup aborts, clears timers/RAF, and closes activeSocket.
  useEffect(() => {
    if (!supported || !hostRef.current) {
      setStatus("closed");
      return;
    }

    activeRef.current = true;
    let currentStatus: TerminalStatus = "connecting";
    const updateStatus = (next: TerminalStatus) => {
      currentStatus = next;
      setStatus(next);
    };
    const terminal = new Terminal({
      cursorBlink: true,
      convertEol: false,
      customGlyphs: true,
      scrollback: 2_000,
      ...terminalTextMetrics(),
      theme: terminalTheme(),
    });
    const fit = new FitAddon();
    terminal.loadAddon(fit);
    terminal.open(hostRef.current);
    terminal.textarea?.setAttribute("aria-describedby", hintId);
    terminal.textarea?.setAttribute("aria-keyshortcuts", "Control+Shift+Space");
    // Colors, the code font, and the font size can change in Settings.
    const applyTheme = () => {
      terminal.options.theme = terminalTheme();
      const metrics = terminalTextMetrics();
      if (metrics.fontFamily === terminal.options.fontFamily && metrics.fontSize === terminal.options.fontSize) return;
      terminal.options.fontFamily = metrics.fontFamily;
      terminal.options.fontSize = metrics.fontSize;
      fit.fit();
      sendResize();
    };
    document.documentElement.addEventListener("meridian-theme", applyTheme);
    let webgl: WebglAddon | undefined;
    try {
      webgl = new WebglAddon();
      terminal.loadAddon(webgl);
      webgl.onContextLoss(() => {
        webgl?.dispose();
        webgl = undefined;
      });
    } catch {
      webgl?.dispose();
      webgl = undefined;
    }
    fit.fit();

    let timer: number | undefined;
    let currentController: AbortController | undefined;
    let activeSocket: WebSocket | null = null;
    const sendResize = () => {
      const socket = socketRef.current;
      if (socket?.readyState === WebSocket.OPEN) {
        socket.send(
          JSON.stringify({
            type: "resize",
            columns: terminal.cols,
            rows: terminal.rows,
          }),
        );
      }
    };
    // Refit at most once per animation frame and send the PTY one resize after
    // the size settles, so dragging the panel edge does not refit synchronously
    // on every observer callback or resize the PTY on every frame.
    let fitRaf: number | undefined;
    let resizeTimer: number | undefined;
    const resizeObserver = new ResizeObserver(() => {
      if (fitRaf === undefined) {
        fitRaf = window.requestAnimationFrame(() => {
          fitRaf = undefined;
          if (activeRef.current) fit.fit();
        });
      }
      if (resizeTimer !== undefined) window.clearTimeout(resizeTimer);
      resizeTimer = window.setTimeout(() => {
        resizeTimer = undefined;
        sendResize();
      }, 100);
    });
    resizeObserver.observe(hostRef.current);
    const input = terminal.onData((value) => {
      const socket = socketRef.current;
      if (socket?.readyState === WebSocket.OPEN) {
        socket.send(new TextEncoder().encode(value));
      }
    });

    const connect = async () => {
      if (!activeRef.current) return;
      updateStatus(cursorRef.current > 0 ? "reconnecting" : "connecting");
      currentController = new AbortController();
      try {
        const ticket = requestTicket
          ? await requestTicket(currentController.signal)
          : await api.attachTicket(runId ?? "", cursorRef.current, currentController.signal);
        if (!activeRef.current) return;
        if (ticketExpired(ticket)) {
          updateStatus("expired");
          if (reconnectRef.current) timer = window.setTimeout(connect, 500);
          return;
        }
        const socket = new WebSocket(terminalSocketURL(ticket, runId));
        socket.binaryType = "arraybuffer";
        if (activeSocket && activeSocket.readyState < WebSocket.CLOSING) {
          activeSocket.close(1000, "terminal reconnected");
        }
        activeSocket = socket;
        socketRef.current = socket;
        socket.addEventListener("open", () => {
          if (!activeRef.current) return;
          updateStatus("attached");
          sendResize();
        });
        socket.addEventListener("message", async (event) => {
          if (!activeRef.current) return;
          if (event.data instanceof ArrayBuffer) {
            terminal.write(new Uint8Array(event.data));
            return;
          }
          if (event.data instanceof Blob) {
            terminal.write(new Uint8Array(await event.data.arrayBuffer()));
            return;
          }
          if (typeof event.data !== "string") return;
          try {
            const frame = JSON.parse(event.data) as {
              sequence?: number;
              type?: string;
              data?: string;
            };
            if (frame.type === "exit") {
              updateStatus("exited");
              socket.close(1000, "shell exited");
              return;
            }
            if (frame.type === "gap") {
              setGap(frame.sequence ?? cursorRef.current);
              return;
            }
            if (frame.sequence && frame.sequence > cursorRef.current) {
              cursorRef.current = frame.sequence;
            }
            if (frame.data) {
              const raw = atob(frame.data);
              const bytes = Uint8Array.from(raw, (character) =>
                character.charCodeAt(0),
              );
              terminal.write(bytes);
            }
          } catch {
            socket.close(1002, "invalid control frame");
          }
        });
        socket.addEventListener("close", () => {
          if (activeSocket === socket) activeSocket = null;
          if (socketRef.current === socket) socketRef.current = null;
          if (!activeRef.current) return;
          if (currentStatus === "exited" || currentStatus === "unavailable") return;
          if (reconnectRef.current) {
            updateStatus("reconnecting");
            timer = window.setTimeout(connect, 1_000);
          } else {
            updateStatus("closed");
          }
        });
        socket.addEventListener("error", () => socket.close());
      } catch (error) {
        if (!activeRef.current) return;
        const normalized = normalizeAPIError(error);
        if (permanentCodes.has(normalized.code) || normalized.status === 404) {
          updateStatus("unavailable");
          return;
        }
        if (reconnectRef.current) {
          updateStatus("reconnecting");
          timer = window.setTimeout(connect, 1_000);
        } else {
          updateStatus("closed");
        }
      }
    };

    void connect();
    return () => {
      activeRef.current = false;
      if (timer !== undefined) window.clearTimeout(timer);
      if (fitRaf !== undefined) window.cancelAnimationFrame(fitRaf);
      if (resizeTimer !== undefined) window.clearTimeout(resizeTimer);
      currentController?.abort();
      resizeObserver.disconnect();
      document.documentElement.removeEventListener("meridian-theme", applyTheme);
      input.dispose();
      const socket = activeSocket ?? socketRef.current;
      activeSocket = null;
      socketRef.current = null;
      if (socket && socket.readyState < WebSocket.CLOSING) {
        socket.close(1000, "terminal unmounted");
      }
      terminal.dispose();
    };
  }, [generation, hintId, requestTicket, restartable, runId, supported]);

  if (!supported) {
    return (
      <section className="notice" aria-label="Terminal unavailable">
        Terminal attachment is unsupported by this provider.
      </section>
    );
  }

  return (
    <section className="terminal-view" aria-label={label} tabIndex={-1}
      onKeyDownCapture={(event) => {
        // Capture before xterm forwards the chord to the PTY. Ordinary Tab
        // and Escape must still work in shells and terminal editors.
        if ((event.key !== " " && event.code !== "Space") ||
            !event.ctrlKey || !event.shiftKey || event.altKey || event.metaKey) return;
        event.preventDefault();
        event.stopPropagation();
        const view = event.currentTarget;
        const group = view.closest(".capsule-workspace, .context-panel");
        const tab = group?.querySelector<HTMLElement>('[role="tab"][aria-selected="true"]');
        tab?.focus();
        if (view.contains(document.activeElement)) {
          (group?.querySelector<HTMLElement>(".capsule-title") ?? document.getElementById("content") ?? view).focus();
        }
      }}
    >
      <div className="terminal-toolbar">
        <span role="status">{terminalStatusLabel[status]}</span>
        {status === "exited" && restartable && (
          <button type="button" onClick={() => setGeneration((value) => value + 1)}>
            New shell
          </button>
        )}
        {status === "unavailable" && (
          <span>This session has no terminal to attach.</span>
        )}
      </div>
      {gap !== undefined && (
        <p className="warning" role="alert">
          Terminal replay gap before cursor {gap}. Earlier PTY bytes are no longer
          available.
        </p>
      )}
      <div className="terminal-host">
        <span className="terminal-focus-hint" id={hintId}>Ctrl+Shift+Space to leave terminal</span>
        <div ref={hostRef} className="terminal-frame" />
      </div>
      <p className="sensitive-note">
        PTY bytes are displayed in memory only and are never logged or persisted by
        this interface.
      </p>
    </section>
  );
}
