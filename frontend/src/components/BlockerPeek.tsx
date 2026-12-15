import { useQueryClient } from "@tanstack/react-query";
import { type KeyboardEvent, useEffect, useEffectEvent, useId, useLayoutEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";

import { api, MeridianAPIError } from "../api/client";
import type { RunState, Thread, ThreadBlock } from "../api/generated/types.gen";
import { sessionPath } from "../shell/capsuleActivity";
import { plainAgentText } from "./agentText";
import { buildThreadChat, type ChatRequest } from "./threadChat";
import { RequestCard } from "./ThreadConversation";
import { ThreadError } from "./ThreadError";
import { ChevronIcon } from "./ui/Icons";
import { usePrefersReducedMotion } from "./ui/loading";
import { isInstantMotion, SmoothDisclosure } from "./ui/motion";

// The daemon reports a Thread as awaiting only from its trailing 256 messages
// (ADR 0025), so the peek reads the same window and nothing older.
const PEEK_WINDOW = 256;
export const PEEK_KIND_MAX = 64;
export const PEEK_SUMMARY_MAX = 600;

// The open request is the newest actionable one, matching the daemon's
// awaiting rule. Its agent-supplied kind and summary are flattened and capped;
// option values stay exactly as offered because the answer must name one.
export function openRequest(blocks: ThreadBlock[], runState?: RunState): ChatRequest | undefined {
  const items = buildThreadChat(blocks, runState).items;
  for (let index = items.length - 1; index >= 0; index -= 1) {
    const item = items[index];
    if (item.kind === "request" && item.actionable) {
      return {
        ...item.request,
        kind: plainAgentText(item.request.kind, PEEK_KIND_MAX),
        summary: plainAgentText(item.request.summary, PEEK_SUMMARY_MAX),
      };
    }
  }
  return undefined;
}

type PeekState =
  | { status: "loading" }
  | { status: "error"; error: unknown }
  | { status: "ready"; thread: Thread; request?: ChatRequest; signal?: AbortSignal };

function waitingChild(fresh: Thread, threadId: string, capsuleId: string, parent: string, grant?: string, linkId?: string) {
  return fresh.id === threadId && fresh.capsuleId === capsuleId && fresh.parentThreadId === parent &&
    fresh.coordinationGrantId === grant && fresh.linkId === linkId && fresh.state === "active" && fresh.awaiting;
}

function focusNextBlocker(current: HTMLElement | null) {
  const scope = current?.closest(".fleet-view") ?? document;
  const toggles = Array.from(scope.querySelectorAll<HTMLElement>("[data-blocker-peek]"));
  const index = current ? toggles.indexOf(current) : -1;
  const next = [...toggles.slice(index + 1), ...toggles.slice(0, Math.max(index, 0))][0];
  next?.focus();
}

// A needs-you row's peek. The row itself stays content-free; only an explicit
// expand reads this one Thread's transcript tail, and the result lives in this
// component's state, never in the query cache, and is dropped on collapse.
export function BlockerPeek({
  thread,
  kind,
  label,
  lead,
  linkId,
  onAnswered,
}: {
  thread: Pick<Thread, "id" | "capsuleId"> & Partial<Pick<Thread, "messageCount">>;
  kind?: "permission" | "input";
  label?: string;
  lead?: Pick<Thread, "id" | "coordinationGrantId">;
  linkId?: string;
  onAnswered?: () => void;
}) {
  const queryClient = useQueryClient();
  const reduced = usePrefersReducedMotion();
  const [open, setOpen] = useState(false);
  const [settled, setSettled] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [state, setState] = useState<PeekState>({ status: "loading" });
  const shown = useRef<PeekState>({ status: "loading" });
  if (open) shown.current = state;
  const toggle = useRef<HTMLButtonElement>(null);
  const body = useRef<HTMLDivElement>(null);
  const settleTimer = useRef<number | undefined>(undefined);
  const getMessageCount = useEffectEvent(() => thread.messageCount);
  const regionId = useId();
  const threadId = thread.id;
  const capsuleId = thread.capsuleId;
  const parent = lead?.id;
  const grant = lead?.coordinationGrantId;

  useLayoutEffect(() => {
    // A deliberate peek can grow beyond the scroll port, especially on
    // mobile. Never move a reader who has left the control during the fetch.
    if (parent && open && toggle.current === document.activeElement) {
      body.current?.scrollIntoView?.({ block: "nearest" });
    }
  }, [parent, open, state.status]);

  useEffect(() => {
    if (!open) return;
    const controller = new AbortController();
    setState({ status: "loading" });
    // A link, unlike a Board item, has no message count or request kind.
    // Check it still belongs to this lead before reading the bounded tail.
    const read = async (): Promise<PeekState> => {
      const count = getMessageCount();
      if (!parent && count !== undefined) {
        const [blocks, fresh] = await Promise.all([
          api.threadBlocks(threadId, Math.max(count - PEEK_WINDOW, 0), controller.signal),
          api.thread(threadId, controller.signal),
        ]);
        return { status: "ready", thread: fresh, request: openRequest(blocks.items, fresh.currentRunState) };
      }
      const fresh = await api.thread(threadId, controller.signal);
      if (controller.signal.aborted) return { status: "loading" };
      if (parent && !waitingChild(fresh, threadId, capsuleId, parent, grant, linkId)) {
        return { status: "ready", thread: fresh };
      }
      const after = Math.max(fresh.messageCount - PEEK_WINDOW, 0);
      const blocks = await api.threadBlocks(threadId, after, controller.signal);
      return { status: "ready", thread: fresh, signal: controller.signal,
        request: openRequest(blocks.items, fresh.currentRunState) };
    };
    void read().then(
      (result) => { if (!controller.signal.aborted) setState(result); },
      (error: unknown) => {
        if (!controller.signal.aborted) setState({ status: "error", error });
      },
    );
    return () => controller.abort();
  }, [open, attempt, threadId, capsuleId, parent, grant, linkId]);

  // The lead doesn't subscribe to the child's transcript. Before forwarding
  // an answer, recheck its identity and version, never rebase an old choice
  // onto a new request. The POST retains its own atomic version check.
  const validateAnswer = async () => {
    if (!parent || state.status !== "ready") return;
    const fresh = await api.thread(threadId, state.signal);
    state.signal?.throwIfAborted();
    if (!waitingChild(fresh, threadId, capsuleId, parent, grant, linkId) ||
      fresh.resourceVersion !== state.thread.resourceVersion || fresh.messageCount !== state.thread.messageCount ||
      fresh.currentRunId !== state.thread.currentRunId || fresh.awaiting?.since !== state.thread.awaiting?.since) {
      throw new MeridianAPIError("The request changed. Review the current request.", "conflict", 409);
    }
  };

  const clearSettleTimer = () => {
    if (settleTimer.current !== undefined) {
      window.clearTimeout(settleTimer.current);
      settleTimer.current = undefined;
    }
  };
  useEffect(() => clearSettleTimer, []);

  const finishAnswer = useEffectEvent(() => {
    clearSettleTimer();
    setSettled(false);
    setOpen(false);
    setState({ status: "loading" });
    if (parent) {
      if (body.current?.contains(document.activeElement)) onAnswered?.();
      void queryClient.invalidateQueries({ queryKey: ["thread-links", parent] });
    } else {
      focusNextBlocker(toggle.current);
    }
    void queryClient.invalidateQueries({ queryKey: ["board"] });
    void queryClient.invalidateQueries({ queryKey: ["threads"] });
    void queryClient.invalidateQueries({ queryKey: ["thread", threadId] });
  });
  const answered = () => {
    if (reduced || isInstantMotion()) {
      finishAnswer();
      return;
    }
    clearSettleTimer();
    setSettled(true);
    settleTimer.current = window.setTimeout(() => finishAnswer(), 240);
  };
  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.key !== "Escape") return;
    event.stopPropagation();
    clearSettleTimer();
    setSettled(false);
    setOpen(false);
    toggle.current?.focus();
  };
  const noun = kind === "permission" ? "permission request" : kind === "input" ? "question" : "request";
  const view = open ? state : shown.current;
  return (
    <div className="blocker-peek">
      <button
        type="button"
        ref={toggle}
        data-blocker-peek=""
        className="blocker-peek-toggle"
        aria-expanded={open}
        aria-controls={open ? regionId : undefined}
        onClick={() => {
          clearSettleTimer();
          setSettled(false);
          setOpen((value) => !value);
        }}
      >
        <ChevronIcon className="blocker-peek-chevron" />
        {open ? `Hide ${noun}` : parent ? "Review request" : `Peek at ${noun}`}
        {label && <span className="blocker-peek-label"> · {label}</span>}
      </button>
      <SmoothDisclosure open={open} onCollapsed={() => setState({ status: "loading" })}>
        <div
          ref={body}
          id={regionId}
          className={`blocker-peek-body${settled ? " is-settled" : ""}`}
          role="region"
          aria-label={parent ? `Request from ${label}` : kind === "permission" ? "Permission request" : "Question"}
          onKeyDown={onKeyDown}
        >
          {view.status === "loading" && (
            <p className="muted-copy" role="status">
              Loading request…
            </p>
          )}
          {view.status === "error" && <ThreadError error={view.error} />}
          {view.status === "ready" && !view.request && (
            <p className="muted-copy">
              Nothing is waiting any more.{" "}
              <Link to={sessionPath(view.thread.capsuleId, view.thread.id)}>Open the Thread</Link>
            </p>
          )}
          {view.status === "ready" && view.request && (
            <RequestCard
              thread={view.thread}
              request={view.request}
              actionable
              validateAnswer={parent ? validateAnswer : undefined}
              onAnswered={answered}
              onConflict={async () => setAttempt((value) => value + 1)}
            />
          )}
        </div>
      </SmoothDisclosure>
    </div>
  );
}
