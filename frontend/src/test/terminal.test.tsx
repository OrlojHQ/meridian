import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
  terminalDispose: vi.fn(),
  inputDispose: vi.fn(),
  fit: vi.fn(),
  socketSend: vi.fn(),
  socketClose: vi.fn(),
  observerDisconnect: vi.fn(),
  observerCallback: undefined as ResizeObserverCallback | undefined,
  options: undefined as Record<string, unknown> | undefined,
}));

vi.mock("@xterm/xterm", () => ({
  Terminal: class {
    cols = 80;
    rows = 24;
    options: Record<string, unknown>;
    constructor(options?: Record<string, unknown>) {
      this.options = options ?? {};
      mocks.options = this.options;
    }
    loadAddon() {}
    open() {}
    onData() {
      return { dispose: mocks.inputDispose };
    }
    write() {}
    dispose() {
      mocks.terminalDispose();
    }
  },
}));

vi.mock("@xterm/addon-fit", () => ({
  FitAddon: class {
    fit() {
      mocks.fit();
    }
  },
}));

vi.mock("@xterm/addon-webgl", () => ({
  WebglAddon: class {
    onContextLoss() {}
    dispose() {}
  },
}));

import { api } from "../api/client";
import {
  TerminalView,
  terminalSocketURL,
  terminalTextMetrics,
  terminalTheme,
  ticketExpired,
} from "../components/Terminal";

class FakeResizeObserver {
  constructor(callback: ResizeObserverCallback) {
    mocks.observerCallback = callback;
  }
  observe() {}
  unobserve() {}
  disconnect() {
    mocks.observerDisconnect();
  }
}

class FakeWebSocket {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSING = 2;
  static readonly CLOSED = 3;
  readonly CONNECTING = 0;
  readonly OPEN = 1;
  readonly CLOSING = 2;
  readonly CLOSED = 3;
  readyState = FakeWebSocket.OPEN;
  binaryType: BinaryType = "blob";
  listeners = new Map<string, Array<EventListener>>();

  constructor(_url: string | URL) {}

  addEventListener(name: string, listener: EventListener) {
    const values = this.listeners.get(name) ?? [];
    values.push(listener);
    this.listeners.set(name, values);
    if (name === "open") queueMicrotask(() => listener(new Event("open")));
  }
  removeEventListener() {}
  dispatchEvent() {
    return true;
  }
  send(value: string | ArrayBufferLike | Blob | ArrayBufferView) {
    mocks.socketSend(value);
  }
  close() {
    this.readyState = FakeWebSocket.CLOSED;
    mocks.socketClose();
  }
}

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", FakeResizeObserver);
  vi.stubGlobal("WebSocket", FakeWebSocket);
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("terminal ticket scope", () => {
  it("detects expiry and rejects cross-origin or cross-Run paths", () => {
    expect(
      ticketExpired({
        ticket: "secret",
        expiresAt: "2026-08-23T00:00:00Z",
        webSocketPath: "/runs/run-1/attach",
      }, Date.parse("2026-08-23T00:00:01Z")),
    ).toBe(true);
    expect(() =>
      terminalSocketURL(
        {
          ticket: "secret",
          expiresAt: "2099-01-01T00:00:00Z",
          webSocketPath: "https://attacker.example/runs/run-1/attach",
        },
        "run-1",
      ),
    ).toThrow(/invalid WebSocket path/);
    expect(() =>
      terminalSocketURL(
        {
          ticket: "secret",
          expiresAt: "2099-01-01T00:00:00Z",
          webSocketPath: "/runs/run-2/attach",
        },
        "run-1",
      ),
    ).toThrow(/invalid WebSocket path/);
    expect(
      terminalSocketURL({
        ticket: "secret",
        expiresAt: "2099-01-01T00:00:00Z",
        webSocketPath: "/capsules/capsule-1/shell/attach",
      }),
    ).toContain("/capsules/capsule-1/shell/attach");
  });
});

it("does not reconnect when a terminal attach is permanently unavailable", async () => {
  const attach = vi.spyOn(api, "attachTicket").mockRejectedValue({
    error: { code: "not_found", message: "This run has no terminal." },
  });
  render(<TerminalView runId="run-1" reconnect={true} supported={true} />);
  expect(await screen.findByRole("status")).toHaveTextContent("Terminal unavailable");
  await new Promise((resolve) => setTimeout(resolve, 1200));
  expect(attach).toHaveBeenCalledTimes(1);
  expect(screen.getByText("This session has no terminal to attach.")).toBeInTheDocument();
});

