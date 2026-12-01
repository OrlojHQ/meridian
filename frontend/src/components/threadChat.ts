import type { RunState, Thread, ThreadBlock } from "../api/generated/types.gen";

import { leadReportCall, leadReportRefused, type LeadReportStatus } from "./leadReport";
import {
  activePlanFocus,
  extractThoughtHeading,
  formatToolFocus,
  isChecklistResultTool,
  isPlanToolName,
  parsePlanFromChecklist,
  parsePlanFromToolInput,
  type ThreadPlan,
} from "./threadPlan";
import {
  isCoordinationWakeEcho,
  parseSubagentReports,
  type SubagentReport,
} from "./subagentReportModel";
import { boundedThreadText, safeInline } from "./threadText";

export { boundedThreadText, safeInline, sanitizeThreadText } from "./threadText";

export const MAX_FAILURE_TEXT = 280;

// Run and Capsule failure text can carry adapter or runtime output, so it is
// shown as one bounded line with bidirectional overrides removed.
export const failureText = (value = "") => {
  const characters = Array.from(
    safeInline(value).replace(/[\u202a-\u202e\u2066-\u2069]/g, "").replace(/ {2,}/g, " ").trim(),
  );
  return characters.length > MAX_FAILURE_TEXT
    ? `${characters.slice(0, MAX_FAILURE_TEXT - 1).join("")}…`
    : characters.join("");
};

export type ToolCall = {
  key: string;
  name: string;
  summary: string;
  output?: string;
  state: "running" | "done" | "interrupted";
  startedAt?: string;
  finishedAt?: string;
};

export type ThoughtEntry = {
  kind: "thought";
  key: string;
  text: string;
  streaming: boolean;
  startedAt?: string;
  finishedAt?: string;
};

export type WorkStep = ThoughtEntry | { kind: "tool"; call: ToolCall };

export type ChatRequest = {
  id: string;
  type: "permission" | "input";
  kind: string;
  summary: string;
  options: string[];
  secret: boolean;
  answer?: string;
};

export type ChatAttachment = {
  name: string;
  mediaType: string;
  size: number;
  path: string;
  kind: "image" | "file";
};

// notesChangedCount reads the content-free count on a notes_updated event,
// bounded to a small whole number.
export function notesChangedCount(event: object) {
  const value = (event as { notesChanged?: unknown }).notesChanged;
  return typeof value === "number" && Number.isInteger(value) && value >= 0 ? Math.min(value, 999) : 0;
}

export type ChatItem =
  | {
      kind: "user";
      key: string;
      text: string;
      origin?: "from_lead" | "from_subagents" | "from_routine" | "from_pr_review" | "from_pr_event" | "from_queue";
      attachments?: ChatAttachment[];
      createdAt?: string;
    }
  | {
      kind: "subagent_reports";
      key: string;
      reports: SubagentReport[];
      notices: string[];
      count: number;
      wakeText: string;
    }
  | {
      kind: "assistant";
      key: string;
      text: string;
      streaming: boolean;
      createdAt?: string;
    }
  | { kind: "tools"; key: string; calls: ToolCall[]; steps: WorkStep[]; active: boolean }
  // A harness's native step checklist (ACP/Codex plan, Claude TodoWrite, etc.),
  // coalesced to one live-updating entry per turn.
  | { kind: "plan"; key: string; plan: ThreadPlan; active: boolean }
  // A subagent's report to its lead, shown as its own row with the summary
  // as text. sent is true once the call finished and its output shows no
  // refusal.
  | {
      kind: "lead_report";
      key: string;
      call: ToolCall;
      status?: LeadReportStatus;
      summary: string;
      sent: boolean;
    }
  | { kind: "request"; key: string; request: ChatRequest; actionable: boolean }
  | { kind: "error"; key: string; text: string; code?: string }
  | { kind: "notice"; key: string; text: string }
  // Where the harness compacted (summarized) the conversation.
  | { kind: "compaction"; key: string }
  // A resumed session received a different Project-note set (ADR 0060
  // section 4). Content-free: only how many notes changed.
  | { kind: "notes_updated"; key: string; changed: number }
  | { kind: "meridian"; key: string; text: string };

