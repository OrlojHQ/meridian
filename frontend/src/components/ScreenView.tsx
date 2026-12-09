import RFB from "@novnc/novnc";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useRef, useState } from "react";

import { api, normalizeAPIError } from "../api/client";
import type { AttachTicket, Capsule } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { ProofOfWorkGallery } from "./ProofOfWorkGallery";
import { safeInline } from "./threadText";
import { Badge } from "./ui/Badge";

type ScreenMode = "view" | "control";
type ConnectionState = "idle" | "connecting" | "connected" | "disconnected" | "conflict";

// screenSocketURL builds the RFB WebSocket URL from an attach ticket. The
// ticket's path must stay on the Station's own origin and name this Capsule's
// screen attach endpoint, so a tampered response cannot redirect the socket.
export function screenSocketURL(ticket: AttachTicket, capsuleId: string): string {
  const base = new URL(api.baseUrl);
  const target = new URL(ticket.webSocketPath, base);
  if (
    target.origin !== base.origin ||
    target.pathname !== `/capsules/${encodeURIComponent(capsuleId)}/screen/attach` ||
    target.search !== "" ||
    target.hash !== ""
  ) {
    throw new Error("Screen ticket returned an invalid WebSocket path");
  }
  target.protocol = target.protocol === "https:" ? "wss:" : "ws:";
  target.searchParams.set("ticket", ticket.ticket);
  return target.toString();
}

