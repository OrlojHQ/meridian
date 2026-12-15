import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { createContext } from "react";
import {
  type DragEvent,
  type KeyboardEvent,
  lazy,
  memo,
  type ReactNode,
  type RefObject,
  Suspense,
  useCallback,
  useContext,
  useEffect,
  useEffectEvent,
  useId,
  useImperativeHandle,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";

import { api, type MeridianAPIError, normalizeAPIError, ThreadMessageError } from "../api/client";
import { streamMcpServerEvents } from "../api/generated/sdk.gen";
import { streamFetch } from "../api/streamFetch";
import { trackComposerDraft } from "../shell/composerDraft";
import { nameThreadFromFirstMessage } from "../shell/nameThread";
import { awaitingFirstMessage } from "../shell/threadTitle";
import type { HarnessProfile, Thread, ThreadBlock, ThreadLink } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { plainAgentText } from "./agentText";
import {
  attachmentAccept,
  attachmentPayload,
  filesFromList,
  type PendingAttachment,
  revokeAttachments,
  takeAttachments,
} from "./attachments";
import {
  adapterCanSteer,
  composerBusyHint,
  profileAdapterKind,
} from "./composerDelivery";
import { ReportDetails, SubagentNeedsYouTray, SubagentReportGroup } from "./SubagentReports";
import { SubagentLanes } from "./SubagentLanes";
import { findSubagentFlowAnchor, useSubagentFlow } from "./subagentFlow";
import {
  boundedThreadText,
  buildThreadChat,
  type ChatActivity,
  type ChatItem,
  type ChatRequest,
  safeInline,
  type ThoughtEntry,
  type ToolCall,
  type WorkStep,
} from "./threadChat";
import { harnessName } from "../shell/capsuleActivity";
import { useCapsuleTools } from "../shell/capsuleToolsContext";
import { ErrorBoundary } from "./ui/ErrorBoundary";
import { ActivityDot, ProgressBar, usePrefersReducedMotion } from "./ui/loading";
import { isInstantMotion, SmoothDisclosure, useSlidingIndicator } from "./ui/motion";
import {
  filterSlashEntries,
  latestThreadCommands,
  type SlashCommand,
  type SlashControl,
  type SlashEntry,
  slashQuery,
} from "./slashCommands";
import { MessageNoteActions } from "./AddToProjectNotes";
import { notesUpdatedLabel } from "./notesText";
import { ThreadError } from "./ThreadError";
import { SubagentsButton } from "./ThreadSubagents";
import { ThreadModelPicker } from "./ThreadModelPicker";
import { latestThreadModels, type ThreadModels } from "./threadModels";
import { ThreadPlanCard } from "./ThreadPlanCard";
import {
  formatElapsed,
  formatToolFocus,
  thoughtPreview,
} from "./threadPlan";
import {
  formatToolRowSummary,
  mcpToolMatchesServer,
  nextMCPColdStart,
  parseToolDetails,
  summarizeTurnFileChanges,
} from "./toolPresentation";
import {
  ArrowDownIcon,
  ChangesIcon,
  CheckIcon,
  ChevronIcon,
  CloseIcon,
  FileIcon,
  PlusIcon,
  SearchIcon,
  SendIcon,
  StopIcon,
  TerminalIcon,
  ThreadIcon,
  ThoughtIcon,
  ToolIcon,
  WarningIcon,
} from "./ui/Icons";

const ThreadMarkdown = lazy(() =>
  import("./ThreadMarkdown").then((module) => ({ default: module.ThreadMarkdown })),
);

// Markdown rendering loads lazily and parses hostile agent output. If the chunk
// fails over a remote Station or rendering throws, keep the message readable in
// plain text instead of taking down the whole conversation.
function MarkdownBlock({ text }: { text: string }) {
  const plain = <div className="markdown plain">{text}</div>;
  return (
    <ErrorBoundary fallback={plain}>
      <Suspense fallback={plain}>
        <ThreadMarkdown text={text} />
      </Suspense>
    </ErrorBoundary>
  );
}

const STICK_THRESHOLD_PX = 48;

function toolIcon(name: string) {
  if (/shell|bash|exec|command|terminal|run/i.test(name)) return <TerminalIcon />;
  if (/read|write|edit|file|patch|apply/i.test(name)) return <FileIcon />;
  if (/search|grep|find|glob|fetch|web/i.test(name)) return <SearchIcon />;
  return <ToolIcon />;
}

const MCPColdStart = createContext<{ server: string; line: string } | null>(null);

function ToolRow({ call }: { call: ToolCall }) {
  const coldStart = useContext(MCPColdStart);
  const coldLine =
    coldStart && call.state === "running" && mcpToolMatchesServer(call.name, coldStart.server)
      ? coldStart.line
      : "";
  const [open, setOpen] = useState(false);
  const outputId = useId();
  const displaySummary = useMemo(
    () => formatToolRowSummary(call.name, call.summary),
    [call.name, call.summary],
  );
  const details = useMemo(
    () => parseToolDetails(call.name, call.summary),
    [call.name, call.summary],
  );
  const expandable = Boolean(call.output || details.diff || details.input);
  const showOutputLabel = Boolean((details.diff || details.input) && call.output);
  const label = (
    <>
      <span className="tool-icon">{toolIcon(call.name)}</span>
      <span className="tool-name">{call.name}</span>
      {displaySummary && <span className="tool-summary">{displaySummary}</span>}
      {coldLine && <span className="tool-progress">{coldLine}</span>}
      <span className={`tool-state ${call.state}`}>
        {call.state === "running" && <span className="spinner" aria-hidden="true" />}
        {call.state === "done" && <CheckIcon />}
        {call.state === "interrupted" && "Stopped"}
        <span className="sr-only">
          {call.state === "running" ? "Running" : call.state === "done" ? "Done" : ""}
        </span>
      </span>
    </>
  );
  return (
    <li className="tool-row">
      {expandable ? (
        <>
          <button
            type="button"
            className="tool-line"
            aria-expanded={open}
            aria-controls={outputId}
            onClick={() => setOpen((value) => !value)}
          >
            {label}
            <ChevronIcon className="tool-chevron" />
          </button>
          {open && (
            <div id={outputId} className="tool-detail-drawer">
              {details.diff && (
                <div className="tool-mini-diff" aria-label={details.diff.path ? `Diff for ${details.diff.path}` : "Tool edit diff"}>
                  {details.diff.path && (
                    <div className="tool-mini-diff-path">{details.diff.path}</div>
                  )}
                  <pre className="tool-mini-diff-lines">
                    {details.diff.lines.map((line, index) => (
                      <span key={index} className={`tool-diff-line is-${line.kind}`}>
                        {line.kind === "add" ? "+ " : line.kind === "del" ? "- " : ""}
                        {line.text}
                        {"\n"}
                      </span>
                    ))}
                    {details.diff.truncated && (
                      <span className="tool-diff-line is-ctx">… diff truncated …</span>
                    )}
                  </pre>
                </div>
              )}
              {!details.diff && details.input && (
                <div className="tool-detail-section">
                  <span className="tool-detail-label">Input</span>
                  <pre className="tool-output tool-input">{details.input}</pre>
                </div>
              )}
              {call.output && (
                showOutputLabel ? (
                  <div className="tool-detail-section">
                    <span className="tool-detail-label">Output</span>
                    <pre className="tool-output">{call.output}</pre>
                  </div>
                ) : (
                  <pre className="tool-output">{call.output}</pre>
                )
              )}
            </div>
          )}
        </>
      ) : (
        <div className="tool-line">{label}</div>
      )}
    </li>
  );
}

const reportLabel = (item: Extract<ChatItem, { kind: "lead_report" }>) => {
  if (item.sent) return "Reported to lead";
  if (item.call.state === "running") return "Reporting to lead";
  if (item.call.state === "interrupted") return "Report stopped";
  return "Report not sent";
};

// A subagent's report, as text: it is the answer the lead receives, so it
// reads like one rather than a raw tool line. The tool's response stays
// behind the row, like any tool's output.
function LeadReportRow({ item }: { item: Extract<ChatItem, { kind: "lead_report" }> }) {
  const [open, setOpen] = useState(false);
  const outputId = useId();
  const { call } = item;
  const status = (item.sent || call.state === "running") && item.status ? item.status : undefined;
  const label = (
    <>
      <span className="tool-icon">
        <SendIcon />
      </span>
      <span className="tool-name">{reportLabel(item)}</span>
      {status && <span className={`lead-report-status ${status}`}>{status}</span>}
      <span className={`tool-state ${call.state}`}>
        {call.state === "running" && <span className="spinner" aria-hidden="true" />}
        {item.sent && <CheckIcon />}
      </span>
    </>
  );
  return (
    <div className="lead-report">
      {call.output ? (
        <>
          <button
            type="button"
            className="tool-line"
            aria-expanded={open}
            aria-controls={outputId}
            onClick={() => setOpen((value) => !value)}
          >
            {label}
            <ChevronIcon className="tool-chevron" />
          </button>
          {open && (
            <pre id={outputId} className="tool-output">
              {call.output}
            </pre>
          )}
        </>
      ) : (
        <div className="tool-line">{label}</div>
      )}
      {item.summary && (
        <div className="lead-report-summary">
          <MarkdownBlock text={item.summary} />
        </div>
      )}
    </div>
  );
}

function workStepTimes(step: WorkStep) {
  return step.kind === "thought"
    ? { startedAt: step.startedAt, finishedAt: step.finishedAt }
    : { startedAt: step.call.startedAt, finishedAt: step.call.finishedAt };
}

function workGroupDuration(steps: WorkStep[]) {
  let firstStart: string | undefined;
  for (const step of steps) {
    const startedAt = workStepTimes(step).startedAt;
    if (startedAt) {
      firstStart = startedAt;
      break;
    }
  }
  let lastFinish: string | undefined;
  for (let index = steps.length - 1; index >= 0; index -= 1) {
    const finishedAt = workStepTimes(steps[index]).finishedAt;
    if (finishedAt) {
      lastFinish = finishedAt;
      break;
    }
  }
  if (!firstStart || !lastFinish) return "";
  const startMs = Date.parse(firstStart);
  const finishMs = Date.parse(lastFinish);
  if (Number.isNaN(startMs) || Number.isNaN(finishMs) || finishMs <= startMs) return "";
  return formatElapsed((finishMs - startMs) / 1000);
}

function ThoughtRow({ entry }: { entry: ThoughtEntry }) {
  const [open, setOpen] = useState(false);
  const bodyId = useId();
  const preview = thoughtPreview(entry.text);
  const duration = entry.streaming ? "" : workGroupDuration([entry]);
  return (
    <li className="tool-row thought-row">
      <button
        type="button"
        className="tool-line"
        aria-expanded={open}
        aria-controls={bodyId}
        onClick={() => setOpen((value) => !value)}
      >
        <span className="tool-icon">
          <ThoughtIcon />
        </span>
        <span className="tool-name">{entry.streaming ? "Thinking" : "Thought"}</span>
        {preview && <span className="tool-group-detail">{preview}</span>}
        <span className="tool-group-meta">
          {entry.streaming ? (
            <span className="spinner" aria-hidden="true" />
          ) : (
            duration && <span className="chat-elapsed">{duration}</span>
          )}
          <ChevronIcon className="tool-chevron" />
        </span>
      </button>
      {open && (
        <div id={bodyId} className="thought-body">
          <MarkdownBlock text={entry.text} />
        </div>
      )}
    </li>
  );
}

type LiveToolStatus = {
  label: string;
  startedAt?: string;
  active: boolean;
};

function WorkingTimer({ startedAt, active }: { startedAt?: string; active: boolean }) {
  const seconds = useElapsedSeconds(startedAt, active);
  const text = formatElapsed(seconds);
  if (!text) return null;
  return <span className="chat-elapsed" aria-hidden="true">{text}</span>;
}

function CoordinationActivity({
  item,
  links,
}: {
  item: Extract<ChatItem, { kind: "coordination_activity" }>;
  links: readonly ThreadLink[];
}) {
  const [open, setOpen] = useState(false);
  const panelId = useId();
  let tasks = 0, calls = 0, reports = 0;
  for (const entry of item.entries) {
    if (entry.kind === "user") tasks++;
    if (entry.kind === "tools") calls += entry.calls.length;
    if (entry.kind === "subagent_reports") reports += entry.count;
  }
  const detail = [
    tasks && `${tasks} queued ${tasks === 1 ? "task" : "tasks"}`,
    calls && `${calls} ${calls === 1 ? "action" : "actions"}`,
    reports && `${reports} ${reports === 1 ? "report" : "reports"}`,
  ].filter(Boolean).join(" · ");
  return (
    <li className="chat-subagent-reports">
      <div className="subagent-wake-line">
        <button
          type="button"
          className="tool-line tool-group-toggle"
          aria-expanded={open}
          aria-controls={panelId}
          onClick={() => setOpen(!open)}
        >
          <span className="tool-icon"><ThreadIcon /></span>
          <span className="tool-name">Agent activity</span>
          <span className="tool-group-detail">{detail}</span>
          <span className="tool-group-meta"><ChevronIcon className="tool-chevron" /></span>
        </button>
        <SmoothDisclosure open={open} id={panelId}>
          <div className="subagent-wake-panel">
            {item.entries.map((entry) => {
              if (entry.kind === "subagent_reports") {
                return <ReportDetails key={entry.key} item={entry} links={links} />;
              }
              if (entry.kind === "user") {
                return <div key={entry.key} className="subagent-report-body">{entry.text}</div>;
              }
              return (
                <ul key={entry.key} className="tool-rows">
                  {entry.steps.map((step) => step.kind === "thought"
                    ? <ThoughtRow key={step.key} entry={step} />
                    : <ToolRow key={step.call.key} call={step.call} />)}
                </ul>
              );
            })}
          </div>
        </SmoothDisclosure>
      </div>
    </li>
  );
}

function ToolGroup({
  calls,
  steps,
  active,
  liveStatus,
}: {
  calls: ToolCall[];
  steps: WorkStep[];
  active: boolean;
  liveStatus?: LiveToolStatus;
}) {
  const [expanded, setExpanded] = useState(false);
  const panelId = useId();
  const capsuleTools = useCapsuleTools();
  const duration = active ? "" : workGroupDuration(steps);
  const fileChanges = useMemo(
    () => (active ? undefined : summarizeTurnFileChanges(calls)),
    [active, calls],
  );
  const thoughtOnly = calls.length === 0;
  const label = thoughtOnly
    ? active
      ? "Thinking"
      : "Thought"
    : active
      ? calls.length === 1
        ? "1 tool"
        : `${calls.length} tools`
      : calls.length === 1
        ? "Ran 1 tool"
        : `Ran ${calls.length} tools`;
  const detail = !active && calls.length === 1 ? formatToolFocus(calls[0].name, calls[0].summary) : undefined;
  const singleThought = steps.length === 1 && steps[0].kind === "thought" ? steps[0] : undefined;

  return (
    <div className={`tool-group${active ? " active" : ""}`}>
      {liveStatus ? (
        <button
          type="button"
          className="tool-line tool-group-toggle tool-group-live"
          aria-expanded={expanded}
          aria-controls={panelId}
          onClick={() => setExpanded((value) => !value)}
        >
          <span className="tool-icon">
            <ActivityDot />
          </span>
          <span className="tool-live-label">
            <span className="shimmer">{liveStatus.label}</span>
          </span>
          {calls.length > 0 && (
            <span className="tool-group-count">
              · {calls.length === 1 ? "1 tool" : `${calls.length} tools`}
            </span>
          )}
          <span className="tool-group-meta">
            <WorkingTimer startedAt={liveStatus.startedAt} active={liveStatus.active} />
            <ChevronIcon className="tool-chevron" />
          </span>
        </button>
      ) : (
        <button
          type="button"
          className="tool-line tool-group-toggle"
          aria-expanded={expanded}
          aria-controls={panelId}
          onClick={() => setExpanded((value) => !value)}
        >
          <span className="tool-icon">
            {thoughtOnly ? <ThoughtIcon /> : <ToolIcon />}
          </span>
          <span className="tool-name">{label}</span>
          {detail && <span className="tool-group-detail">{detail}</span>}
          <span className="tool-group-meta">
            {duration && <span className="chat-elapsed">{duration}</span>}
            <ChevronIcon className="tool-chevron" />
          </span>
        </button>
      )}
      <SmoothDisclosure open={expanded} id={panelId}>
        {singleThought ? (
          <div className="thought-body thought-body-root">
            <MarkdownBlock text={singleThought.text} />
          </div>
        ) : (
          <ul className="tool-rows">
            {steps.map((step) =>
              step.kind === "thought" ? (
                <ThoughtRow key={step.key} entry={step} />
              ) : (
                <ToolRow key={step.call.key} call={step.call} />
              ),
            )}
          </ul>
        )}
      </SmoothDisclosure>
      {fileChanges && (
        capsuleTools ? (
          <button
            type="button"
            className="turn-changes-chip"
            title={fileChanges.files.join(", ")}
            onClick={capsuleTools.openChanges}
          >
            <ChangesIcon />
            <span>
              {fileChanges.files.length === 1
                ? "1 file changed"
                : `${fileChanges.files.length} files changed`}
            </span>
            {(fileChanges.additions > 0 || fileChanges.deletions > 0) && (
              <span className="diff-file-stats">
                {fileChanges.additions > 0 && <i className="additions">+{fileChanges.additions}</i>}
                {fileChanges.deletions > 0 && <i className="deletions">−{fileChanges.deletions}</i>}
              </span>
            )}
            <ChevronIcon className="tool-chevron" />
          </button>
        ) : (
          <div className="turn-changes-chip" title={fileChanges.files.join(", ")}>
            <ChangesIcon />
            <span>
              {fileChanges.files.length === 1
                ? "1 file changed"
                : `${fileChanges.files.length} files changed`}
            </span>
            {(fileChanges.additions > 0 || fileChanges.deletions > 0) && (
              <span className="diff-file-stats">
                {fileChanges.additions > 0 && <i className="additions">+{fileChanges.additions}</i>}
                {fileChanges.deletions > 0 && <i className="deletions">−{fileChanges.deletions}</i>}
              </span>
            )}
          </div>
        )
      )}
    </div>
  );
}

const optionLabels: Record<string, string> = {
  allow: "Approve",
  approve: "Approve",
  yes: "Approve",
  deny: "Deny",
  reject: "Deny",
  no: "Deny",
};

const MAX_OPTION_LABEL = 48;

export const permissionOptionLabel = (option: string) => {
  const known = optionLabels[option.toLowerCase()];
  if (known) return known;
  const words = plainAgentText(option.replace(/[_-]+/g, " "), MAX_OPTION_LABEL);
  return words.charAt(0).toUpperCase() + words.slice(1);
};

const isDenial = (option: string) => /^(deny|reject|no|cancel|abort|decline)/i.test(option);

// An agent's question (an ACP elicitation) is answered with one of its own
// choices, so the summary names the choice rather than approving or denying.
const isQuestion = (request: ChatRequest) => request.type === "permission" && request.kind === "question";

function answerText(request: ChatRequest) {
  if (request.type === "input") return "Answered";
  const choice = request.answer ?? "";
  if (isQuestion(request)) {
    if (/^decline$/i.test(choice)) return "Declined";
    return choice && choice !== "answered" ? `Chose ${permissionOptionLabel(choice)}` : "Answered";
  }
  if (/^(allow|approve|yes)/i.test(choice)) return "Approved";
  if (isDenial(choice)) return "Denied";
  return choice && choice !== "answered" ? `Chose ${permissionOptionLabel(choice)}` : "Answered";
}

const originLabels = {
  from_lead: "From the lead",
  from_subagents: "From subagents",
  from_routine: "Routine prompt",
  from_pr_review: "PR review feedback",
  from_pr_event: "Pull request update",
  from_queue: "From work queue",
} as const;

function originLabel(origin: keyof typeof originLabels) {
  return originLabels[origin];
}

export function RequestCard({
  thread,
  request,
  actionable,
  validateAnswer,
  onOptimisticAnswer,
  onAnswered,
  onRevertAnswer,
  onConflict,
}: {
  thread: Thread;
  request: ChatRequest;
  actionable: boolean;
  validateAnswer?: () => Promise<void>;
  onOptimisticAnswer?: (id: string, answer: string) => void;
  onAnswered: (id: string, answer: string, updatedThread?: Thread) => void;
  onRevertAnswer?: (id: string) => void;
  onConflict: (updatedThread?: Thread) => Promise<void>;
}) {
  const [input, setInput] = useState("");
  const inputId = useId();
  const mutation = useMutation({
    mutationFn: async (value: { choice?: string; input?: string }) => {
      if (validateAnswer) await validateAnswer();
      return api.respondThread(thread.id, {
        expectedResourceVersion: thread.resourceVersion,
        responseTo: request.id,
        ...value,
      });
    },
    onMutate: (value) => {
      const prevInput = input;
      if (onOptimisticAnswer) {
        setInput("");
        onOptimisticAnswer(request.id, value.choice ?? "answered");
      }
      return { prevInput };
    },
    onSuccess: (result, value) => {
      setInput("");
      onAnswered(request.id, value.choice ?? "answered", result.thread);
    },
    onError: async (error, _value, context) => {
      onRevertAnswer?.(request.id);
      if (onOptimisticAnswer && context?.prevInput) setInput(context.prevInput);
      if (normalizeAPIError(error).code === "conflict") await onConflict();
    },
  });
  const isInput = request.type === "input";
  const title = isInput ? "Input required" : isQuestion(request) ? "Question" : "Permission required";
  if (!actionable) {
    const answered = request.answer !== undefined;
    return (
      <div className={`chat-request-summary ${answered ? "answered" : "unanswered"}`}>
        {answered ? <CheckIcon /> : <WarningIcon />}
        <span className="chat-request-outcome">
          {answered ? answerText(request) : "Not answered"}
        </span>
        <span className="chat-request-text">
          {safeInline(request.summary) || (isInput ? "Input request" : "Permission request")}
        </span>
      </div>
    );
  }
  return (
    <section className="chat-request" aria-label={title}>
      <header>
        <strong>{title}</strong>
        {request.kind && !isQuestion(request) && <span className="chat-request-kind">{request.kind}</span>}
      </header>
      {request.summary && <p className="chat-request-body">{request.summary}</p>}
      {isInput ? (
        <form
          className="chat-request-input"
          onSubmit={(event) => {
            event.preventDefault();
            if (input !== "") mutation.mutate({ input });
          }}
        >
          <label className="sr-only" htmlFor={inputId}>
            Response
          </label>
          <input
            id={inputId}
            type={request.secret ? "password" : "text"}
            autoComplete="off"
            placeholder={request.secret ? "Secret response" : "Type a response"}
            value={input}
            onChange={(event) => setInput(event.target.value)}
          />
          <button type="submit" disabled={mutation.isPending || input === ""}>Send response</button>
        </form>
      ) : (
        <div className="chat-request-actions">
          {request.options.map((option) => (
            <button
              key={option}
              type="button"
              className={isDenial(option) ? "secondary" : undefined}
              disabled={mutation.isPending}
              onClick={() => mutation.mutate({ choice: option })}
            >
              {permissionOptionLabel(option)}
            </button>
          ))}
        </div>
      )}
      {mutation.isError && <ThreadError error={mutation.error} />}
    </section>
  );
}

const activityLabels: Partial<Record<ChatActivity, string>> = {
  starting: "Starting…",
  working: "Working…",
  stopping: "Stopping…",
};

const activityAnnouncements: Record<ChatActivity, string> = {
  idle: "",
  starting: "Agent is starting.",
  working: "Agent is working.",
  waiting: "Agent needs your input.",
  stopping: "Agent is stopping.",
};

// Only a final message is a reply. Deltas also stop streaming when a run
// fails or is cancelled, and adapter message IDs can repeat across sessions.
function latestReplyId(blocks: ThreadBlock[], replayCursor: number) {
  for (let index = blocks.length - 1; index >= 0; index--) {
    const block = blocks[index];
    if (block.messageSequence <= replayCursor || block.role === "user") break;
    if (
      block.role === "assistant" &&
      (block.event?.type === "assistant_message" || (!block.event && block.kind === "text")) &&
      block.content?.trim()
    ) return block.id;
  }
}

export const ChatEntry = memo(function ChatEntry({
  item,
  thread,
  projectId,
  links,
  liveToolStatus,
  onOptimisticAnswer,
  onAnswered,
  onRevertAnswer,
  onConflict,
}: {
  item: ChatItem;
  thread: Thread;
  projectId?: string;
  links: readonly ThreadLink[];
  liveToolStatus?: LiveToolStatus;
  onOptimisticAnswer?: (id: string, answer: string) => void;
  onAnswered: (id: string, answer: string, updatedThread?: Thread) => void;
  onRevertAnswer?: (id: string) => void;
  onConflict: (updatedThread?: Thread) => Promise<void>;
}) {
  switch (item.kind) {
    case "coordination_activity":
      return <CoordinationActivity item={item} links={links} />;
    case "user":
      return (
        <li className={`chat-user${item.origin ? " chat-coordination" : ""}`}>
          {item.origin && (
            <span className="chat-origin">
              {originLabel(item.origin)}
            </span>
          )}
          <div className="chat-bubble">
            {item.attachments && item.attachments.length > 0 && (
              <ul className="chat-attachments" aria-label="Attachments">
                {item.attachments.map((file) => (
                  <li
                    key={file.path}
                    className={
                      file.kind === "image" ? "chat-attachment chat-attachment-image" : "chat-attachment"
                    }
                    title={file.path}
                  >
                    <FileIcon />
                    <span>{file.name}</span>
                  </li>
                ))}
              </ul>
            )}
            {item.text}
          </div>
          <MessageNoteActions thread={thread} projectId={projectId} text={item.text} createdAt={item.createdAt} />
        </li>
      );
    case "subagent_reports":
      return (
        <li className="chat-subagent-reports">
          <SubagentReportGroup item={item} links={links} />
        </li>
      );
    case "assistant":
      return (
        <li className={`chat-assistant${item.streaming ? " streaming" : ""}`}>
          <MarkdownBlock text={item.text} />
          {!item.streaming && (
            <MessageNoteActions thread={thread} projectId={projectId} text={item.text} createdAt={item.createdAt} />
          )}
        </li>
      );
    case "tools":
      return (
        <li className="chat-tools">
          <ToolGroup
            calls={item.calls}
            steps={item.steps}
            active={item.active}
            liveStatus={liveToolStatus}
          />
        </li>
      );
    case "plan":
      return <li className="chat-plan"><ThreadPlanCard plan={item.plan} active={item.active} /></li>;
    case "lead_report":
      return <li className="chat-lead-report"><LeadReportRow item={item} /></li>;
    case "request":
      return (
        <li className="chat-request-entry">
          <RequestCard
            thread={thread}
            request={item.request}
            actionable={item.actionable}
            onOptimisticAnswer={onOptimisticAnswer}
            onAnswered={onAnswered}
            onRevertAnswer={onRevertAnswer}
            onConflict={onConflict}
          />
        </li>
      );
    case "error":
      return (
        <li className="chat-error" role="alert">
          <WarningIcon />
          <span>{safeInline(item.text)}</span>
          {item.code && <span className="chat-error-code">{item.code}</span>}
        </li>
      );
    case "notice":
      return <li className="chat-notice">{item.text}</li>;
    case "compaction":
      return (
        <li className="chat-compaction" role="separator" aria-label="Conversation compacted">
          <span>
            Earlier conversation was summarized by {safeInline(harnessName(thread.harness)) || "the agent"}
          </span>
        </li>
      );
    case "notes_updated":
      return (
        <li className="chat-compaction chat-notes-updated" role="separator" aria-label="Project notes updated">
          <span>{notesUpdatedLabel(item.changed)}</span>
        </li>
      );
    case "meridian":
      return (
        <li className="chat-meridian">
          <span className="chat-origin">Meridian</span>
          <pre>{item.text}</pre>
        </li>
      );
  }
});

function RawEvents({ blocks }: { blocks: ThreadBlock[] }) {
  if (blocks.length === 0) return <p className="chat-empty">No events yet.</p>;
  return (
    <ol className="raw-events" aria-label="Raw Thread events">
      {blocks.map((block) => (
        <li key={block.id}>
          <div className="raw-event-heading">
            <strong>{safeInline(block.event?.type ?? block.kind)}</strong>
            <span>
              {safeInline(block.role)} · {safeInline(block.messageKind)}
            </span>
            <span className="mono">
              #{block.messageSequence}.{block.sequence}
            </span>
          </div>
          <pre>
            {boundedThreadText(
              JSON.stringify(
                { event: block.event, content: block.content },
                null,
                2,
              ),
            )}
          </pre>
        </li>
      ))}
    </ol>
  );
}

function useStickToBottom(content: unknown) {
  const ref = useRef<HTMLDivElement>(null);
  const stuck = useRef(true);
  const [away, setAway] = useState(false);
  const pin = useCallback(() => {
    const element = ref.current;
    if (element && stuck.current) element.scrollTop = element.scrollHeight;
  }, []);
  const onScroll = useCallback(() => {
    const element = ref.current;
    if (!element) return;
    const distance = element.scrollHeight - element.scrollTop - element.clientHeight;
    stuck.current = distance < STICK_THRESHOLD_PX;
    setAway(!stuck.current);
  }, []);
  const jump = useCallback(() => {
    stuck.current = true;
    setAway(false);
    pin();
  }, [pin]);
  useLayoutEffect(pin, [content, pin]);
  useEffect(() => {
    const element = ref.current?.firstElementChild;
    if (!element || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(pin);
    observer.observe(element);
    return () => observer.disconnect();
  }, [pin]);
  return { ref, onScroll, away, jump };
}

const commandKindLabels: Record<SlashCommand["kind"], string> = {
  prompt: "Prompt",
  action: "Action",
};

function SlashMenu({
  id,
  harness,
  commands,
  entries,
  active,
  onHover,
  onPick,
}: {
  id: string;
  harness: string;
  commands?: SlashCommand[];
  entries: SlashEntry[];
  active: number;
  onHover: (index: number) => void;
  onPick: (entry: SlashEntry) => void;
}) {
  const list = useRef<HTMLUListElement>(null);
  const menu = useRef<HTMLDivElement>(null);
  const highlight = useSlidingIndicator(menu, '[role="option"][aria-selected="true"]', [active, entries.length], "y");
  useEffect(() => {
    list.current
      ?.querySelector<HTMLElement>(`[data-index="${active}"]`)
      ?.scrollIntoView?.({ block: "nearest" });
  }, [active]);
  const firstControl = entries.findIndex((entry) => entry.type === "control");
  const commandCount = firstControl === -1 ? entries.length : firstControl;
  const option = (entry: SlashEntry, index: number) => (
    <li
      key={entry.key}
      id={`${id}-${index}`}
      data-index={index}
      role="option"
      aria-selected={index === active}
      className={`slash-option${index === active ? " active" : ""}`}
      onMouseDown={(event) => event.preventDefault()}
      onMouseMove={() => index !== active && onHover(index)}
      onClick={() => onPick(entry)}
    >
      {entry.type === "command" ? (
        <>
          <span className="slash-name">
            /{entry.command.name}
            {entry.command.hint && <span className="slash-hint"> {entry.command.hint}</span>}
            {entry.alias && <span className="slash-alias"> · /{entry.alias}</span>}
          </span>
          <span className="slash-description">{entry.command.description}</span>
          <span className={`slash-kind ${entry.command.kind}`}>
            {commandKindLabels[entry.command.kind]}
          </span>
        </>
      ) : (
        <>
          <span className="slash-name">{entry.control.label}</span>
          <span className="slash-description">{entry.control.description}</span>
        </>
      )}
    </li>
  );
  const agent = safeInline(harnessName(harness)) || "the agent";
  return (
    <div className={`slash-menu${highlight.ready ? " has-indicator" : ""}`}>
      <div className="slash-menu-list" ref={menu}>
        <span className="ui-sliding-indicator" style={highlight.style} aria-hidden="true" />
      <ul
        id={id}
        ref={list}
        role="listbox"
        aria-label="Commands"
      >
        <li role="presentation" className="slash-group">{agent} commands</li>
        {commandCount === 0 && (
          <li role="presentation" className="slash-empty">
            {commands === undefined
              ? `${agent} has not reported commands for this session.`
              : commands.length === 0
                ? `${agent} reported no commands.`
                : "No matching commands. Enter sends the text as a message."}
          </li>
        )}
        {entries.slice(0, commandCount).map((entry, index) => option(entry, index))}
        {firstControl !== -1 && (
          <>
            <li role="presentation" className="slash-group">Meridian</li>
            {entries.slice(firstControl).map((entry, index) => option(entry, firstControl + index))}
          </>
        )}
      </ul>
      </div>
    </div>
  );
}

type OutgoingMessage = {
  id: number;
  text: string;
  attachments: PendingAttachment[];
  delivery?: "steer";
  error?: MeridianAPIError;
  replay?: ThreadMessageError;
};

type ComposerDraft = {
  text: string;
  attachments: PendingAttachment[];
  reading?: boolean;
  original?: OutgoingMessage;
};

const EMPTY_DRAFT: ComposerDraft = { text: "", attachments: [] };

function sendMessage(target: Thread, item: OutgoingMessage) {
  const { replay } = item;
  if (!replay && !item.attachments.length) {
    return item.delivery
      ? api.sendThreadMessage(target.id, target.resourceVersion, item.text, item.delivery)
      : api.sendThreadMessage(target.id, target.resourceVersion, item.text);
  }
  // Replay an ambiguous POST exactly. Only a conflict calls for a refreshed
  // version; keep the same key even then so a durable message is never duplicated.
  const version = replay && replay.code !== "conflict"
    ? replay.expectedResourceVersion
    : target.resourceVersion;
  return api.sendThreadMessage(target.id, version, item.text, {
    idempotencyKey: replay?.idempotencyKey,
    delivery: item.delivery,
    attachments: attachmentPayload(item.attachments),
  });
}

function failureLabel(error: MeridianAPIError) {
  return error.code === "conflict" || (error.status && error.status >= 400 && error.status < 500)
    ? "Not sent"
    : "Delivery unconfirmed";
}

function QueuedError({ error }: { error: MeridianAPIError }) {
  if (error.code === "transcript_locked" || error.status === 423 || error.code === "transcript_corrupt") {
    return <ThreadError error={error} />;
  }
  return <p className="composer-attachment-error" role="alert">{boundedThreadText(error.message)}</p>;
}

function ThreadComposer({
  thread,
  activity,
  adapterKind,
  commands,
  ended,
  asleep = false,
  capsuleAsleep = false,
  waking = false,
  onWakingChange,
  stopPending,
  onStop,
  onNewSession,
  onOptimisticAdd,
  onOptimisticConfirm,
  onOptimisticRemove,
  onSent,
  onConflict,
  firstMessage,
  toolbar,
  models,
  addFilesRef,
}: {
  thread: Thread;
  activity: ChatActivity;
  adapterKind?: HarnessProfile["adapterKind"];
  commands?: SlashCommand[];
  ended: boolean;
  asleep?: boolean;
  capsuleAsleep?: boolean;
  waking?: boolean;
  onWakingChange?: (waking: boolean) => void;
  stopPending: boolean;
  onStop?: () => void;
  onNewSession?: () => void;
  onOptimisticAdd: (tempId: string, text: string, attachments: PendingAttachment[]) => void;
  onOptimisticConfirm: (tempId: string, serverMessageId?: string) => void;
  onOptimisticRemove: (tempId: string) => void;
  onSent: (updatedThread?: Thread) => void;
  onConflict: (updatedThread?: Thread) => Promise<void>;
  // No operator message is in the transcript yet, so the next one sent can
  // name an unnamed Capsule.
  firstMessage: boolean;
  // Controls above the message box, such as the lead's Agents button.
  toolbar?: ReactNode;
  // The harness's latest reported models; absent when it reports none.
  models?: ThreadModels;
  // The thread drop target calls this with files dropped outside the composer.
  addFilesRef?: RefObject<((files: File[]) => void) | null>;
}) {
  const [{ draft, queue }, setComposer] = useState<{ draft: ComposerDraft; queue: OutgoingMessage[] }>({
    draft: EMPTY_DRAFT,
    queue: [],
  });
  const { text: message, attachments, original } = draft;
  // Attachment changes drop the original even if the names still match.
  const retry = original?.text === message ? original : undefined;
  const setMessage = (text: string) =>
    setComposer((current) => ({ ...current, draft: { ...current.draft, text } }));
  const [attachmentError, setAttachmentError] = useState<string>();
  const [wakingStage, setWakingStage] = useState<string>();
  const [draftToken] = useState(() => Symbol("composer-draft"));
  const [active, setActive] = useState(0);
  const [dismissed, setDismissed] = useState<string>();
  const textarea = useRef<HTMLTextAreaElement>(null);
  const fileInput = useRef<HTMLInputElement>(null);
  const images = models?.images === true;
  const nextId = useRef(1);
  const inFlight = useRef<number | undefined>(undefined);
  useEffect(() => {
    // Attached files are part of the draft: a reload loses them too.
    const pending =
      draft.reading ||
      message.trim() !== "" ||
      attachments.length > 0 ||
      queue.some((item) => item.text.trim() !== "" || item.attachments.length > 0);
    trackComposerDraft(draftToken, pending);
    return () => trackComposerDraft(draftToken, false);
  }, [draftToken, draft.reading, message, attachments, queue]);
  const runningRef = useRef(false);
  const wokeOnSendRef = useRef(false);
  const menuId = useId();
  const queryClient = useQueryClient();
  const mutation = useMutation({
    networkMode: "always",
    retry: false,
    mutationFn: async ({ item }: { item: OutgoingMessage; queued: boolean }) => {
      let target = thread;
      wokeOnSendRef.current = false;
      if (target.state === "paused") {
        onWakingChange?.(true);
        setWakingStage(capsuleAsleep ? "Waking capsule…" : "Awakening session…");
        const resumed = await api.threadSession("resume", target.id, target.resourceVersion);
        target = resumed.thread;
        wokeOnSendRef.current = true;
        setWakingStage("Sending message…");
      } else if (capsuleAsleep) {
        onWakingChange?.(true);
        setWakingStage("Waking capsule…");
      }
      return sendMessage(target, item);
    },
    onMutate: ({ item, queued }) => {
      // A replay may already be in the streamed transcript.
      const tempId = queued || item.error ? undefined : `optimistic-${item.id}`;
      if (tempId) onOptimisticAdd(tempId, item.text, item.attachments);
      return { tempId, wasFirstMessage: firstMessage };
    },
    onSuccess: (result, { item, queued }, context) => {
      if (context?.tempId) {
        onOptimisticConfirm(context.tempId, result?.messageId);
      }
      if (queued) {
        setComposer((current) => ({
          ...current, queue: current.queue.filter((entry) => entry.id !== item.id),
        }));
      }
      if ((context?.wasFirstMessage ?? firstMessage) && item.text.trim()) {
        // Naming is cosmetic. The header already shows the same title, so a
        // failed rename leaves nothing wrong on the page.
        void nameThreadFromFirstMessage(queryClient, thread.capsuleId, item.text).catch(
          () => undefined,
        );
      }
      revokeAttachments(item.attachments);
      onSent(result?.thread);
    },
    onError: async (error, { item, queued }, context) => {
      if (context?.tempId) onOptimisticRemove(context.tempId);
      const failed = {
        ...item,
        error: normalizeAPIError(error),
        // A failed wake on a later attempt must not erase the original POST identity.
        replay: error instanceof ThreadMessageError ? error : item.replay,
      };
      setComposer((current) => {
        if (queued) {
          return {
            ...current,
            queue: current.queue.map((entry) => entry.id === item.id ? failed : entry),
          };
        }
        // Preserve inline text recovery only in the untouched, empty editor.
        // Typing and then deleting, or starting a file read, is a new draft.
        if (current.draft === EMPTY_DRAFT && !item.attachments.length && !item.delivery) {
          return { ...current, draft: { text: item.text, attachments: item.attachments, original: failed } };
        }
        return { ...current, queue: [...current.queue, failed] };
      });
      if (wokeOnSendRef.current || failed.error.code === "conflict") {
        await onConflict();
      }
    },
    onSettled: () => {
      inFlight.current = undefined;
      setWakingStage(undefined);
      onWakingChange?.(false);
    },
  });
  useLayoutEffect(() => {
    const element = textarea.current;
    if (!element) return;
    element.style.height = "auto";
    element.style.height = `${element.scrollHeight}px`;
  }, [message]);
  // The height also depends on the width, which changes as controls beside
  // the box (the model picker) appear or the window resizes. Re-measure then,
  // or a height taken while the box was narrow sticks until the next keystroke.
  useEffect(() => {
    const element = textarea.current;
    if (!element || typeof ResizeObserver === "undefined") return;
    let width = element.clientWidth;
    const observer = new ResizeObserver(() => {
      if (element.clientWidth === width) return;
      width = element.clientWidth;
      element.style.height = "auto";
      element.style.height = `${element.scrollHeight}px`;
    });
    observer.observe(element);
    return () => observer.disconnect();
  }, []);
  const turnRunning = activity !== "idle";
  const canSteer = adapterCanSteer(adapterKind);
  const canStop = turnRunning && onStop !== undefined && !stopPending && activity !== "stopping";
  const controls = useMemo(() => {
    const available: SlashControl[] = [];
    if (canStop) {
      available.push({ id: "stop", label: "Stop", description: "Stop the current turn" });
    }
    if (onNewSession) {
      available.push({
        id: "new-session",
        label: "Start fresh",
        description: "End this session and start a new one here. The agent won't see the conversation so far",
      });
    }
    return available;
  }, [canStop, onNewSession]);
  const query = slashQuery(message);
  const menuOpen = query !== undefined && dismissed !== message;
  const entries = useMemo(
    () => (query === undefined ? [] : filterSlashEntries(query, commands ?? [], controls)),
    [commands, controls, query],
  );
  const selected = Math.min(active, Math.max(entries.length - 1, 0));
  const pendingFiles = useRef<File[]>([]);
  const addFiles = useCallback(
    (files: File[]) => {
      if (!files.length) return;
      if (draft.reading) {
        setAttachmentError("Wait for the current files to finish loading.");
        return;
      }
      // Reserve synchronously: another paste, Enter, or Edit can run before
      // React commits the reading flag. Combine those files in selection order.
      pendingFiles.current = pendingFiles.current.concat(files);
      setComposer((current) => ({ ...current, draft: { ...current.draft, reading: true } }));
    },
    [draft.reading],
  );
  useEffect(() => {
    if (!draft.reading) return;
    // Read against the committed draft, not the attachments captured before
    // a submit earlier in this batch cleared the editor.
    let cancelled = false;
    void takeAttachments(attachments, pendingFiles.current, images)
      .catch(() => ({ items: attachments, error: "Could not read the file." }))
      .then(({ items, error }) => {
        if (cancelled) {
          revokeAttachments(items.slice(attachments.length));
          return;
        }
        pendingFiles.current = [];
        setComposer((current) => ({
          ...current,
          draft: items.length === attachments.length
            ? { ...current.draft, reading: false }
            : { text: current.draft.text, attachments: items },
        }));
        setAttachmentError(error);
      });
    return () => { cancelled = true; };
  }, [attachments, draft.reading, images]);
  useImperativeHandle(addFilesRef, () => addFiles, [addFiles]);
  const editorOccupied = Boolean(message || attachments.length || draft.reading);
  const takeBack = (item: OutgoingMessage) => {
    if (editorOccupied || pendingFiles.current.length || inFlight.current === item.id) return;
    setComposer((current) => ({
      queue: current.queue.filter((entry) => entry.id !== item.id),
      draft: { text: item.text, attachments: item.attachments, original: item.error ? item : undefined },
    }));
    setAttachmentError(undefined);
    textarea.current?.focus();
  };
  const removeQueued = (item: OutgoingMessage) => {
    if (inFlight.current === item.id) return;
    setComposer((current) => ({
      ...current, queue: current.queue.filter((entry) => entry.id !== item.id),
    }));
    revokeAttachments(item.attachments);
  };
  const isWaking = waking || Boolean(wakingStage);
  const sending = mutation.isPending ? mutation.variables.item.id : undefined;
  const busy = mutation.isPending || ended || isWaking;
  const send = (item: OutgoingMessage, queued: boolean) => {
    if (busy || inFlight.current !== undefined) return;
    inFlight.current = item.id;
    mutation.mutate({ item, queued });
  };
  const canSend =
    (message.trim().length > 0 || attachments.length > 0) &&
    !draft.reading && !busy && !(retry && turnRunning && !retry.delivery);
  const submit = (delivery?: "steer") => {
    if (!canSend || pendingFiles.current.length || inFlight.current !== undefined) return;
    const enqueue = turnRunning && !delivery && !retry;
    const item = retry ?? {
      id: nextId.current++,
      text: message,
      attachments,
      delivery,
    };
    setComposer((current) => ({
      draft: EMPTY_DRAFT,
      queue: enqueue ? [...current.queue, item] : current.queue,
    }));
    setAttachmentError(undefined);
    if (!enqueue) send(item, false);
  };
  const steer = () => {
    if (canSteer) submit("steer");
  };
  const flush = useEffectEvent(() => {
    const head = queue[0];
    if (head && !head.error) send(head, true);
  });
  const steering = mutation.isPending && mutation.variables.item.delivery === "steer";
  useEffect(() => {
    // An idle signal during Steer can precede its next running signal. Do
    // not treat the POST completing as another opportunity to flush.
    if (turnRunning || steering) runningRef.current = turnRunning;
    else if (runningRef.current && !busy) {
      runningRef.current = false;
      flush();
    }
  }, [busy, steering, turnRunning]);
  const pick = (entry: SlashEntry) => {
    if (entry.type === "control") {
      setMessage("");
      if (entry.control.id === "stop") onStop?.();
      else onNewSession?.();
      return;
    }
    setMessage(`/${entry.command.name} `);
    textarea.current?.focus();
  };
  const onKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if (event.nativeEvent.isComposing) return;
    if (menuOpen && entries.length > 0) {
      if (event.key === "ArrowDown" || event.key === "ArrowUp") {
        event.preventDefault();
        const step = event.key === "ArrowDown" ? 1 : -1;
        setActive((selected + step + entries.length) % entries.length);
        return;
      }
      if (event.key === "Tab" || (event.key === "Enter" && !event.shiftKey)) {
        event.preventDefault();
        pick(entries[selected]);
        return;
      }
    }
    if (menuOpen && event.key === "Escape") {
      event.preventDefault();
      setDismissed(message);
      return;
    }
    if ((event.metaKey || event.ctrlKey) && event.key === "Enter" && turnRunning && canSteer) {
      event.preventDefault();
      steer();
      return;
    }
    if (event.key === "Enter" && !event.shiftKey) {
      event.preventDefault();
      submit();
    }
  };
  const placeholder = ended
    ? "This session has ended. Restart it to send a message."
    : isWaking
      ? wakingStage ?? "Waking up…"
      : asleep
        ? "Asleep — send a message to awaken and continue…"
        : turnRunning
          ? canSteer
            ? "Queue a follow-up, or steer at the next tool boundary"
            : "Queue a follow-up for after this turn"
          : "Message the agent, or type / for commands";
  const title = asleep
    ? "Enter to awaken and send · Shift+Enter for a newline"
    : turnRunning
      ? canSteer
        ? "Enter to queue · ⌘Enter to steer · Shift+Enter for a newline"
        : "Enter to queue · Shift+Enter for a newline"
      : "Enter to send · Shift+Enter for a newline · / for commands";
  return (
    <section className="thread-composer" aria-label="Thread message composer">
      <div className="composer-frame">
        <div className="drop-hint" aria-hidden="true">
          <span>Drop files to attach</span>
        </div>
        {queue.length > 0 && (
          <ul className="composer-queue" aria-label="Queued follow-ups">
            {queue.map((item, index) => (
              <li key={item.id} className="composer-queue-item">
                <p className="composer-queue-when">
                  {sending === item.id ? "Sending…" : item.error ? failureLabel(item.error)
                    : turnRunning ? "After this turn" : "Queued"}
                </p>
                <p className="composer-queue-text">
                  {safeInline(item.text)}
                  {item.attachments.length > 0 &&
                    ` (${item.attachments.map((file) => file.name).join(", ")})`}
                </p>
                <div className="composer-queue-actions">
                  {(item.error || (!turnRunning && index === 0 && sending !== item.id)) && (
                    <button
                      type="button"
                      disabled={busy || (turnRunning && !item.delivery)}
                      onClick={() => send(item, true)}
                    >
                      {item.error ? "Retry" : "Send now"}
                    </button>
                  )}
                  <button
                    type="button"
                    className="secondary"
                    disabled={sending === item.id || editorOccupied}
                    title={editorOccupied ? "Finish your current draft before editing" : undefined}
                    onClick={() => takeBack(item)}
                  >
                    Edit
                  </button>
                  <button
                    type="button"
                    className="composer-queue-remove"
                    aria-label="Remove queued follow-up"
                    title="Remove"
                    disabled={sending === item.id}
                    onClick={() => removeQueued(item)}
                  >
                    <CloseIcon />
                  </button>
                </div>
                {item.error && sending !== item.id && <QueuedError error={item.error} />}
              </li>
            ))}
          </ul>
        )}
        {menuOpen && (
          <SlashMenu
            id={menuId}
            harness={thread.harness}
            commands={commands}
            entries={entries}
            active={selected}
            onHover={setActive}
            onPick={pick}
          />
        )}
        {toolbar && <div className="composer-toolbar">{toolbar}</div>}
        {attachments.length > 0 && (
          <ul className="composer-attachments" aria-label="Attachments">
            {attachments.map((item) => (
              <li
                key={item.id}
                className={
                  item.kind === "image" ? "composer-attachment composer-attachment-image" : "composer-attachment"
                }
              >
                {item.preview ? <img src={item.preview} alt="" /> : <FileIcon />}
                <span>{item.name}</span>
                <button
                  type="button"
                  className="composer-attachment-remove"
                  aria-label={`Remove ${item.name}`}
                  disabled={draft.reading}
                  onClick={() => {
                    if (item.preview) URL.revokeObjectURL(item.preview);
                    setComposer((current) => ({
                      ...current,
                      draft: {
                        text: current.draft.text,
                        reading: current.draft.reading,
                        attachments: current.draft.attachments.filter((entry) => entry.id !== item.id),
                      },
                    }));
                  }}
                >
                  <CloseIcon />
                </button>
              </li>
            ))}
          </ul>
        )}
        {attachmentError && (
          <p className="composer-attachment-error" role="alert">
            {attachmentError}
          </p>
        )}
        <form
          className={`composer-box${turnRunning ? " is-live" : ""}`}
          onSubmit={(event) => {
            event.preventDefault();
            submit();
          }}
        >
          <button
            type="button"
            className="composer-attach"
            aria-label="Attach files"
            title="Attach files"
            disabled={ended || draft.reading}
            onClick={() => fileInput.current?.click()}
          >
            <PlusIcon />
          </button>
          <input
            ref={fileInput}
            hidden
            type="file"
            multiple
            accept={attachmentAccept(images)}
            aria-label="Choose files"
            onChange={(event) => {
              addFiles(filesFromList(event.target.files));
              event.target.value = "";
            }}
          />
          <label className="sr-only" htmlFor="thread-message">
            Message
          </label>
          <textarea
            id="thread-message"
            ref={textarea}
            rows={1}
            maxLength={128 * 1024}
            disabled={ended}
            value={message}
            role="combobox"
            aria-autocomplete="list"
            aria-expanded={menuOpen}
            aria-controls={menuOpen ? menuId : undefined}
            aria-activedescendant={
              menuOpen && entries.length > 0 ? `${menuId}-${selected}` : undefined
            }
            onChange={(event) => {
              setMessage(event.target.value);
              setActive(0);
            }}
            onKeyDown={onKeyDown}
            onPaste={(event) => {
              const files = filesFromList(event.clipboardData.files);
              if (files.length === 0) return;
              event.preventDefault();
              addFiles(files);
            }}
            onBlur={() => setDismissed(message)}
            onFocus={() => setDismissed(undefined)}
            placeholder={placeholder}
            title={title}
          />
          <div className="composer-actions">
            {models && (
              <ThreadModelPicker
                thread={thread}
                models={models}
                disabled={ended || asleep || isWaking}
                onSwitched={onSent}
                onConflict={onConflict}
              />
            )}
            {retry ? (
              <button type="submit" className="composer-queue-send" disabled={!canSend}>
                Retry
              </button>
            ) : turnRunning ? (
              <>
                <button
                  type="submit"
                  className="composer-queue-send"
                  disabled={!canSend}
                >
                  Queue
                </button>
                {canSteer && (
                  <button
                    type="button"
                    className="composer-steer"
                    title="Deliver at the next tool boundary"
                    disabled={!canSend}
                    onClick={steer}
                  >
                    Steer
                  </button>
                )}
              </>
            ) : null}
            {((!retry && !turnRunning) || (turnRunning && onStop)) && (
              <div className={`composer-action-slot${turnRunning && onStop ? " is-stop" : ""}`}>
                <button
                  type={turnRunning ? "button" : "submit"}
                  className="composer-send"
                  aria-label="Send"
                  title="Send"
                  disabled={!canSend || turnRunning}
                  tabIndex={turnRunning ? -1 : 0}
                  aria-hidden={turnRunning || undefined}
                >
                  <SendIcon />
                </button>
                {onStop && (
                  <button
                    type="button"
                    className="composer-stop"
                    aria-label="Stop"
                    title="Stop"
                    disabled={!turnRunning || stopPending || activity === "stopping"}
                    tabIndex={turnRunning ? 0 : -1}
                    aria-hidden={!turnRunning || undefined}
                    onClick={onStop}
                  >
                    <StopIcon />
                  </button>
                )}
              </div>
            )}
          </div>
        </form>
        {isWaking && !ended && (
          <p className="composer-hint composer-waking" role="status">
            <ActivityDot />
            <span>{wakingStage ?? "Waking up…"}</span>
          </p>
        )}
        {retry?.error ? (
          <p className="composer-hint">
            {failureLabel(retry.error)}. Editing creates a new message.
          </p>
        ) : turnRunning && !ended && !isWaking && (
          <p className="composer-hint">{composerBusyHint(adapterKind, canSteer)}</p>
        )}
      </div>
      {retry?.error && <ThreadError error={retry.error} />}
    </section>
  );
}

function useElapsedSeconds(startedAt: string | undefined, active: boolean) {
  const startMs = startedAt ? Date.parse(startedAt) : Number.NaN;
  const valid = active && !Number.isNaN(startMs);
  const [seconds, setSeconds] = useState(() => (valid ? Math.floor((Date.now() - startMs) / 1000) : 0));
  useEffect(() => {
    if (!valid) {
      setSeconds(0);
      return;
    }
    const update = () => setSeconds(Math.floor((Date.now() - startMs) / 1000));
    update();
    const timer = window.setInterval(update, 1000);
    return () => window.clearInterval(timer);
  }, [startMs, valid]);
  return valid ? seconds : 0;
}

const EMPTY_LINKS: readonly ThreadLink[] = [];

function JumpToLatest({
  away,
  live,
  onJump,
}: {
  away: boolean;
  live: boolean;
  onJump: () => void;
}) {
  const reduced = usePrefersReducedMotion();
  const instant = reduced || isInstantMotion();
  const [present, setPresent] = useState(away);
  useLayoutEffect(() => {
    if (away) {
      setPresent(true);
      return;
    }
    if (instant) {
      setPresent(false);
      return;
    }
    const timer = window.setTimeout(() => setPresent(false), 240);
    return () => window.clearTimeout(timer);
  }, [away, instant]);
  if (!away && !present) return null;
  return (
    <button
      type="button"
      className={`chat-jump${away ? " is-visible" : ""}`}
      aria-label="Jump to latest"
      title="Jump to latest"
      onClick={onJump}
      onTransitionEnd={(event) => {
        if (event.target !== event.currentTarget || away) return;
        if (event.propertyName === "transform") setPresent(false);
      }}
    >
      {away && live && <span className="chat-jump-live" data-live="true" aria-hidden="true" />}
      <ArrowDownIcon />
    </button>
  );
}

type OptimisticMessage = {
  tempId: string;
  afterSeq: number;
  serverMessageId?: string;
  block: ThreadBlock;
};

export function ThreadConversation({
  thread,
  emptyState,
  projectId,
  blocks,
  replayCursor,
  raw,
  banners,
  earlier,
  endedNotice,
  canCompose,
  asleep = false,
  capsuleAsleep = false,
  waking = false,
  onWakingChange,
  stopPending,
  onStop,
  onNewSession,
  onRefresh,
}: {
  thread: Thread;
  projectId?: string;
  blocks: ThreadBlock[];
  // Replay can arrive after mount; only announce replies from the live stream.
  replayCursor?: number;
  raw: boolean;
  banners?: ReactNode;
  emptyState?: ReactNode;
  // Earlier sessions of this Capsule, shown above this transcript.
  earlier?: ReactNode;
  // Present once the session has ended; it follows the transcript and the
  // composer stays disabled until a new session starts.
  endedNotice?: ReactNode;
  canCompose: boolean;
  asleep?: boolean;
  capsuleAsleep?: boolean;
  waking?: boolean;
  onWakingChange?: (waking: boolean) => void;
  stopPending: boolean;
  onStop?: () => void;
  onNewSession?: () => void;
  onRefresh: (updatedThread?: Thread) => Promise<void>;
}) {
  const [optimistic, setOptimistic] = useState<OptimisticMessage[]>([]);
  const [initialCursor] = useState(() => blocks.at(-1)?.messageSequence ?? 0);
  const replyId = latestReplyId(blocks, replayCursor ?? initialCursor);
  const blocksRef = useRef(blocks);
  useLayoutEffect(() => {
    blocksRef.current = blocks;
  }, [blocks]);
  const pendingOptimistic = useMemo(() => {
    if (optimistic.length === 0) return optimistic;
    return optimistic.filter((entry) => {
      if (entry.serverMessageId && blocks.some((b) => b.messageId === entry.serverMessageId)) {
        return false;
      }
      return !blocks.some(
        (b) =>
          b.role === "user" &&
          b.messageSequence > entry.afterSeq &&
          (b.content ?? "") === (entry.block.content ?? ""),
      );
    });
  }, [blocks, optimistic]);
  const effectiveBlocks = useMemo(
    () =>
      pendingOptimistic.length === 0
        ? blocks
        : [...blocks, ...pendingOptimistic.map((entry) => entry.block)],
    [blocks, pendingOptimistic],
  );
  // Prune acknowledged optimistic entries from state once SSE delivers them.
  useEffect(() => {
    if (optimistic.length === 0) return;
    if (pendingOptimistic.length < optimistic.length) {
      setOptimistic(pendingOptimistic);
    }
  }, [optimistic, pendingOptimistic]);

  const commands = useMemo(() => latestThreadCommands(blocks), [blocks]);
  const firstMessage = useMemo(() => awaitingFirstMessage(blocks), [blocks]);
  const models = useMemo(() => latestThreadModels(blocks), [blocks]);
  const isLead = Boolean(thread.coordinationGrantId && !thread.parentThreadId);
  const profiles = useQuery(queries.harnessProfiles(thread.capsuleId));
  const [mcpLine, setMcpLine] = useState<{ server: string; line: string } | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    let stopped = false;
    void (async () => {
      try {
        const result = await streamMcpServerEvents({
          signal: controller.signal,
          fetch: streamFetch(controller.signal),
        });
        for await (const event of result.stream) {
          if (stopped) return;
          const text = typeof event === "string" ? event : JSON.stringify(event);
          let payload: { capsuleId?: string; name?: string; message?: string } = {};
          try {
            payload = JSON.parse(text) as typeof payload;
          } catch {
            payload = {};
          }
          setMcpLine((current) => nextMCPColdStart(current, payload, thread.capsuleId));
        }
      } catch {
        // The Station MCP gateway is optional.
      }
    })();
    return () => {
      stopped = true;
      controller.abort();
    };
  }, [thread.capsuleId]);
  const adapterKind = profileAdapterKind(profiles.data?.items, thread.harness);
  const links = useQuery({
    ...queries.threadLinks(thread.id),
    enabled: isLead,
  });
  const subagents = links.data?.items ?? EMPTY_LINKS;
  const showFlow = isLead && !raw && thread.state === "active";
  const flowController = useSubagentFlow(
    thread,
    subagents,
    links.isFetchedAfterMount && links.isSuccess,
    showFlow,
  );
  const [answers, setAnswers] = useState<ReadonlyMap<string, string>>(new Map());
  const baseChat = useMemo(
    () => buildThreadChat(blocks, thread.currentRunState, answers),
    [answers, blocks, thread.currentRunState],
  );
  const chat = useMemo(() => {
    if (pendingOptimistic.length === 0) return baseChat;
    const optimisticItems: ChatItem[] = pendingOptimistic.map((entry) => ({
      kind: "user",
      key: entry.tempId,
      text: entry.block.content ?? "",
      attachments: entry.block.attachments ?? [],
      createdAt: entry.block.createdAt,
    }));
    return {
      ...baseChat,
      items: [...baseChat.items, ...optimisticItems],
    };
  }, [baseChat, pendingOptimistic]);
  const scroll = useStickToBottom(raw ? effectiveBlocks : chat);
  const onOptimisticAnswer = useCallback((id: string, answer: string) => {
    setAnswers((current) => new Map(current).set(id, answer));
  }, []);
  const onAnswered = useCallback(
    (id: string, answer: string, updatedThread?: Thread) => {
      setAnswers((current) => new Map(current).set(id, answer));
      if (updatedThread) {
        void onRefresh(updatedThread);
      }
    },
    [onRefresh],
  );
  const onRevertAnswer = useCallback((id: string) => {
    setAnswers((current) => {
      if (!current.has(id)) return current;
      const next = new Map(current);
      next.delete(id);
      return next;
    });
  }, []);
  const onOptimisticAdd = useCallback(
    (tempId: string, text: string, pendingAttachments: PendingAttachment[]) => {
      const currentBlocks = blocksRef.current;
      const maxSeq = currentBlocks.reduce(
        (max, b) => (b.messageSequence > max ? b.messageSequence : max),
        0,
      );
      const block: ThreadBlock = {
        id: tempId,
        messageId: tempId,
        messageSequence: maxSeq + 1,
        sequence: 1,
        role: "user",
        messageKind: "prompt",
        kind: "text",
        content: text,
        ...(pendingAttachments.length > 0
          ? {
              attachments: pendingAttachments.map((file) => ({
                name: file.name,
                mediaType: file.mediaType,
                size: file.size,
                path: file.name,
                kind: file.kind,
              })),
            }
          : {}),
        createdAt: new Date().toISOString(),
      };
      setOptimistic((current) => [...current, { tempId, afterSeq: maxSeq, block }]);
      scroll.jump();
    },
    [scroll.jump],
  );
  const onOptimisticConfirm = useCallback((tempId: string, serverMessageId?: string) => {
    if (!serverMessageId) return;
    setOptimistic((current) =>
      current.map((entry) =>
        entry.tempId === tempId ? { ...entry, serverMessageId } : entry,
      ),
    );
  }, []);
  const onOptimisticRemove = useCallback((tempId: string) => {
    setOptimistic((current) => current.filter((entry) => entry.tempId !== tempId));
  }, []);
  const label = activityLabels[chat.activity];
  const showSubagentFlow = showFlow && flowController.flow.lanes.length > 0;
  const flowAnchor = useMemo(
    () => (showSubagentFlow ? findSubagentFlowAnchor(chat.items, flowController.flow.lanes) : chat.items.length),
    [showSubagentFlow, chat.items, flowController.flow.lanes],
  );
  const timerActive = chat.activity === "working" || chat.activity === "waiting";
  const lastItem = chat.items.at(-1);
  const thinkingBetweenSteps =
    chat.activity === "working" && !chat.activeFocus && lastItem?.kind === "tools" && lastItem.active;
  const focusLabel =
    chat.activity === "working" && chat.activeFocus
      ? chat.activeFocus
      : thinkingBetweenSteps
        ? "Thinking…"
        : label;
  const mergedLiveKey =
    chat.activity === "working" &&
    !chat.livePlan &&
    focusLabel &&
    lastItem?.kind === "tools" &&
    lastItem.active
      ? lastItem.key
      : undefined;
  const liveToolStatus = useMemo<LiveToolStatus | undefined>(
    () =>
      mergedLiveKey && focusLabel
        ? { label: focusLabel, startedAt: chat.turnStartedAt, active: timerActive }
        : undefined,
    [mergedLiveKey, focusLabel, chat.turnStartedAt, timerActive],
  );
  const agentsButton = useRef<HTMLButtonElement>(null);
  const subagentFlow = showSubagentFlow ? (
    <li key="subagent-flow" className="chat-subagent-flow">
      <SubagentLanes
        key={thread.id}
        lead={thread}
        links={subagents}
        fresh={links.isFetchedAfterMount && links.isSuccess}
        stale={links.isError}
        reviewSpawns={() => {
          const button = agentsButton.current;
          button?.focus();
          if (button?.getAttribute("aria-expanded") === "false") button.click();
        }}
        flowController={flowController}
      />
    </li>
  ) : null;
  const toolbar = isLead ? <SubagentsButton thread={thread} buttonRef={agentsButton} /> : undefined;
  const addFilesRef = useRef<((files: File[]) => void) | null>(null);
  const [dropOver, setDropOver] = useState(false);
  const onDragOver = (event: DragEvent) => {
    if (!canCompose || !event.dataTransfer.types?.includes("Files")) return;
    event.preventDefault();
    setDropOver(true);
  };
  return (
    <MCPColdStart.Provider value={mcpLine}>
    <div
      className={dropOver ? "thread-conversation drop-target" : "thread-conversation"}
      onDragOver={onDragOver}
      onDragLeave={(event) => {
        if (event.currentTarget.contains(event.relatedTarget as Node | null)) return;
        setDropOver(false);
      }}
      onDrop={(event) => {
        if (!canCompose || !event.dataTransfer.types?.includes("Files")) return;
        event.preventDefault();
        setDropOver(false);
        addFilesRef.current?.(filesFromList(event.dataTransfer.files));
      }}
    >
      {/* Keep live regions mounted and separate from streaming text and timers. */}
      <span className="sr-only" role="status" aria-atomic="true">
        {activityAnnouncements[chat.activity]}
      </span>
      <span className="sr-only" aria-live="polite" aria-atomic="true">
        {replyId && <span key={replyId}>New reply from the agent.</span>}
      </span>
      <div className="thread-scroll-frame">
        <div className="thread-scroll" ref={scroll.ref} onScroll={scroll.onScroll}>
          <div className="thread-scroll-content">
            {banners}
            {!raw && earlier}
            {raw ? (
              <RawEvents blocks={effectiveBlocks} />
            ) : chat.items.length === 0 && !label && !showSubagentFlow ? (
              emptyState ?? <p className="chat-empty">No messages yet.</p>
            ) : (
              <ol className="chat-transcript" aria-label="Thread transcript">
                {(() => {
                  const entries = chat.items.map((item) => (
                    <ChatEntry
                      key={item.key}
                      item={item}
                      thread={thread}
                      projectId={projectId}
                      links={subagents}
                      liveToolStatus={mergedLiveKey === item.key ? liveToolStatus : undefined}
                      onOptimisticAnswer={onOptimisticAnswer}
                      onAnswered={onAnswered}
                      onRevertAnswer={onRevertAnswer}
                      onConflict={onRefresh}
                    />
                  ));
                  if (subagentFlow) {
                    entries.splice(Math.min(flowAnchor, entries.length), 0, subagentFlow);
                  }
                  return entries;
                })()}
                {chat.livePlan && (
                  <li className="chat-plan chat-plan-live">
                    <ThreadPlanCard plan={chat.livePlan} active />
                  </li>
                )}
                {focusLabel && !mergedLiveKey && (
                  <li className="chat-working">
                    <span className="chat-working-label">
                      <ActivityDot />
                      <span className="shimmer">{focusLabel}</span>
                      <WorkingTimer startedAt={chat.turnStartedAt} active={timerActive} />
                    </span>
                    {chat.activity === "starting" && (
                      <ProgressBar label="Waiting for the first response" />
                    )}
                  </li>
                )}
              </ol>
            )}
            {endedNotice && <div className="session-ended-frame">{endedNotice}</div>}
          </div>
        </div>
        <JumpToLatest
          away={scroll.away}
          live={chat.activity === "working" || chat.activity === "starting"}
          onJump={scroll.jump}
        />
      </div>
      {isLead && <SubagentNeedsYouTray links={subagents} />}
      {!canCompose && isLead && (
        <section className="thread-composer" aria-label="Thread controls">
          <div className="composer-frame">
            <div className="composer-toolbar">{toolbar}</div>
          </div>
        </section>
      )}
      {canCompose && (
        <ThreadComposer
          toolbar={toolbar}
          models={models}
          thread={thread}
          activity={chat.activity}
          adapterKind={adapterKind}
          commands={commands}
          ended={Boolean(endedNotice)}
          asleep={asleep}
          capsuleAsleep={capsuleAsleep}
          waking={waking}
          onWakingChange={onWakingChange}
          stopPending={stopPending}
          onStop={onStop}
          onNewSession={onNewSession}
          onOptimisticAdd={onOptimisticAdd}
          onOptimisticConfirm={onOptimisticConfirm}
          onOptimisticRemove={onOptimisticRemove}
          onSent={(updatedThread) => {
            scroll.jump();
            void onRefresh(updatedThread);
          }}
          onConflict={onRefresh}
          firstMessage={firstMessage}
          addFilesRef={addFilesRef}
        />
      )}
    </div>
    </MCPColdStart.Provider>
  );
}