export type ChatActivity = "idle" | "starting" | "working" | "waiting" | "stopping";

export type ThreadChat = {
  items: ChatItem[];
  activity: ChatActivity;
  // The active turn's live plan checklist while the turn is running, rendered
  // directly above the live activity status line.
  livePlan?: ThreadPlan;
  // High-level focus text for the active turn (current in-progress plan step
  // or running tool), when available.
  activeFocus?: string;
  // Timestamp when the active turn started, used for the live elapsed timer.
  turnStartedAt?: string;
};

const ACTIVE_RUN_STATES: RunState[] = ["Queued", "Starting", "Running", "Cancelling"];
const BUSY_STATUSES = new Set(["starting", "running", "restarting", "waiting"]);

export const isBusyAdapterStatus = (status?: string) =>
  status !== undefined && BUSY_STATUSES.has(status);

export const isActiveRunState = (state?: RunState) =>
  state !== undefined && ACTIVE_RUN_STATES.includes(state);

export type EndedRunState = Extract<RunState, "Failed" | "Cancelled" | "Succeeded">;

// An active or paused Thread whose current Run is terminal has no live session
// until a new one starts or resumes. Archived and deleted Threads are terminal
// themselves and carry their own state.
export const endedSessionState = (
  thread: Pick<Thread, "state" | "currentRunState">,
): EndedRunState | undefined => {
  const state = thread.currentRunState;
  return (thread.state === "active" || thread.state === "paused") &&
    (state === "Failed" || state === "Cancelled" || state === "Succeeded")
    ? state
    : undefined;
};

// The operator's own latest message. Coordination deliveries are agent-authored
// and never offered back as operator input.
export function lastOperatorPrompt(blocks: ThreadBlock[]) {
  for (let index = blocks.length - 1; index >= 0; index -= 1) {
    const block = blocks[index];
    if (!block.event && block.role === "user" && block.kind === "text" && !block.origin && block.content) {
      return boundedThreadText(block.content);
    }
  }
  return undefined;
}

function chatAttachments(value: ThreadBlock["attachments"]): ChatAttachment[] | undefined {
  if (!value || value.length === 0) return undefined;
  const items: ChatAttachment[] = [];
  for (const item of value) {
    if ((item.kind !== "image" && item.kind !== "file") || !item.name || !item.path) continue;
    items.push({
      name: safeInline(item.name),
      mediaType: safeInline(item.mediaType ?? ""),
      size: item.size,
      path: safeInline(item.path),
      kind: item.kind,
    });
  }
  return items.length > 0 ? items : undefined;
}

// Matches responses to their requests. Responses name their request through
// responseTo; older transcripts without it answer the latest open request.
function answeredRequests(blocks: ThreadBlock[]) {
  const answers = new Map<string, string>();
  const open: Record<"permission" | "input", string[]> = { permission: [], input: [] };
  for (const block of blocks) {
    const event = block.event;
    if (!event) continue;
    const id = event.messageId ?? block.messageId;
    if (event.type === "permission_request") open.permission.push(id);
    else if (event.type === "input_request") open.input.push(id);
    else if (event.type === "permission_response" || event.type === "input_response") {
      const type = event.type === "permission_response" ? "permission" : "input";
      const target = event.responseTo ?? open[type].at(-1);
      if (!target) continue;
      open[type] = open[type].filter((pending) => pending !== target);
      answers.set(
        target,
        type === "permission" ? event.permission?.choice ?? "answered" : "answered",
      );
    }
  }
  return answers;
}