export function ScreenView({
  capsule,
  supported,
}: {
  capsule: Capsule;
  supported: boolean;
}) {
  const queryClient = useQueryClient();
  const screenQuery = useQuery({
    ...queries.capsuleScreen(capsule.id),
    enabled: supported && capsule.state === "Ready",
  });
  const portsQuery = useQuery({
    ...queries.previewPorts(capsule.id),
    enabled: supported && capsule.state === "Ready",
  });

  const [mode, setMode] = useState<ScreenMode>("view");
  const [takeoverNonce, setTakeoverNonce] = useState(0);
  // A forced takeover applies to the next connection only. It is a ref, not
  // state, so clearing it after connecting does not reconnect (and so drop)
  // the session it just took over.
  const takeoverRef = useRef(false);
  const [connState, setConnState] = useState<ConnectionState>("idle");
  const [connError, setConnError] = useState<string | null>(null);
  const [recordElapsed, setRecordElapsed] = useState(0);

  const canvasHostRef = useRef<HTMLDivElement | null>(null);
  const rfbRef = useRef<RFB | null>(null);

  const status = screenQuery.data;
  const isActive = status?.state === "active";
  const isStarting = status?.state === "starting";
  const isRecording = status?.recording === true;

  const invalidateScreen = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ["capsule-screen", capsule.id] });
  }, [capsule.id, queryClient]);

  const invalidateMedia = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ["capsule-media", capsule.id] });
  }, [capsule.id, queryClient]);

  const startMutation = useMutation({
    mutationFn: (initialUrl?: string) => api.startCapsuleScreen(capsule.id, initialUrl),
    onSuccess: (next) => {
      queryClient.setQueryData(["capsule-screen", capsule.id], next);
      setConnError(null);
    },
  });

  const stopMutation = useMutation({
    mutationFn: () => api.stopCapsuleScreen(capsule.id),
    onSuccess: (next) => {
      if (rfbRef.current) {
        try {
          rfbRef.current.disconnect();
        } catch {
          // ignore disconnect errors during shutdown
        }
        rfbRef.current = null;
      }
      queryClient.setQueryData(["capsule-screen", capsule.id], next);
      setConnState("idle");
      setMode("view");
    },
  });

  const screenshotMutation = useMutation({
    mutationFn: () => api.captureCapsuleScreenshot(capsule.id),
    onSuccess: () => {
      invalidateMedia();
    },
  });

  const startRecMutation = useMutation({
    mutationFn: () => api.startCapsuleRecording(capsule.id),
    onSuccess: (next) => {
      queryClient.setQueryData(["capsule-screen", capsule.id], next);
      setRecordElapsed(0);
    },
  });

  const stopRecMutation = useMutation({
    mutationFn: () => api.stopCapsuleRecording(capsule.id),
    onSuccess: () => {
      invalidateScreen();
      invalidateMedia();
      setRecordElapsed(0);
    },
  });

  // Track recording elapsed seconds up to the 60s hard cap.
  useEffect(() => {
    if (!isRecording) {
      setRecordElapsed(0);
      return;
    }
    const timer = window.setInterval(() => {
      setRecordElapsed((prev) => Math.min(60, prev + 1));
    }, 1000);
    return () => window.clearInterval(timer);
  }, [isRecording]);

  // Connect/reconnect noVNC RFB whenever the screen is active or mode/takeover changes.
  // react-doctor-disable-next-line react-doctor/effect-needs-cleanup -- RFB listeners are attached after the async ticket fetch; cleanup aborts, removes both listeners, and disconnects activeRfb.
  useEffect(() => {
    if (!supported || capsule.state !== "Ready" || !isActive) {
      if (rfbRef.current) {
        try {
          rfbRef.current.disconnect();
        } catch {
          // ignore
        }
        rfbRef.current = null;
      }
      setConnState("idle");
      return;
    }

    const host = canvasHostRef.current;
    if (!host) return;

    const controller = new AbortController();
    let activeRfb: RFB | null = null;
    let onConnect: (() => void) | null = null;
    let onDisconnect: ((event: Event) => void) | null = null;
    let disposed = false;

    setConnState("connecting");
    setConnError(null);
    const takeover = mode === "control" && takeoverRef.current;
    takeoverRef.current = false;

    api
      .screenTicket(capsule.id, mode, takeover, controller.signal)
      .then((ticket) => {
        if (disposed || !canvasHostRef.current) return;
        const wsURL = screenSocketURL(ticket, capsule.id);
        activeRfb = new RFB(canvasHostRef.current, wsURL, {
          shared: true,
          wsProtocols: ["binary"],
        });
        activeRfb.scaleViewport = true;
        activeRfb.resizeSession = false;
        activeRfb.viewOnly = mode === "view";
        activeRfb.background = "#121614";
        activeRfb.focusOnClick = mode === "control";

        onConnect = () => {
          if (disposed) return;
          setConnState("connected");
          setConnError(null);
          invalidateScreen();
        };
        onDisconnect = (event: Event) => {
          if (disposed) return;
          const detail = (event as CustomEvent<{ clean?: boolean }>).detail;
          if (mode === "control" && !detail?.clean) {
            setConnState("conflict");
            setConnError("Control session ended or another viewer holds control.");
          } else {
            setConnState("disconnected");
          }
          invalidateScreen();
        };

        activeRfb.addEventListener("connect", onConnect);
        activeRfb.addEventListener("disconnect", onDisconnect);

        rfbRef.current = activeRfb;
      })
      .catch((err) => {
        if (disposed || controller.signal.aborted) return;
        const normalized = normalizeAPIError(err);
        setConnState(normalized.code === "conflict" ? "conflict" : "disconnected");
        setConnError(normalized.message);
      });

    return () => {
      disposed = true;
      controller.abort();
      if (activeRfb) {
        if (onConnect) activeRfb.removeEventListener("connect", onConnect);
        if (onDisconnect) activeRfb.removeEventListener("disconnect", onDisconnect);
        try {
          activeRfb.disconnect();
        } catch {
          // ignore
        }
      }
      if (rfbRef.current === activeRfb) {
        rfbRef.current = null;
      }
    };
  }, [capsule.id, capsule.state, isActive, mode, supported, takeoverNonce, invalidateScreen]);

  if (!supported) {
    return (
      <div className="tool-pane-content">
        <p className="tool-empty">
          Browser Screen is not configured on this Station. Start <code>meridiand</code> with{" "}
          <code>--screen-image</code> to enable ephemeral browser screens.
        </p>
      </div>
    );
  }

  if (capsule.state !== "Ready") {
    return (
      <div className="tool-pane-content">
        <p className="tool-empty">Browser Screen is available while the Capsule is Ready.</p>
        <ProofOfWorkGallery capsuleId={capsule.id} compact />
      </div>
    );
  }

  if (screenQuery.isPending) {
    return <p className="tool-loading" role="status">Checking screen status…</p>;
  }
  // Only a failed first load replaces the pane. A failed background poll
  // keeps the live canvas and shows a notice instead.
  if (screenQuery.isError && !screenQuery.data) {
    return (
      <p className="inline-error" role="alert">
        {normalizeAPIError(screenQuery.error).message}
      </p>
    );
  }
  const pollError = screenQuery.isError ? normalizeAPIError(screenQuery.error).message : null;
  const currentUrl = safeInline(status?.currentUrl ?? "");
  const lastError = safeInline(status?.lastError ?? "");

  const ports = portsQuery.data?.items ?? [];
  const mutError =
    startMutation.error ??
    stopMutation.error ??
    screenshotMutation.error ??
    startRecMutation.error ??
    stopRecMutation.error;

  const statusBadge = isRecording
    ? `Recording ${Math.floor(recordElapsed / 60)}:${String(recordElapsed % 60).padStart(2, "0")} / 1:00`
    : status?.agentDriving
      ? "Agent browsing…"
      : mode === "control" && connState === "connected"
        ? "In control"
        : isActive
          ? "Watching"
          : isStarting
            ? "Starting…"
            : "Asleep";

  return (
    <div className="tool-pane-content screen-pane">
      {!isActive && !isStarting ? (
        <div className="screen-asleep">
          <p className="tool-description">
            An isolated throwaway browser screen for inspecting web apps running inside this
            Capsule. Scales to zero automatically after 10 minutes idle.
          </p>
          {status?.state === "error" && lastError && (
            <p className="inline-error" role="alert">
              Last screen error: {lastError}
            </p>
          )}
          <div className="screen-launch-actions">
            <button
              type="button"
              className="primary-button"
              disabled={startMutation.isPending}
              onClick={() => startMutation.mutate(undefined)}
            >
              {startMutation.isPending ? "Starting browser screen…" : "Start Screen"}
            </button>
            {ports.map(({ port }) => (
              <button
                key={port}
                type="button"
                className="text-button"
                disabled={startMutation.isPending}
                onClick={() => startMutation.mutate(`http://127.0.0.1:${port}`)}
              >
                Open :{port}
              </button>
            ))}
          </div>
        </div>
      ) : (
        <>
          <div className="screen-toolbar" role="toolbar" aria-label="Browser screen controls">
            <div className="screen-toolbar-left">
              <Badge>{statusBadge}</Badge>
              {currentUrl && (
                <span className="screen-url mono" title={currentUrl}>
                  {currentUrl}
                </span>
              )}
              {ports.length > 0 && (
                <div className="screen-port-jumps" aria-label="Jump to preview port">
                  {ports.map(({ port }) => (
                    <button
                      key={port}
                      type="button"
                      className="text-button"
                      disabled={startMutation.isPending}
                      onClick={() => startMutation.mutate(`http://127.0.0.1:${port}`)}
                    >
                      :{port}
                    </button>
                  ))}
                </div>
              )}
            </div>

            <div className="screen-toolbar-right">
              <div className="screen-mode-toggle" role="group" aria-label="Interaction mode">
                <button
                  type="button"
                  className={mode === "view" ? "primary-button" : "text-button"}
                  aria-pressed={mode === "view"}
                  onClick={() => {
                    takeoverRef.current = false;
                    setMode("view");
                  }}
                >
                  Watch
                </button>
                <button
                  type="button"
                  className={mode === "control" ? "primary-button" : "text-button"}
                  aria-pressed={mode === "control"}
                  onClick={() => {
                    takeoverRef.current = false;
                    setMode("control");
                  }}
                >
                  Take Over
                </button>
              </div>

              <button
                type="button"
                className="text-button"
                disabled={!isActive || screenshotMutation.isPending}
                onClick={() => screenshotMutation.mutate()}
              >
                {screenshotMutation.isPending ? "Saving…" : "Screenshot"}
              </button>

              {isRecording ? (
                <button
                  type="button"
                  className="text-button danger"
                  disabled={stopRecMutation.isPending}
                  onClick={() => stopRecMutation.mutate()}
                >
                  {stopRecMutation.isPending
                    ? "Saving clip…"
                    : `Stop (${Math.floor(recordElapsed / 60)}:${String(recordElapsed % 60).padStart(2, "0")})`}
                </button>
              ) : (
                <button
                  type="button"
                  className="text-button"
                  disabled={!isActive || startRecMutation.isPending}
                  onClick={() => startRecMutation.mutate()}
                >
                  Record
                </button>
              )}

              <button
                type="button"
                className="text-button"
                disabled={stopMutation.isPending}
                onClick={() => stopMutation.mutate()}
              >
                Sleep
              </button>
            </div>
          </div>

          {isStarting ? (
            <p className="tool-loading" role="status">
              Starting browser screen…
            </p>
          ) : (
            <div className="screen-viewport-wrap">
              <div
                ref={canvasHostRef}
                className="screen-canvas-host"
                aria-label="Live browser screen canvas"
              />
              {connState === "connecting" && (
                <p className="screen-overlay-status" role="status">
                  Connecting to live screen…
                </p>
              )}
              {(connState === "disconnected" || connState === "conflict") && (
                <div className="screen-overlay-status" role="alert">
                  <p>{connError || "Screen stream disconnected."}</p>
                  <div className="screen-overlay-actions">
                    <button
                      type="button"
                      className="primary-button"
                      onClick={() => setTakeoverNonce((n) => n + 1)}
                    >
                      Reconnect
                    </button>
                    {mode === "control" && (
                      <button
                        type="button"
                        className="text-button"
                        onClick={() => {
                          takeoverRef.current = true;
                          setTakeoverNonce((n) => n + 1);
                        }}
                      >
                        Force Take Over
                      </button>
                    )}
                  </div>
                </div>
              )}
            </div>
          )}
        </>
      )}

      {pollError && (
        <p className="inline-error" role="status">
          Screen status is out of date: {pollError}
        </p>
      )}

      {mutError && (
        <p className="inline-error" role="alert">
          {normalizeAPIError(mutError).message}
        </p>
      )}

      <ProofOfWorkGallery capsuleId={capsule.id} compact live />
    </div>
  );
}