it("refits on every size change but sends the PTY one resize once it settles", async () => {
  vi.spyOn(api, "attachTicket").mockResolvedValue({
    ticket: "a".repeat(43),
    expiresAt: "2099-01-01T00:00:00Z",
    webSocketPath: "/runs/run-1/attach",
  });
  render(<TerminalView runId="run-1" reconnect={true} supported={true} />);
  await waitFor(() => expect(mocks.socketSend).toHaveBeenCalled());
  const fits = mocks.fit.mock.calls.length;
  const sends = mocks.socketSend.mock.calls.length;
  for (let index = 0; index < 5; index += 1) {
    mocks.observerCallback?.([], {} as ResizeObserver);
  }
  await waitFor(() => expect(mocks.fit).toHaveBeenCalledTimes(fits + 1));
  expect(mocks.socketSend).toHaveBeenCalledTimes(sends);
  await waitFor(() => expect(mocks.socketSend).toHaveBeenCalledTimes(sends + 1));
  expect(mocks.socketSend).toHaveBeenLastCalledWith(
    JSON.stringify({ type: "resize", columns: 80, rows: 24 }),
  );
});

it("uses the compact mono metrics and refits after opening", async () => {
  document.documentElement.style.fontSize = "16px";
  document.documentElement.style.setProperty(
    "--font-mono",
    '"JetBrains Mono", ui-monospace, monospace',
  );
  document.documentElement.style.setProperty("--text-sm", "0.8125rem");
  document.documentElement.style.setProperty("--text-xs", "0.75rem");
  document.documentElement.style.setProperty("--leading-tight", "1.2");
  document.documentElement.style.setProperty("--terminal", "#0c100e");
  document.documentElement.style.setProperty("--terminal-text", "#d7e0d8");
  vi.spyOn(api, "attachTicket").mockResolvedValue({
    ticket: "a".repeat(43),
    expiresAt: "2099-01-01T00:00:00Z",
    webSocketPath: "/runs/run-1/attach",
  });
  render(<TerminalView runId="run-1" reconnect={true} supported={true} />);
  await waitFor(() => expect(mocks.socketSend).toHaveBeenCalled());
  expect(mocks.options).toMatchObject({
    fontFamily: '"JetBrains Mono", ui-monospace, monospace',
    fontSize: 13,
    lineHeight: 1.2,
    theme: terminalTheme(),
  });
  expect(terminalTextMetrics().fontSize).toBe(13);
  expect(mocks.fit).toHaveBeenCalled();
  expect(document.querySelector(".terminal-frame")).toBeInTheDocument();
});

it.each([{ key: " " }, { key: "\u00a0", code: "Space" }])("reserves the exit chord ($key) but passes Tab to the terminal", (space) => {
  vi.spyOn(api, "attachTicket").mockReturnValue(new Promise(() => {}));
  render(
    <article className="capsule-workspace">
      <button role="tab" aria-selected="true">CLI</button>
      <TerminalView runId="run-1" reconnect supported />
    </article>,
  );
  const input = document.createElement("textarea");
  document.querySelector(".terminal-frame")!.append(input);
  input.focus();
  const forwarded = vi.fn();
  input.addEventListener("keydown", forwarded);
  expect(screen.getByText(/Ctrl\+Shift\+Space/)).toBeInTheDocument();
  fireEvent.keyDown(input, { key: "Tab" });
  expect(input).toHaveFocus();
  fireEvent.keyDown(input, { ...space, ctrlKey: true, shiftKey: true });
  expect(forwarded).toHaveBeenCalledTimes(1);
  expect(screen.getByRole("tab")).toHaveFocus();
});

it("fits, resizes, and disposes every terminal resource", async () => {
  vi.spyOn(api, "attachTicket").mockResolvedValue({
    ticket: "a".repeat(43),
    expiresAt: "2099-01-01T00:00:00Z",
    webSocketPath: "/runs/run-1/attach",
  });
  const view = render(
    <TerminalView
      runId="run-1"
      reconnect={true}
      supported={true}
    />,
  );
  await waitFor(() => expect(mocks.socketSend).toHaveBeenCalled());
  mocks.observerCallback?.([], {} as ResizeObserver);
  await waitFor(() => expect(mocks.fit).toHaveBeenCalledTimes(2));
  expect(mocks.socketSend).toHaveBeenCalledWith(
    JSON.stringify({ type: "resize", columns: 80, rows: 24 }),
  );
  expect(screen.getByRole("status")).toHaveTextContent("Connected");
  expect(screen.queryByText(/Cursor \d+/)).not.toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Detach" })).not.toBeInTheDocument();
  view.unmount();
  expect(mocks.observerDisconnect).toHaveBeenCalledOnce();
  expect(mocks.inputDispose).toHaveBeenCalledOnce();
  expect(mocks.socketClose).toHaveBeenCalledOnce();
  expect(mocks.terminalDispose).toHaveBeenCalledOnce();
});