// Adapters may restart their message IDs in each session, so once a message
// has its final text, a later delta or final with that ID is a new message.
function streamMessageKeys(blocks: ThreadBlock[], deltaType: string, finalType: string) {
  const keys = new Map<string, string>();
  const finals = new Map<string, string>();
  const current = new Map<string, { key: string; final: boolean }>();
  let generation = 0;
  for (const block of blocks) {
    const type = block.event?.type;
    if (type !== deltaType && type !== finalType) continue;
    const id = block.event?.messageId ?? block.messageId;
    let entry = current.get(id);
    if (!entry || entry.final) {
      entry = { key: entry ? `${id}#${(generation += 1)}` : id, final: false };
      current.set(id, entry);
    }
    keys.set(block.id, entry.key);
    if (type === finalType) {
      entry.final = true;
      finals.set(entry.key, block.content ?? "");
    }
  }
  return { keys, finals };
}

export function buildThreadChat(
  blocks: ThreadBlock[],
  runState?: RunState,
  localAnswers: ReadonlyMap<string, string> = new Map(),
): ThreadChat {
  const sessionActive = isActiveRunState(runState);
  const { keys: assistantKeys, finals } = streamMessageKeys(
    blocks,
    "assistant_delta",
    "assistant_message",
  );
  const { keys: thoughtKeys, finals: thoughtFinals } = streamMessageKeys(
    blocks,
    "thought_delta",
    "thought_message",
  );
  const answers = answeredRequests(blocks);
  const items: ChatItem[] = [];
  const assistants = new Map<string, Extract<ChatItem, { kind: "assistant" }>>();
  const thoughts = new Map<string, ThoughtEntry>();
  const thoughtTurnOf = new Map<ThoughtEntry, number>();
  // Labels from the models reports seen so far name an operator's switch.
  const modelLabels = new Map<string, string>();
  const effortLabels = new Map<string, string>();
  const tools = new Map<string, ToolCall>();
  const turnOf = new Map<ToolCall, number>();
  const planToolCalls = new Set<string>();
  const retryNotices = new Set<string>();
  // Coalesced plan checklist for the current turn.
  let turnPlan: Extract<ChatItem, { kind: "plan" }> | undefined;
  let turnStartedAt: string | undefined;
  let turn = 0;
  let busy = false;

  const setTurnPlan = (key: string, plan: ThreadPlan) => {
    if (turnPlan) {
      turnPlan.plan = plan;
      return;
    }
    turnPlan = { kind: "plan", key: `plan-${key}`, plan, active: false };
    items.push(turnPlan);
  };

  const finishStreamingThoughts = (at?: string) => {
    for (const entry of thoughts.values()) {
      if (entry.streaming) {
        entry.streaming = false;
        if (at && !entry.finishedAt) entry.finishedAt = at;
      }
    }
  };

  const ensureToolsGroup = (key: string) => {
    const last = items.at(-1);
    if (last?.kind === "tools") return last;
    const group: Extract<ChatItem, { kind: "tools" }> = {
      kind: "tools",
      key: `tools-${key}`,
      calls: [],
      steps: [],
      active: false,
    };
    items.push(group);
    return group;
  };

  const pushTool = (call: ToolCall) => {
    turnOf.set(call, turn);
    const group = ensureToolsGroup(call.key);
    group.calls.push(call);
    group.steps.push({ kind: "tool", call });
  };

  const pushThought = (key: string, text: string, final: boolean, at?: string) => {
    const existing = thoughts.get(key);
    if (existing) {
      if (final) {
        existing.text = boundedThreadText(text);
        existing.streaming = false;
        if (at) existing.finishedAt = at;
      } else if (existing.streaming) {
        existing.text = boundedThreadText(existing.text + text);
      }
      return;
    }
    const known = thoughtFinals.get(key);
    const resolvedText = boundedThreadText(known ?? text);
    if (!resolvedText.trim()) return;
    const entry: ThoughtEntry = {
      kind: "thought",
      key: `thought-${key}`,
      text: resolvedText,
      streaming: known === undefined && !final,
      startedAt: at,
      ...(final ? { finishedAt: at } : {}),
    };
    thoughts.set(key, entry);
    thoughtTurnOf.set(entry, turn);
    ensureToolsGroup(entry.key).steps.push(entry);
  };

  const assistant = (key: string, text: string, final: boolean, at?: string) => {
    finishStreamingThoughts(at);
    const existing = assistants.get(key);
    if (existing) {
      if (final) {
        existing.text = boundedThreadText(text);
        existing.streaming = false;
        if (at) existing.createdAt = at;
      } else if (existing.streaming) {
        existing.text = boundedThreadText(existing.text + text);
      }
      return;
    }
    const known = finals.get(key);
    const item = {
      kind: "assistant" as const,
      key: `assistant-${key}`,
      text: boundedThreadText(known ?? text),
      streaming: known === undefined,
      ...(at ? { createdAt: at } : {}),
    };
    assistants.set(key, item);
    items.push(item);
  };

  for (const block of blocks) {
    const event = block.event;
    if (!event) {
      if (block.role === "system" && block.kind === "text") {
        items.push({ kind: "meridian", key: block.id, text: boundedThreadText(block.content) });
      } else if (block.role === "user" && block.kind === "text") {
        turn += 1;
        turnPlan = undefined;
        turnStartedAt = block.createdAt;
        busy = true;
        if (block.origin?.kind === "from_subagents") {
          const parsed = parseSubagentReports(block.content, block.origin.linkIds ?? []);
          items.push({ kind: "subagent_reports", key: block.id, ...parsed });
        } else {
          items.push({
            kind: "user",
            key: block.id,
            text: block.content ? boundedThreadText(block.content) : "",
            ...(block.origin ? { origin: block.origin.kind } : {}),
            attachments: chatAttachments(block.attachments),
            ...(block.createdAt ? { createdAt: block.createdAt } : {}),
          });
        }
      } else if (block.kind === "error") {
        items.push({ kind: "error", key: block.id, text: boundedThreadText(block.content) });
      } else if (block.kind === "text" && block.content) {
        assistant(block.messageId, block.content, true);
      } else if (block.kind !== "json") {
        items.push({
          kind: "notice",
          key: block.id,
          text: `Unrecognized block · ${safeInline(block.kind)}`,
        });
      }
      continue;
    }
    // notes_updated is stored like the compaction marker and carries only a
    // count. The API's event enum predates it, so it is matched by value.
    if ((event.type as string) === "notes_updated") {
      items.push({ kind: "notes_updated", key: block.id, changed: notesChangedCount(event) });
      continue;
    }
    const messageKey = event.messageId ?? block.messageId;
    switch (event.type) {
      case "assistant_delta":
        assistant(
          assistantKeys.get(block.id) ?? messageKey,
          event.summary ?? block.content ?? "",
          false,
          block.createdAt,
        );
        break;
      case "assistant_message":
        assistant(
          assistantKeys.get(block.id) ?? messageKey,
          block.content ?? "",
          true,
          block.createdAt,
        );
        break;
      case "thought_delta":
        pushThought(
          thoughtKeys.get(block.id) ?? messageKey,
          event.summary ?? block.content ?? "",
          false,
          block.createdAt,
        );
        break;
      case "thought_message":
        pushThought(
          thoughtKeys.get(block.id) ?? messageKey,
          block.content ?? "",
          true,
          block.createdAt,
        );
        break;
      case "tool_start": {
        finishStreamingThoughts(block.createdAt);
        const rawToolName = event.toolName ?? "tool";
        const rawSummary = event.summary ?? "";
        if (isPlanToolName(rawToolName)) {
          if (isChecklistResultTool(rawToolName)) {
            if (event.toolCallId) planToolCalls.add(event.toolCallId);
            break;
          }
          const parsedPlan = parsePlanFromToolInput(rawToolName, rawSummary);
          if (parsedPlan) {
            if (event.toolCallId) planToolCalls.add(event.toolCallId);
            setTurnPlan(block.id, parsedPlan);
            break;
          }
        }
        const call: ToolCall = {
          key: block.id,
          name: safeInline(rawToolName),
          summary: safeInline(rawSummary),
          state: "running",
          startedAt: block.createdAt,
        };
        if (event.toolCallId) tools.set(event.toolCallId, call);
        const parsed = leadReportCall(rawToolName, rawSummary);
        if (parsed) {
          // Its own row, so a collapsed tool group never hides it.
          turnOf.set(call, turn);
          items.push({
            kind: "lead_report",
            key: `report-${block.id}`,
            call,
            status: parsed.status,
            summary: boundedThreadText(parsed.summary),
            sent: false,
          });
        } else {
          pushTool(call);
        }
        break;
      }
      case "tool_result": {
        const output = boundedThreadText(event.result ?? block.content);
        if (event.toolCallId && planToolCalls.has(event.toolCallId)) {
          const parsedPlan = parsePlanFromChecklist(output);
          if (parsedPlan) setTurnPlan(block.id, parsedPlan);
          break;
        }
        const started = event.toolCallId ? tools.get(event.toolCallId) : undefined;
        if (started) {
          started.output = output;
          started.state = "done";
          started.finishedAt = block.createdAt;
        } else {
          pushTool({ key: block.id, name: "Tool result", summary: "", output, state: "done" });
        }
        break;
      }
      case "status":
      case "end":
        if (event.status) {
          const nextBusy = isBusyAdapterStatus(event.status);
          if (nextBusy && !busy && !turnStartedAt) turnStartedAt = block.createdAt;
          busy = nextBusy;
        }
        if (event.type === "end") busy = false;
        if (event.status === "failed") {
          items.push({ kind: "error", key: block.id, text: "The session failed." });
        } else if (event.status === "cancelled") {
          items.push({ kind: "notice", key: block.id, text: "Stopped" });
        }
        break;
      case "error":
        if (event.code === "model_unavailable") {
          items.push({
            kind: "error",
            key: block.id,
            text: `Model not switched: ${safeInline(event.summary ?? "").slice(0, 300) || "the harness refused"}`,
          });
          break;
        }
        if (event.code === "effort_unavailable") {
          items.push({
            kind: "error",
            key: block.id,
            text: `Effort not changed: ${safeInline(event.summary ?? "").slice(0, 300) || "the harness refused"}`,
          });
          break;
        }
        if (event.code === "provider_unauthenticated") {
          items.push({
            kind: "error",
            key: block.id,
            text:
              safeInline(event.summary || event.reason || "").slice(0, 300) ||
              "This provider has no key in this Capsule. Connect it in Settings.",
          });
          break;
        }
        if (event.code === "provider_retry") {
          // The harness is retrying a model request on its own. Successive
          // attempts update one notice instead of stacking errors.
          const notice: ChatItem = {
            kind: "notice",
            key: block.id,
            text: safeInline(event.summary ?? "").slice(0, 300) || "Model request failed. Retrying.",
          };
          const last = items.at(-1);
          if (last && retryNotices.has(last.key)) items[items.length - 1] = notice;
          else items.push(notice);
          retryNotices.add(block.id);
          break;
        }
        items.push({
          kind: "error",
          key: block.id,
          text: boundedThreadText(event.reason || event.summary || "The agent reported an error."),
          code: event.code ? safeInline(event.code) : undefined,
        });
        break;
      case "models":
        for (const option of event.models?.options ?? []) {
          modelLabels.set(option.id, safeInline(option.label).slice(0, 128));
        }
        for (const option of event.models?.effort?.options ?? []) {
          effortLabels.set(option.id, safeInline(option.label).slice(0, 128));
        }
        break;
      case "set_model": {
        const id = event.model ?? "";
        const label = modelLabels.get(id) || safeInline(id).slice(0, 128);
        items.push({ kind: "notice", key: block.id, text: `Model → ${label}` });
        break;
      }
      case "set_effort": {
        const id = event.effort ?? "";
        const label = effortLabels.get(id) || safeInline(id).slice(0, 128);
        items.push({ kind: "notice", key: block.id, text: `Effort → ${label}` });
        break;
      }
      case "permission_request":
      case "input_request": {
        const isInput = event.type === "input_request";
        const answer = answers.get(messageKey) ?? localAnswers.get(messageKey);
        items.push({
          kind: "request",
          key: block.id,
          actionable: answer === undefined && sessionActive,
          request: {
            id: messageKey,
            type: isInput ? "input" : "permission",
            kind: safeInline(event.permission?.kind ?? ""),
            summary: boundedThreadText(
              isInput ? event.input?.prompt : event.permission?.summary,
            ),
            options: event.permission?.options?.length
              ? event.permission.options.map((option) => safeInline(option))
              : ["allow", "deny"],
            secret: event.input?.secret === true,
            answer,
          },
        });
        break;
      }
      case "permission_response":
      case "input_response":
      case "commands":
        break;
      case "gap":
        items.push({ kind: "notice", key: block.id, text: "Some earlier events are unavailable." });
        break;
      case "context_usage":
        // Only compactions are kept in the transcript; fill is live state.
        if (event.compacted) items.push({ kind: "compaction", key: block.id });
        break;
      default:
        items.push({
          kind: "notice",
          key: block.id,
          text: `Unrecognized event · ${safeInline(String(event.type))}`,
        });
    }
  }

  let activity: ChatActivity = "idle";
  if (runState === "Queued" || runState === "Starting") activity = "starting";
  else if (runState === "Cancelling") activity = "stopping";
  else if (sessionActive && busy) {
    activity = items.some((item) => item.kind === "request" && item.actionable)
      ? "waiting"
      : "working";
  }
  const running = activity === "working" || activity === "waiting";
  for (const [call, callTurn] of turnOf) {
    if (call.state === "running" && !(running && callTurn === turn)) {
      call.state = "interrupted";
    }
  }
  for (const item of assistants.values()) {
    if (!running) item.streaming = false;
  }
  for (const entry of thoughts.values()) {
    const entryTurn = thoughtTurnOf.get(entry);
    if (entry.streaming && !(running && entryTurn === turn)) {
      entry.streaming = false;
    }
  }
  for (const item of items) {
    if (item.kind === "lead_report") {
      item.sent = item.call.state === "done" && !leadReportRefused(item.call.output);
    }
  }
  let livePlan: ThreadPlan | undefined;
  let visibleItems = items;
  if (running && turnPlan) {
    turnPlan.active = true;
    livePlan = turnPlan.plan;
    visibleItems = items.filter((item) => item !== turnPlan);
  }
  if (visibleItems.some((item) => item.kind === "subagent_reports")) {
    visibleItems = visibleItems.filter((item) => item.kind !== "assistant" || !isCoordinationWakeEcho(item.text));
  }
  const lastVisible = visibleItems.at(-1);
  for (const item of visibleItems) {
    if (item.kind === "tools") {
      item.active =
        running &&
        (item === lastVisible ||
          item.calls.some((call) => call.state === "running") ||
          item.steps.some((step) => step.kind === "thought" && step.streaming));
    }
  }

  let activeFocus: string | undefined;
  if (activity === "working") {
    activeFocus = activePlanFocus(livePlan);
    if (!activeFocus) {
      let runningCall: ToolCall | undefined;
      for (const [call, callTurn] of turnOf) {
        if (callTurn === turn && call.state === "running") runningCall = call;
      }
      if (runningCall) activeFocus = formatToolFocus(runningCall.name, runningCall.summary);
    }
    if (!activeFocus) {
      let streamingThought: ThoughtEntry | undefined;
      for (const [entry, entryTurn] of thoughtTurnOf) {
        if (entryTurn === turn && entry.streaming) streamingThought = entry;
      }
      if (streamingThought) {
        activeFocus = extractThoughtHeading(streamingThought.text) ?? "Thinking…";
      }
    }
  }

  return {
    items: visibleItems,
    activity,
    ...(livePlan ? { livePlan } : {}),
    ...(activeFocus ? { activeFocus } : {}),
    ...(running && turnStartedAt ? { turnStartedAt } : {}),
  };
}
