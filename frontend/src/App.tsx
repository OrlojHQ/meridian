import { SettingsRedirect } from "./settings/settingsNavigation";
import { moveTab } from "./components/ui/focus";
import { AuthenticationState } from "./components/Authentication";
import {
  useMutation,
  useQuery,
  useQueryClient,
  type UseQueryResult,
} from "@tanstack/react-query";
import { lazy, memo, Suspense, useEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import {
  Link,
  Navigate,
  Route,
  Routes,
  useLocation,
  useNavigate,
  useParams,
  useSearchParams,
} from "react-router-dom";

import { api, normalizeAPIError } from "./api/client";
import { followRunEvents, runEventLimit, type StreamStatus } from "./api/events";
import type {
  Capabilities,
  Capsule,
  GitResult,
  HarnessSetup,
  CapsulePage,
  Moment,
  PreviewTicket,
  ProjectPage,
  Run,
  RunEvent,
  RunPage,
  Thread,
  ThreadLink,
  TimelineView,
} from "./api/generated/types.gen";
import { queries } from "./api/queries";
import { olderPackRelease } from "./api/harnessPacks";
import { Home } from "./components/Home";
import { CapsuleChecks } from "./components/CapsuleChecks";
import { CapsuleStartup, useCapsuleLaunch } from "./components/CapsuleStartup";
import { CapsuleGitHubAccessNotice } from "./components/CapsuleGitHubAccessNotice";
import { CapsuleProfilePanel, SetupChangedNote } from "./components/CapsuleProfilePanel";
import { ShipPanel } from "./components/CreatePullRequest";
import { DeliveryDecision } from "./components/DeliveryDecision";
import { RuntimeGoneNotice } from "./components/RuntimeGoneNotice";
import { isRepositoryAccessFailure, isRuntimeGoneFailure, isStarting } from "./components/startup";
import {
  capsuleSearch,
  leadThreadIds,
  openSubagentIds,
  SubagentTabsContext,
  useLinkedSubagents,
  type SubagentTabs,
} from "./components/subagentTabs";
import { safeInline } from "./components/threadText";
import { WorkspaceSkeleton } from "./components/ui/loading";
import {
  ThreadCreate,
  ThreadDetail,
  ThreadFleet,
} from "./components/Threads";
import { PendingReviewNotice } from "./components/ReviewComments";
import { Dialog } from "./components/ui/Dialog";
import { ErrorBoundary } from "./components/ui/ErrorBoundary";
import { Menu as ActionsMenu, type MenuItem as ActionsMenuItem } from "./components/ui/Menu";
import { HarnessMark } from "./components/ui/HarnessMark";
import { CloseIcon, ThreadIcon } from "./components/ui/Icons";
import { StateBadge } from "./components/ui/StateBadge";
import {
  ActivityDot,
  AppShell,
  sessionPath,
} from "./shell/AppShell";
import {
  capsuleSessions,
  currentThread,
  sessionName,
  type ActivityGroup,
  defaultSession,
  destinationAfterCapsuleDelete,
  formatExpiry,
  harnessName,
  headerAttention,
  pinnedSetupText,
  relativeTime,
  TERMINAL_SESSION,
} from "./shell/capsuleActivity";
import { pullRequestNumberFromUrl, safeHttpsUrl } from "./shell/checks";
import { agentMayEditWorkspace, deliveryHasChanges } from "./shell/deliveryDraft";
import {
  displayThreadTitle,
  firstUserText,
  isGeneratedThreadName,
  pullRequestBodyFromMessage,
  pullRequestTitleFromMessage,
} from "./shell/threadTitle";
import { isApplePlatform, requestedCapsuleAction } from "./shell/paletteCommands";

export { AuthenticationState };

const TerminalView = lazy(() =>
  import("./components/Terminal").then((module) => ({
    default: module.TerminalView,
  })),
);
const ProjectSettings = lazy(() =>
  import("./components/ProjectSettings").then((module) => ({
    default: module.ProjectSettings,
  })),
);
const NoteProposalReview = lazy(() =>
  import("./components/NoteProposalReview").then((module) => ({
    default: module.NoteProposalReview,
  })),
);

function ErrorState({ error }: { error: unknown }) {
  const normalized = normalizeAPIError(error);
  if (normalized.status === 401) return <AuthenticationState />;
  return (
    <section className="error-state" role="alert">
      <h2>Request failed</h2>
      <p>{normalized.message}</p>
      <button type="button" onClick={() => window.location.reload()}>
        Retry
      </button>
    </section>
  );
}

export function PreviewCard({
  capsuleId = "",
  capsuleState = "Ready",
}: {
  capsuleId?: string;
  capsuleState?: Capsule["state"];
}) {
  const capabilities = useQuery(queries.capabilities());
  const ports = useQuery({
    ...queries.previewPorts(capsuleId),
    enabled: Boolean(capsuleId) && capabilities.data?.preview === true,
  });
  const [ticket, setTicket] = useState<PreviewTicket & { port: number }>();
  const [expired, setExpired] = useState(false);
  const issue = useMutation({
    mutationFn: (port: number) => api.previewTicket(capsuleId, port),
    onSuccess: (value, port) => {
      setTicket({ port, ...value });
      setExpired(Date.parse(value.expiresAt) <= Date.now());
    },
  });
  useEffect(() => {
    if (!ticket) return;
    const delay = Math.max(0, Date.parse(ticket.expiresAt) - Date.now());
    const timer = window.setTimeout(() => setExpired(true), delay);
    return () => window.clearTimeout(timer);
  }, [ticket]);
  if (capabilities.isPending) return <p role="status">Checking preview capability…</p>;
  if (capabilities.isError) return <ErrorState error={capabilities.error} />;
  return (
    <section className="panel">
      <h2>Previews</h2>
      {!capabilities.data.preview ? (
        <p className="notice">
          Unavailable. This provider does not expose bounded port discovery and
          Capsule-scoped proxying.
        </p>
      ) : capsuleState !== "Ready" ? (
        <p className="warning" role="alert">
          Preview links are revoked when a Capsule is sealed or deletion starts.
          This Capsule is {capsuleState}.
        </p>
      ) : ports.isPending ? (
        <p role="status">Discovering Capsule ports…</p>
      ) : ports.isError ? (
        <ErrorState error={ports.error} />
      ) : ports.data.items.length === 0 ? (
        <p className="notice">No loopback-reachable HTTP ports are listening in this Capsule.</p>
      ) : (
        <>
          <ul className="resource-list" aria-label="Discovered preview ports">
            {ports.data.items.map(({ port }) => (
              <li key={port}>
                <span className="mono">Port {port}</span>
                <button
                  type="button"
                  disabled={issue.isPending}
                  onClick={() => issue.mutate(port)}
                >
                  Create preview link
                </button>
              </li>
            ))}
          </ul>
          {issue.isError && <ErrorState error={issue.error} />}
          {ticket && (
            expired ? (
              <p className="warning" role="alert">
                Preview link for port {ticket.port} expired. Create a new link.
              </p>
            ) : (
              <p className="notice">
                <a href={ticket.url} target="_blank" rel="noreferrer">
                  Open port {ticket.port} preview
                </a>{" "}
                · reusable until {new Date(ticket.expiresAt).toLocaleTimeString()}
              </p>
            )
          )}
        </>
      )}
    </section>
  );
}

const activeRunStates: Run["state"][] = ["Queued", "Starting", "Running", "Cancelling"];

export const isActiveRun = (run: Run) => activeRunStates.includes(run.state);

// A structured Thread's Run is stopped through its Thread session so the
// adapter shuts down cleanly; any other Run is cancelled directly.
async function stopRun(run: Run, threads: Thread[]): Promise<void> {
  const thread = threads.find((item) => item.currentRunId === run.id);
  if (thread) {
    await api.threadSession("cancel", thread.id, thread.resourceVersion);
    return;
  }
  await api.cancelRun(run.id, run.resourceVersion);
}

function ActiveRuns({
  runs,
  threads,
}: {
  runs: Run[];
  threads: Thread[];
}) {
  const queryClient = useQueryClient();
  const stop = useMutation({
    mutationFn: (run: Run) => stopRun(run, threads),
    onSettled: async (_result, _error, run) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ["runs", run.capsuleId] }),
        queryClient.invalidateQueries({ queryKey: ["threads", run.capsuleId] }),
      ]);
    },
  });
  return (
    <>
      <ul className="active-runs" aria-label="Running sessions">
        {runs.map((run) => {
          const stopping =
            run.state === "Cancelling" || (stop.isPending && stop.variables?.id === run.id);
          return (
            <li key={run.id}>
              <HarnessMark harness={run.harness} />
              <span>
                {harnessName(run.harness)}
                {threads.some((thread) => thread.currentRunId === run.id)
                  ? " task session"
                  : " terminal"}
              </span>
              <button
                type="button"
                disabled={stopping}
                onClick={() => stop.mutate(run)}
              >
                {stopping ? "Stopping…" : "Stop"}
              </button>
              {stopping && (
                <p className="notice" role="status">
                  Stopping this session. If the harness does not answer, it will be ended.
                </p>
              )}
            </li>
          );
        })}
      </ul>
      {stop.isError && <ErrorState error={stop.error} />}
    </>
  );
}

function CapsuleMenu({
  capsule,
  pauseSupported = true,
  snapshotSupported = true,
  capabilitiesKnown = true,
  runs = [],
  threads = [],
  onSetupDetails,
}: {
  capsule: Capsule;
  pauseSupported?: boolean;
  snapshotSupported?: boolean;
  capabilitiesKnown?: boolean;
  runs?: Run[];
  threads?: Thread[];
  onSetupDetails?: () => void;
}) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const location = useLocation();
  const handledRequest = useRef("");
  const [pendingAction, setPendingAction] = useState<"delete" | "seal">();
  // Same list the sidebar groups under the Project. Kept warm so a delete can
  // choose a sibling from cache the moment the daemon accepts it.
  const siblings = useQuery(queries.mainCapsules(capsule.projectId));
  const projects = useQuery(queries.projects());
  const mutation = useMutation<unknown, Error, "pause" | "resume" | "delete" | "seal" | "delete-force">({
    mutationFn: (action: "pause" | "resume" | "delete" | "seal" | "delete-force") => {
      if (action === "seal") {
        return api.seal(capsule.id, capsule.resourceVersion);
      }
      if (action === "delete-force") {
        return api.lifecycle("delete", capsule.id, capsule.resourceVersion, undefined, true);
      }
      return api.lifecycle(action, capsule.id, capsule.resourceVersion);
    },
    onSuccess: async (_value, action) => {
      // Leave on the accepted delete, while the Capsule is still Deleting.
      // Waiting for state Deleted would keep this page up, and would also
      // send a direct visit to an already-deleted Capsule away.
      if (action === "delete" || action === "delete-force") {
        const siblingKey = queries.mainCapsules(capsule.projectId).queryKey;
        let items =
          queryClient.getQueryData<CapsulePage>(siblingKey)?.items ?? siblings.data?.items;
        if (!items) {
          try {
            items = (await queryClient.ensureQueryData(queries.mainCapsules(capsule.projectId)))
              .items;
          } catch {
            items = [];
          }
        }
        let knownProjects =
          queryClient.getQueryData<ProjectPage>(queries.projects().queryKey)?.items ??
          projects.data?.items;
        if (!knownProjects) {
          try {
            knownProjects = (await queryClient.ensureQueryData(queries.projects())).items;
          } catch {
            knownProjects = [];
          }
        }
        navigate(
          destinationAfterCapsuleDelete(
            capsule,
            items,
            knownProjects.some((item) => item.id === capsule.projectId),
          ),
          { replace: true },
        );
      }
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ["capsule", capsule.id] }),
        queryClient.invalidateQueries({ queryKey: ["capsules", capsule.projectId] }),
        queryClient.invalidateQueries({ queryKey: ["board"] }),
      ]);
    },
  });
  const canPause = pauseSupported && capsule.state === "Ready" && capsule.desiredState !== "Paused";
  const canResume =
    pauseSupported &&
    (capsule.state === "Paused" || (capsule.state === "Ready" && capsule.desiredState === "Paused"));
  const canSeal = snapshotSupported && ["Ready", "Paused"].includes(capsule.state);
  const canDelete = !["Sealed", "Deleting", "Deleted"].includes(capsule.state);
  // Deleting a lead deletes the subagents it started (ADR 0029).
  const isLead = leadThreadIds(threads).length > 0;
  // meridiand refuses to delete a Capsule while any Run is active.
  const activeRuns = runs.filter(isActiveRun);
  const blockedByRuns = pendingAction === "delete" && activeRuns.length > 0;

  // The command palette asks for lifecycle actions through history state so
  // this menu stays their only owner. Seal and Delete open the confirmation
  // and never run from the request itself.
  const requested = requestedCapsuleAction(location.state);
  useEffect(() => {
    if (!requested || !capabilitiesKnown || handledRequest.current === location.key) return;
    handledRequest.current = location.key;
    navigate(
      { pathname: location.pathname, search: location.search, hash: location.hash },
      { replace: true, state: null },
    );
    if (requested === "pause" && canPause) mutation.mutate("pause");
    else if (requested === "resume" && canResume) mutation.mutate("resume");
    else if (requested === "seal" && canSeal) setPendingAction("seal");
    else if (requested === "delete" && canDelete) setPendingAction("delete");
  }, [
    requested,
    capabilitiesKnown,
    location,
    navigate,
    mutation,
    canPause,
    canResume,
    canSeal,
    canDelete,
  ]);

  const items: ActionsMenuItem[] = [];
  if (onSetupDetails) {
    items.push({ label: "Setup details", onSelect: onSetupDetails });
  }
  if (canPause) {
    items.push({ label: "Pause", onSelect: () => mutation.mutate("pause") });
  }
  if (canResume) {
    items.push({ label: "Awaken", onSelect: () => mutation.mutate("resume") });
  }
  items.push({
    label: "Open lineage",
    onSelect: () => navigate(`/ui/timelines/${encodeURIComponent(capsule.timelineId)}`),
  });
  if (canSeal) {
    items.push({ label: "Seal…", danger: true, onSelect: () => setPendingAction("seal") });
  }
  if (canDelete) {
    items.push({ label: "Delete…", danger: true, onSelect: () => setPendingAction("delete") });
  }
  return (
    <>
      <ActionsMenu
        label="Capsule actions"
        items={items.map((item) => ({ ...item, disabled: mutation.isPending }))}
      />
      {(mutation.isError || pendingAction) && (
        <div className="capsule-bar-notice">
          {mutation.isError && <ErrorState error={mutation.error} />}
          {/* The capsule bar's backdrop filter would otherwise become the
              fixed confirmation's containing block and clip it. */}
          {pendingAction && createPortal(
            <section
              className="confirm-dialog"
              role="alertdialog"
              aria-modal="true"
              aria-labelledby="capsule-action-title"
              onKeyDown={(event) => {
                if (event.key === "Escape") setPendingAction(undefined);
              }}
            >
              <h2 id="capsule-action-title">
                {pendingAction === "seal"
                  ? `Seal ${capsule.name}?`
                  : `Delete ${capsule.name}?`}
              </h2>
              <p>
                {pendingAction === "seal"
                  ? "Sealing captures a final Moment and makes this Capsule immutable."
                  : isLead
                    ? "Deletion stops the Capsule and revokes its active preview links. The subagents it started are deleted too; promoted ones are kept."
                    : "Deletion stops the Capsule and revokes its active preview links."}
              </p>
              {blockedByRuns && (
                <>
                  <p className="notice" role="status">
                    Stop {activeRuns.length === 1 ? "this session" : "these sessions"} before
                    deleting. Anything the agent hasn't saved in the workspace is lost.
                  </p>
                  <ActiveRuns runs={activeRuns} threads={threads} />
                  {mutation.isPending && (
                    <p className="notice" role="status">
                      Stopping sessions. A harness that does not answer is ended, then the Capsule is deleted.
                    </p>
                  )}
                  {mutation.isError && <p role="alert">{normalizeAPIError(mutation.error).message}</p>}
                </>
              )}
              <div className="actions">
                {pendingAction === "delete" && blockedByRuns && (
                  <button
                    type="button"
                    className="danger"
                    disabled={mutation.isPending}
                    onClick={() => mutation.mutate("delete-force")}
                  >
                    {mutation.isPending ? "Stopping sessions…" : "Force stop and delete"}
                  </button>
                )}
                <button
                  type="button"
                  className="danger"
                  disabled={mutation.isPending || blockedByRuns}
                  onClick={() => {
                    const action = pendingAction;
                    setPendingAction(undefined);
                    mutation.mutate(action);
                  }}
                >
                  Confirm {pendingAction}
                </button>
                <button
                  type="button"
                  className="secondary"
                  autoFocus
                  onClick={() => setPendingAction(undefined)}
                >
                  Keep Capsule
                </button>
              </div>
            </section>,
            document.body,
          )}
        </div>
      )}
    </>
  );
}

export { ShipPanel };

type ActivityWindow = {
  events: RunEvent[];
  older: boolean;
  gap?: { missingAfter: number; availableFrom: number };
};

function appendActivity(current: ActivityWindow, batch: RunEvent[]): ActivityWindow {
  let gap = current.gap;
  for (const event of batch) {
    if (event.type !== "run.runtime_gap" || !event.metadata) continue;
    const { missingAfter, availableFrom } = event.metadata;
    if (
      typeof missingAfter === "number" && Number.isSafeInteger(missingAfter) && missingAfter >= 0 &&
      typeof availableFrom === "number" && Number.isSafeInteger(availableFrom) &&
      availableFrom > missingAfter + 1
    ) {
      gap = { missingAfter, availableFrom };
    }
  }
  const events = current.events.concat(batch);
  return {
    events: events.slice(-runEventLimit),
    older: current.older || events.length > runEventLimit,
    gap,
  };
}

const EventRow = memo(function EventRow({ event }: { event: RunEvent }) {
  return (
    <li>
      <span className="mono">#{event.sequence}</span>
      <strong>{event.type}</strong>
      <time dateTime={event.timestamp}>{new Date(event.timestamp).toLocaleString()}</time>
      {event.metadata && <code>{JSON.stringify(event.metadata)}</code>}
    </li>
  );
});

export function EventActivity({ runId, terminal = false }: { runId: string; terminal?: boolean }) {
  return <RunActivity key={runId} runId={runId} terminal={terminal} />;
}

function RunActivity({ runId, terminal }: { runId: string; terminal: boolean }) {
  const [startedTerminal] = useState(terminal);
  const [streamStatus, setStreamStatus] = useState<StreamStatus>(terminal ? "closed" : "connecting");
  const [live, setLive] = useState<ActivityWindow>();
  const [drainError, setDrainError] = useState<unknown>();
  const replay = useQuery(queries.events(runId, runEventLimit));
  const seed = useMemo(() => replay.data && appendActivity(
    { events: [], older: replay.data.more }, replay.data.items,
  ), [replay.data]);
  const committed = useRef<number | undefined>(undefined);

  useEffect(() => {
    // A tail requested after completion is already drained. If the Run
    // finishes while mounted, abort SSE and drain from the last *flushed*
    // batch; the stream may still have events waiting on its batch timer.
    if (startedTerminal || !seed || !replay.data) return;
    const controller = new AbortController();
    void followRunEvents(
      runId,
      committed.current ?? replay.data.nextCursor,
      controller.signal,
      (batch) => {
        committed.current = batch.at(-1)?.sequence;
        setLive((current) => appendActivity(current ?? seed, batch));
      },
      setStreamStatus,
      terminal,
    ).catch((error) => {
      if (!controller.signal.aborted) setDrainError(error);
    });
    return () => controller.abort();
  }, [replay.data, runId, seed, startedTerminal, terminal]);

  if (replay.isError) return <ErrorState error={replay.error} />;
  const activity = live ?? seed;
  if (!activity) return <p role="status">Loading activity…</p>;
  const { events, older, gap } = activity;
  return (
    <section className="panel">
      <div className="section-heading">
        <h2>Activity</h2>
        <span className="connection" role="status">
          {drainError ? "incomplete" : terminal && streamStatus !== "closed" ? "finishing" : streamStatus}
          {" · "}cursor {events.at(-1)?.sequence ?? 0}
        </span>
      </div>
      {drainError != null && <ErrorState error={drainError} />}
      {gap && (
        <p className="warning" role="alert">
          Runtime event gap: missing after {gap.missingAfter}, available from {gap.availableFrom}.
        </p>
      )}
      {older && <p className="notice">Showing the latest {events.length} events. Older events are hidden.</p>}
      {events.length === 0 ? (
        <p className="empty-inline">No Run events yet.</p>
      ) : (
        <ol className="event-list">
          {events.map((event) => <EventRow key={event.sequence} event={event} />)}
        </ol>
      )}
    </section>
  );
}

function TerminalSession({
  capsule,
  runs,
  capabilities,
}: {
  capsule: Capsule;
  runs: UseQueryResult<RunPage>;
  capabilities: UseQueryResult<Capabilities>;
}) {
  const queryClient = useQueryClient();
  const harness = capsule.harness ?? "";
  const startNative = useMutation({
    mutationFn: () => api.startRun(capsule.id, harness),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ["runs", capsule.id] });
    },
  });
  const currentRun = runs.data?.items.find((run) =>
    ["Queued", "Starting", "Running", "Cancelling"].includes(run.state),
  ) ?? runs.data?.items[0];
  const reconnect = currentRun
    ? ["Queued", "Starting", "Running", "Cancelling"].includes(currentRun.state)
    : false;
  const canStartNative =
    capsule.state === "Ready" &&
    capabilities.data?.run === true &&
    !reconnect;
  const [confirmStop, setConfirmStop] = useState(false);
  const stopNative = useMutation({
    mutationFn: (run: Run) => api.cancelRun(run.id, run.resourceVersion),
    onSettled: async () => {
      setConfirmStop(false);
      await queryClient.invalidateQueries({ queryKey: ["runs", capsule.id] });
    },
  });
  const canStop =
    currentRun !== undefined &&
    ["Queued", "Starting", "Running"].includes(currentRun.state);
  return (
    <section className="primary-session" aria-label="Native harness terminal">
      <div className="section-heading">
        <div className="session-heading-title">
          <h2>{harnessName(currentRun?.harness ?? harness)} terminal</h2>
          {currentRun && <StateBadge state={currentRun.state} />}
        </div>
        <div className="session-heading-actions">
          {canStop && currentRun && !confirmStop && (
            <button type="button" onClick={() => setConfirmStop(true)}>
              Stop
            </button>
          )}
          {canStop && currentRun && confirmStop && (
            <span className="inline-confirm" role="group" aria-label="Confirm stop">
              <span>Stop {harnessName(harness)}?</span>
              <button
                type="button"
                className="danger"
                disabled={stopNative.isPending}
                onClick={() => stopNative.mutate(currentRun)}
              >
                {stopNative.isPending ? "Stopping…" : "Stop"}
              </button>
              <button type="button" className="secondary" onClick={() => setConfirmStop(false)}>
                Keep running
              </button>
            </span>
          )}
          {currentRun?.state === "Cancelling" && <span className="muted-copy">Stopping…</span>}
          {canStartNative && (
            <button
              type="button"
              className="primary-button"
              disabled={startNative.isPending}
              onClick={() => startNative.mutate()}
            >
              {startNative.isPending ? `Starting ${harness}…` : `Start ${harness}`}
            </button>
          )}
        </div>
      </div>
      {runs.isPending || capabilities.isPending ? (
        <WorkspaceSkeleton label="Preparing terminal…" />
      ) : runs.isError ? (
        <ErrorState error={runs.error} />
      ) : capabilities.isError ? (
        <ErrorState error={capabilities.error} />
      ) : !currentRun ? (
        isStarting(capsule) ? (
          <WorkspaceSkeleton label="Starting the terminal" />
        ) : (
          <p className="tool-empty">
            {canStartNative
              ? `Start ${harnessName(harness)} to open its interactive terminal.`
              : `${harnessName(harness)} is not running. The terminal is unavailable.`}
          </p>
        )
      ) : !reconnect ? (
        <div className="run-ended-state" role={currentRun.failure ? "alert" : "status"}>
          <strong>{currentRun.harness} is not running.</strong>
          <span>
            {currentRun.failure ||
              `The previous Run ended with state ${currentRun.state}.`}
          </span>
          {currentRun.finishedAt && (
            <time dateTime={currentRun.finishedAt}>
              Ended {new Date(currentRun.finishedAt).toLocaleString()}
            </time>
          )}
        </div>
      ) : (
        <ErrorBoundary compact resetKey={currentRun.id}>
          <Suspense fallback={<p role="status">Loading terminal renderer…</p>}>
            <TerminalView
              runId={currentRun.id}
              reconnect={reconnect}
              supported={capabilities.data.attach}
            />
          </Suspense>
        </ErrorBoundary>
      )}
      {startNative.isError && <ErrorState error={startNative.error} />}
      {stopNative.isError && <ErrorState error={stopNative.error} />}
    </section>
  );
}

const NEW_SESSION = "new";

function PinnedSetupLine({
  capsule,
  setups,
  known,
}: {
  capsule: Capsule;
  setups?: HarnessSetup[];
  known: boolean;
}) {
  const harness = capsule.harness?.replace(/-structured$/, "") ?? "";
  const saved = setups?.filter((item) => item.harness === harness && !item.deleted) ?? [];
  const current = known ? (saved.find((item) => item.default) ?? saved[0] ?? null) : undefined;
  const line = pinnedSetupText(capsule.pinnedHarnessSetups, capsule.harness, current);
  return line ? <p className="capsule-setup-pin">{line}</p> : null;
}

const subagentActivity: Record<ThreadLink["phase"], ActivityGroup> = {
  provisioning: "working",
  working: "working",
  idle: "idle",
  awaiting_operator: "attention",
  ended: "finished",
  failed: "finished",
};

// A subagent opened from the lead's Subagents panel. It is marked as a
// subagent so it is not mistaken for one of this Capsule's own sessions, and
// its close button only hides the tab: the subagent keeps running.
function SubagentTab({
  link,
  selected,
  onSelect,
  onClose,
}: {
  link: ThreadLink;
  selected: boolean;
  onSelect: () => void;
  onClose: () => void;
}) {
  const name = safeInline(link.name) || "Subagent";
  const closeLabel = `Close ${name} tab; the subagent keeps running`;
  const tab = useRef<HTMLButtonElement>(null);
  // A tab opened from the panel may land past the strip's scrolled edge.
  useEffect(() => {
    if (selected) tab.current?.scrollIntoView?.({ block: "nearest", inline: "nearest" });
  }, [selected]);
  return (
    <span className="session-tab-subagent" role="presentation">
      <button
        ref={tab}
        type="button"
        role="tab"
        id={`session-tab-${link.childThreadId}`}
        aria-selected={selected}
        tabIndex={selected ? 0 : -1}
        aria-controls="session-panel"
        aria-label={`${name}, subagent`}
        aria-keyshortcuts={isApplePlatform() ? "Delete Backspace" : "Delete"}
        title={`Subagent ${name}. It runs in its own Capsule.`}
        className={link.capsuleRemoved || link.archivedAt ? "archived" : undefined}
        onClick={onSelect}
        onKeyDown={(event) => {
          if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
          if (event.key === "Delete" || (event.key === "Backspace" && isApplePlatform())) {
            event.preventDefault();
            onClose();
          }
        }}
      >
        <ActivityDot group={link.capsuleRemoved ? "finished" : subagentActivity[link.phase]} />
        <HarnessMark harness={link.harness} />
        <span>{name}</span>
        <small className="session-tab-kind">Subagent</small>
      </button>
      <button
        type="button"
        className="session-tab-close"
        tabIndex={-1}
        aria-label={closeLabel}
        title={closeLabel}
        onClick={onClose}
      >
        <CloseIcon />
      </button>
    </span>
  );
}

export function CapsuleDetail() {
  const { capsuleId = "" } = useParams();
  const [searchParams, setSearchParams] = useSearchParams();
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const [prOpen, setPrOpen] = useState(false);
  const [setupOpen, setSetupOpen] = useState(false);
  const [editingTitle, setEditingTitle] = useState(false);
  const [titleDraft, setTitleDraft] = useState("");
  const skipTitleCommit = useRef(false);
  const capsule = useQuery(queries.capsule(capsuleId));
  const launch = useCapsuleLaunch(capsule.data);
  const capsuleState = capsule.data?.state;
  const capsuleIdleOrStopped =
    capsuleState === "Paused" ||
    capsuleState === "Sealed" ||
    capsuleState === "Deleted" ||
    capsuleState === "Failed";
  const runs = useQuery({
    ...queries.runs(capsuleId),
    refetchInterval: (query) => {
      if (capsuleIdleOrStopped) return false;
      const items = query.state.data?.items ?? [];
      return items.some(isActiveRun) ? 3_000 : 15_000;
    },
  });
  const capabilities = useQuery(queries.capabilities());
  const projects = useQuery(queries.projects());
  const structured =
    capabilities.data?.structured === true || (capsule.isSuccess && !capsule.data.harness);
  const threads = useQuery({
    ...queries.threads(capsuleId),
    enabled: Boolean(capsuleId) && structured,
  });
  const setups = useQuery({
    queryKey: ["harness-setups"],
    queryFn: api.harnessSetups,
    staleTime: 30_000,
    refetchOnWindowFocus: false,
  });
  const requestedSession = searchParams.get("session") ?? "";
  // A new Thread can appear in the sidebar before the session list. Reuse
  // that exact server-confirmed Thread; never send to a reserved intent ID.
  const launchThread = useQuery({
    ...queries.board(),
    enabled: false,
    refetchInterval: false,
    select: (board) => {
      if (!launch.completed || !requestedSession || threads.isError || threads.data?.items.length) return;
      return board.items.find(({ capsule, thread }) =>
        capsule.id === capsuleId && capsule.state === "Ready" &&
        thread?.id === requestedSession && thread.capsuleId === capsuleId && thread.state === "active",
      )?.thread;
    },
  }).data;
  const sessionThreads = launchThread ? [launchThread] : threads.data?.items;
  const current = currentThread(sessionThreads);
  // The installation capability says structured sessions exist somewhere;
  // only the Capsule's own harness profiles say whether it can start one, and
  // they are only needed when no Thread exists yet.
  const profiles = useQuery({
    ...queries.harnessProfiles(capsuleId),
    enabled:
      Boolean(capsuleId) &&
      structured &&
      !capsule.data?.harness &&
      capsule.data?.state === "Ready" &&
      threads.isSuccess &&
      current === undefined,
  });
  const deliveries = useQuery({
    ...queries.deliveries(capsuleId),
    enabled: Boolean(capsuleId) && capabilities.data?.delivery === true,
    refetchInterval: (query) => {
      if (capsuleIdleOrStopped) return false;
      const items = query.state.data?.items ?? [];
      const activeDelivery = items.some(
        (item) =>
          item.state === "queued" ||
          item.state === "proposed" ||
          item.state === "committing" ||
          item.state === "pushing" ||
          item.state === "opening_pr",
      );
      return activeDelivery ? 3_000 : 15_000;
    },
  });
  const editing = agentMayEditWorkspace({
    threads: threads.data?.items,
    runs: runs.data?.items,
  });
  const working = (threads.data?.items ?? []).some(
    (item) => item.state === "active" && item.turn === "working",
  );
  const prevCapsuleId = useRef(capsuleId);
  const wasEditing = useRef(false);
  const wasWorking = useRef(false);
  useEffect(() => {
    if (prevCapsuleId.current !== capsuleId) {
      prevCapsuleId.current = capsuleId;
      wasEditing.current = editing;
      wasWorking.current = working;
      return;
    }
    if ((wasEditing.current && !editing) || (wasWorking.current && !working)) {
      void queryClient.invalidateQueries({ queryKey: ["delivery-inspection", capsuleId] });
    }
    wasEditing.current = editing;
    wasWorking.current = working;
  }, [editing, working, capsuleId, queryClient]);
  const isCliCapsule = Boolean(capsule.data?.harness);
  const inspection = useQuery({
    ...queries.deliveryInspection(capsuleId),
    enabled:
      capabilities.data?.delivery === true &&
      capabilities.data?.git === true &&
      capsule.data?.state === "Ready",
    staleTime: 30_000,
    // Structured sessions refresh inspection on turn completion or PR open;
    // CLI Capsules have no turn boundary so poll lightly while a session runs.
    refetchInterval: isCliCapsule && editing ? 15_000 : false,
    refetchOnWindowFocus: false,
  });
  // The Threads and Capsule snapshots can arrive in either order. Do not
  // swap a local launch for a Thread skeleton while the Capsule still starts.
  // Existing sessions (including ones with drafts) remain mounted.
  const earlyThread = launch.draw && threads.data?.items.length === 1 && current?.id === requestedSession &&
    current.messageCount === 0 && !current.awaiting && current.turn !== "working";
  const requestedTabs = openSubagentIds(searchParams);
  const subagents = useLinkedSubagents(capsuleId, threads.data?.items, requestedTabs);
  const titleThread =
    threads.data?.items.find((item) => item.id === requestedSession && item.state !== "deleted") ??
    threads.data?.items.find((item) => item.state !== "deleted" && item.state !== "archived");
  const titleBlocks = useQuery({
    ...queries.threadBlocks(titleThread?.id ?? ""),
    enabled: !earlyThread && Boolean(titleThread?.id) && isGeneratedThreadName(capsule.data?.name ?? ""),
  });
  const rename = useMutation({
    mutationFn: (name: string) => {
      const current = capsule.data;
      if (!current) throw new Error("Capsule is not loaded");
      return api.renameCapsule(current.id, name, current.resourceVersion);
    },
    onSuccess: (next) => {
      queryClient.setQueryData(queries.capsule(capsuleId).queryKey, next);
      return Promise.all([
        queryClient.invalidateQueries({ queryKey: ["capsules", next.projectId] }),
        queryClient.invalidateQueries({ queryKey: ["board"] }),
      ]);
    },
  });
  const upgrade = useMutation({
    mutationFn: () => {
      const current = capsule.data;
      if (!current) throw new Error("Capsule is not loaded");
      return api.upgradeCapsule(current.id, current.resourceVersion);
    },
    onSuccess: (next) => {
      queryClient.setQueryData(queries.capsule(capsuleId).queryKey, next);
      return Promise.all([
        queryClient.invalidateQueries({ queryKey: ["capsules", next.projectId] }),
        queryClient.invalidateQueries({ queryKey: ["board"] }),
      ]);
    },
  });
  const openTabsKey = (subagents.pending ? requestedTabs : subagents.tabs.map((link) => link.childThreadId)).join(",");
  const capsulePath = `/ui/capsules/${encodeURIComponent(capsuleId)}`;
  const tabsContext = useMemo<SubagentTabs>(() => {
    const stableTabs = openTabsKey ? openTabsKey.split(",") : [];
    return {
      capsuleId,
      openHref: (child) =>
        `${capsulePath}${capsuleSearch(child, stableTabs.includes(child) ? stableTabs : [...stableTabs, child])}`,
      sessionHref: (id) => `${capsulePath}${capsuleSearch(id, stableTabs)}`,
    };
  }, [capsuleId, capsulePath, openTabsKey]);
  if (capsule.isPending) return <WorkspaceSkeleton label="Loading Capsule…" />;
  if (capsule.isError) return <ErrorState error={capsule.error} />;
  const value = capsule.data;
  const sessions = capsuleSessions(value, runs.data?.items, earlyThread ? [] : sessionThreads);
  // A Capsule is the kind chosen when it was made: a CLI Capsule (it has a
  // launcher harness) runs its terminal, and a Thread Capsule runs one Thread.
  // A CLI Capsule never offers a Thread. A Thread Capsule replaces its session
  // with Start fresh; the empty form shows only when it has no Thread left.
  const cliCapsule = Boolean(value.harness);
  const canCreateThread =
    structured &&
    !cliCapsule &&
    value.state === "Ready" &&
    current === undefined &&
    profiles.data?.items.some((profile) => profile.structured) === true;
  // A link to an earlier Thread opens the current one, with that earlier
  // session unfolded above it.
  const linked = searchParams.get("session") ?? "";
  const earlierLinked =
    current !== undefined &&
    linked !== current.id &&
    threads.data?.items.some((item) => item.id === linked) === true;
  const requested = earlierLinked && current ? current.id : linked;
  // A Thread started from the New Capsule dialog exists only once its
  // Capsule is Ready, so the page can ask for it before it is listed. Wait
  // for it rather than offering a second way to start one.
  const awaitingThread =
    requested !== "" &&
    requested !== NEW_SESSION &&
    requested !== TERMINAL_SESSION &&
    !requestedTabs.includes(requested) &&
    !sessions.some((session) => session.id === requested || session.kind === "thread") &&
    (value.state === "Ready" || isStarting(value));
  // Subagent tabs show a linked subagent's Thread from its own Capsule. Until
  // the lead's links load, a requested tab is neither shown nor dropped.
  const subagentTabs = subagents.tabs;
  const openTabs = subagents.pending ? requestedTabs : subagentTabs.map((link) => link.childThreadId);
  const selectedSubagent = subagentTabs.find((link) => link.childThreadId === requested);
  const awaitingSubagent = !selectedSubagent && subagents.pending && requestedTabs.includes(requested);
  const selected = selectedSubagent
    ? selectedSubagent.childThreadId
    : awaitingSubagent
      ? ""
      : (requested === NEW_SESSION && canCreateThread
          ? NEW_SESSION
          : sessions.find((session) => session.id === requested)?.id) ??
        defaultSession(sessions)?.id ??
        (canCreateThread && !awaitingThread ? NEW_SESSION : "");
  const selectSession = (id: string) =>
    setSearchParams(capsuleSearch(id, openTabs), { replace: true });
  // Closing a tab only hides it here; the subagent keeps running. The lead's
  // session takes over when the closed tab was the one in view.
  const closeSubagent = (link: ThreadLink) => {
    const rest = openTabs.filter((id) => id !== link.childThreadId);
    const lead = sessions.find((session) => session.id === link.parentThreadId)?.id ?? "";
    const next = selected === link.childThreadId ? lead : requested;
    setSearchParams(capsuleSearch(next, rest), { replace: true });
    const focus = (next && next !== link.childThreadId ? next : "") || defaultSession(sessions)?.id;
    if (focus) {
      window.requestAnimationFrame(() => document.getElementById(`session-tab-${focus}`)?.focus());
    }
  };
  const projectName = projects.data?.items.find(
    (project) => project.id === value.projectId,
  )?.name;
  const harness = value.harness || sessions[0]?.harness;
  const launchView = {
    ...launch,
    harness: harness || launch.harness,
    project: projectName,
    branch: inspection.data?.branch,
  };
  const readyGraphic = launch.ready
    ? <CapsuleStartup key={value.id} capsule={value} presentation={launchView} />
    : undefined;
  // Once Ready is acknowledged, a late Thread should not restart a loading
  // animation or bring the graphic back into the empty conversation.
  const pendingLaunch = launch.completed
    ? readyGraphic ?? <p className="chat-empty" role="status">Loading Thread…</p>
    : undefined;
  // Do not displace an existing terminal or Thread during preparation.
  const startupOnly = (!selected || (selected === TERMINAL_SESSION && !runs.data?.items.length))
    && (isStarting(value) || (value.state === "Failed" && !isRuntimeGoneFailure(value)));
  const showStartup = isStarting(value) || (value.state === "Failed" && Boolean(
    value.startup || value.preparation || value.failureCode || isRepositoryAccessFailure(value),
  ));
  // New Capsules follow the daemon's release (ADR 0041); this one keeps its image.
  const packRelease = olderPackRelease(
    value.harness,
    value.imageReference,
    capabilities.data?.harnessImages ?? [],
  );
  const chatSelected =
    (selected !== "" || awaitingSubagent) && selected !== TERMINAL_SESSION && selected !== NEW_SESSION;
  const cliSelected = selected === TERMINAL_SESSION;
  const selectedSession = sessions.find((session) => session.id === selected);
  const attention = headerAttention(value.state, selectedSession, value.desiredState);
  const runtimeExpiry =
    value.state === "Ready" || value.state === "Paused"
      ? formatExpiry(value.expiresAt)
      : undefined;
  const deliveryPullRequest = deliveries.data?.items.find((item) => item.resultPullRequestUrl);
  const remoteCI = value.checks?.remoteCI;
  const pullRequestUrl =
    safeHttpsUrl(deliveryPullRequest?.resultPullRequestUrl) ??
    safeHttpsUrl(remoteCI?.pullRequestUrl);
  const pullRequestNumber =
    deliveryPullRequest?.resultPullRequestNumber ?? pullRequestNumberFromUrl(pullRequestUrl);
  const pullRequestState = remoteCI?.pullState;
  const pullRequestClosed = pullRequestState === "merged" || pullRequestState === "closed";
  const hasOpenPullRequest = Boolean(pullRequestUrl) && !pullRequestClosed;
  const existingBranch =
    deliveryPullRequest?.remoteBranch ??
    (pullRequestUrl ? (inspection.data?.branch ?? "") : "");
  const threadTarget = threads.data?.items.find(
    (item) => item.state !== "deleted" && item.state !== "archived",
  );
  const firstMessage = firstUserText(titleBlocks.data?.items);
  const title = displayThreadTitle(value.name, firstMessage);
  const canDeliver = capabilities.data?.delivery === true && value.state === "Ready";
  const hasChanges = deliveryHasChanges(inspection.data, pullRequestUrl ? "update" : "create");
  const suggestion = {
    title: pullRequestTitleFromMessage(firstMessage, title),
    body: pullRequestBodyFromMessage(firstMessage),
  };
  const startTitleEdit = () => {
    setTitleDraft(title);
    setEditingTitle(true);
  };
  const commitTitle = () => {
    const next = titleDraft.trim();
    setEditingTitle(false);
    if (!next || next === title) return;
    rename.mutate(next);
  };

  return (
    <article className={`capsule-workspace${chatSelected ? " chat-session" : ""}${cliSelected ? " cli-session" : ""}${sessions.length <= 1 ? " solo-session" : ""}`}>
      <header className="capsule-bar">
        <div className="capsule-bar-title">
          {harness && <HarnessMark harness={harness} size="md" />}
          <h1>
            {editingTitle ? (
              <input
                className="capsule-title-input"
                aria-label="Thread title"
                value={titleDraft}
                maxLength={128}
                autoFocus
                onChange={(event) => setTitleDraft(event.target.value)}
                onBlur={() => {
                  if (skipTitleCommit.current) {
                    skipTitleCommit.current = false;
                    return;
                  }
                  commitTitle();
                }}
                onKeyDown={(event) => {
                  if (event.key === "Enter") {
                    event.preventDefault();
                    event.currentTarget.blur();
                  }
                  if (event.key === "Escape") {
                    skipTitleCommit.current = true;
                    setTitleDraft(title);
                    setEditingTitle(false);
                  }
                }}
              />
            ) : (
              <button type="button" className="capsule-title" title={title} onClick={startTitleEdit}>
                {title}
              </button>
            )}
          </h1>
          <StateBadge state={value.state} />
          {runtimeExpiry && (
            <span
              className={`pill expiry-pill expiry-pill-${runtimeExpiry.tone}`}
              title={runtimeExpiry.title}
            >
              {runtimeExpiry.label}
            </span>
          )}
          {value.maintenance === "upgrading" ? (
            <span className="pill pack-release-pill" role="status">
              Upgrading…
            </span>
          ) : (
            packRelease &&
            harness && (
              <>
                <span
                  className="pill pack-release-pill"
                  title={
                    capabilities.data?.upgradeImage
                      ? `New ${harnessName(harness)} Capsules use ${packRelease.current}. This Capsule upgrades automatically when idle, keeping its workspace and session history.`
                      : `New ${harnessName(harness)} Capsules use ${packRelease.current}. This Capsule keeps the image it was created with until you delete it.`
                  }
                >
                  Built on {packRelease.release}
                  <span className="sr-only">
                    ; new {harnessName(harness)} Capsules use {packRelease.current}
                  </span>
                </span>
                {capabilities.data?.upgradeImage &&
                  (value.state === "Ready" || value.state === "Paused") &&
                  !value.maintenance && (
                    <button
                      type="button"
                      className="secondary compact"
                      disabled={upgrade.isPending}
                      onClick={() => upgrade.mutate()}
                    >
                      {upgrade.isPending ? "Upgrading…" : `Upgrade to ${packRelease.current}`}
                    </button>
                  )}
              </>
            )
          )}
          {inspection.data?.branch && (
            <span className="capsule-branch-chip" title={inspection.data.branch}>
              {inspection.data.branch}
            </span>
          )}
          {attention && (
            <span className={`header-status header-status-${attention.tone}`}>
              <ActivityDot group={attention.tone} />
              {attention.label}
            </span>
          )}
          <SetupChangedNote capsuleId={value.id} />
          <PinnedSetupLine
            capsule={value}
            setups={setups.data?.items}
            known={setups.isSuccess}
          />
          {cliSelected && threadTarget && (
            <button
              type="button"
              className="to-thread"
              onClick={() => selectSession(threadTarget.id)}
            >
              <ThreadIcon />
              Thread
            </button>
          )}
          <span className="capsule-bar-meta">
            {[projectName, `updated ${relativeTime(value.updatedAt)}`]
              .filter(Boolean)
              .join(" · ")}
          </span>
        </div>
        <div className="capsule-bar-actions">
          <CapsuleChecks capsule={value} tree={inspection.data?.tree} />
          {pullRequestUrl && (
            <a
              className={`capsule-pr${pullRequestState ? ` capsule-pr-${pullRequestState}` : ""}`}
              href={pullRequestUrl}
              target="_blank"
              rel="noreferrer noopener"
              title={
                pullRequestNumber
                  ? `Pull request #${pullRequestNumber}${pullRequestState ? ` (${pullRequestState})` : ""}`
                  : "Pull request"
              }
            >
              PR #{pullRequestNumber ?? ""}
            </a>
          )}
          {canDeliver && hasChanges && (
            <button
              type="button"
              className="primary-button"
              onClick={() => {
                void queryClient.invalidateQueries({ queryKey: ["delivery-inspection", capsuleId] });
                setPrOpen(true);
              }}
            >
              {hasOpenPullRequest ? "Push update" : "Create PR"}
            </button>
          )}
          <CapsuleMenu
            capsule={value}
            pauseSupported={capabilities.data?.pause === true}
            snapshotSupported={capabilities.data?.snapshot === true}
            capabilitiesKnown={capabilities.isSuccess}
            runs={runs.data?.items}
            threads={threads.data?.items}
            onSetupDetails={() => setSetupOpen(true)}
          />
        </div>
      </header>
      {rename.isError && (
        <p className="error-state" role="alert">{normalizeAPIError(rename.error).message}</p>
      )}
      {upgrade.isError && (
        <p className="error-state" role="alert">
          Upgrade failed: {normalizeAPIError(upgrade.error).message}
        </p>
      )}
      {isRuntimeGoneFailure(value) ? (
        <RuntimeGoneNotice capsule={value} />
      ) : (
        <>
          {!startupOnly && showStartup && (
            <CapsuleStartup capsule={value} />
          )}
          {value.failure && !showStartup && !startupOnly && (
            <p className="error-state" role="alert">{value.failure}</p>
          )}
        </>
      )}
      <CapsuleGitHubAccessNotice capsule={value} />
      {deliveries.data?.items[0]?.state === "proposed" && !value.checks?.proposalWithheld && (
        <section className="workspace-drawer" aria-label="Proposed Delivery">
          <DeliveryDecision capsuleId={value.id} deliveryId={deliveries.data.items[0].id} />
        </section>
      )}
      {setupOpen && createPortal(
        <Dialog
          labelledBy="setup-details-title"
          title="Setup details"
          closeLabel="Close setup details"
          onClose={() => setSetupOpen(false)}
          className="setup-sheet"
        >
          <CapsuleProfilePanel
            capsuleId={value.id}
            heading={false}
            servicesResettable={value.state === "Ready" && value.desiredState === "Ready"}
          />
        </Dialog>,
        document.body,
      )}
      {prOpen && createPortal(
        <Dialog
          labelledBy="create-pr-title"
          title={hasOpenPullRequest ? "Push update" : "Create pull request"}
          closeLabel="Close"
          onClose={() => setPrOpen(false)}
          className="pr-sheet"
        >
          <ShipPanel
            capsule={value}
            mode={hasOpenPullRequest ? "update" : "create"}
            existingBranch={hasOpenPullRequest ? existingBranch : ""}
            suggestion={suggestion}
            onCreated={() => setPrOpen(false)}
          />
        </Dialog>,
        document.body,
      )}
      {(sessions.length > 0 || subagentTabs.length > 0) && (
        <div className="session-tabs" role="tablist" aria-label="Sessions" onKeyDown={moveTab}>
          {sessions.map((session) => (
            <button
              key={session.id}
              type="button"
              role="tab"
              title={`${sessionName(session)} · ${harnessName(session.harness)}`}
              id={`session-tab-${session.id}`}
              aria-selected={selected === session.id}
              tabIndex={selected === session.id ? 0 : -1}
              aria-controls="session-panel"
              className={session.archived ? "archived" : undefined}
              onClick={() => selectSession(session.id)}
            >
              <ActivityDot group={session.group} />
              <HarnessMark harness={session.harness} />
              <span>{sessionName(session)}</span>
              <small>{session.label}</small>
            </button>
          ))}
          {subagentTabs.map((link) => (
            <SubagentTab
              key={link.childThreadId}
              link={link}
              selected={selected === link.childThreadId}
              onSelect={() => selectSession(link.childThreadId)}
              onClose={() => closeSubagent(link)}
            />
          ))}
        </div>
      )}
      <section
        id="session-panel"
        className="session-panel"
        role={selected ? "tabpanel" : undefined}
        aria-labelledby={selected ? `session-tab-${selected}` : undefined}
      >
        {startupOnly ? (
          <CapsuleStartup key={value.id} capsule={value} presentation={launchView} />
        ) : selected === TERMINAL_SESSION ? (
          <TerminalSession capsule={value} runs={runs} capabilities={capabilities} />
        ) : selected === NEW_SESSION ? (
          <div className="session-new">
            <h2>Start a session</h2>
            <p className="muted-copy">
              Send the agent a task. The conversation runs in this Capsule and
              is kept encrypted.
            </p>
            <ThreadCreate
              capsule={value}
              onCreated={async (thread) => {
                await queryClient.invalidateQueries({ queryKey: ["threads", value.id] });
                navigate(sessionPath(value.id, thread.id), { replace: true });
              }}
            />
          </div>
        ) : selected ? (
          <SubagentTabsContext.Provider value={tabsContext}>
            <ThreadDetail
              key={selected}
              threadId={selected}
              initialThread={launch.completed && selected === requestedSession && current?.id === selected &&
                current.capsuleId === value.id ? current : undefined}
              loadingState={selected === current?.id ? pendingLaunch : undefined}
              emptyState={selected === current?.id ? readyGraphic : undefined}
              unfold={earlierLinked ? linked : undefined}
            />
          </SubagentTabsContext.Provider>
        ) : awaitingThread && pendingLaunch && !threads.isError ? (
          pendingLaunch
        ) : awaitingSubagent ? (
          <WorkspaceSkeleton label="Loading subagent…" />
        ) : threads.isPending && structured ? (
          <WorkspaceSkeleton label="Loading sessions…" />
        ) : threads.isError ? (
          <ErrorState error={threads.error} />
        ) : isStarting(value) || awaitingThread ? (
          <WorkspaceSkeleton label="Starting the session" />
        ) : value.state === "Failed" && !cliCapsule ? (
          <p className="tool-empty">The Thread couldn’t start because Capsule preparation failed.</p>
        ) : (
          <p className="tool-empty">
            {value.state === "Ready"
              ? "No sessions in this Capsule."
              : `Sessions can start once the Capsule is Ready. It is ${value.state}.`}
          </p>
        )}
      </section>
    </article>
  );
}

export function DiffReview({ result }: { result: GitResult }) {
  const files = useMemo(() => {
    const entries: Array<{ path: string; status: string; binary: boolean }> = [];
    const sections = result.content.split(/^diff --git /m).slice(1);
    for (const section of sections) {
      const first = section.split("\n", 1)[0] ?? "";
      const match = first.match(/^a\/(.+?) b\/(.+)$/);
      const filePath = match?.[2] ?? first;
      const status = section.includes("\ndeleted file mode")
        ? "deleted"
        : section.includes("\nnew file mode")
          ? "added"
          : "modified";
      entries.push({ path: filePath, status, binary: /Binary files|GIT binary patch/.test(section) });
    }
    return entries;
  }, [result.content]);
  const binaryOnly = files.length > 0 && files.every((file) => file.binary);
  return (
    <section>
      {result.truncated && (
        <p className="warning" role="alert">
          Diff was truncated at the server response limit. Review with the CLI for
          complete content.
        </p>
      )}
      {files.length === 0 && !result.content ? (
        <p className="empty-state">No working-tree diff.</p>
      ) : (
        <div className="diff-layout">
          <nav className="file-tree" aria-label="Changed files">
            <h2>Files</h2>
            <ul>
              {files.map((file) => (
                <li key={file.path}>
                  <span className={`file-status ${file.status}`}>{file.status}</span>
                  <span>{file.path}</span>
                  {file.binary && <span>binary</span>}
                </li>
              ))}
            </ul>
          </nav>
          <div className="diff-content">
            {binaryOnly ? (
              <p className="notice">Binary changes cannot be displayed as text.</p>
            ) : (
              <pre aria-label="Unified diff">{result.content}</pre>
            )}
          </div>
        </div>
      )}
    </section>
  );
}

function DiffPage() {
  const { capsuleId = "" } = useParams();
  const capabilities = useQuery(queries.capabilities());
  const capsule = useQuery(queries.capsule(capsuleId));
  if (capabilities.isPending || capsule.isPending) {
    return <p className="loading" role="status">Checking review capability…</p>;
  }
  if (capabilities.isError) return <ErrorState error={capabilities.error} />;
  if (capsule.isError) return <ErrorState error={capsule.error} />;
  if (!capabilities.data.git) {
    return <p className="notice">Git review is unsupported by this provider.</p>;
  }
  return (
    <article className="inspector-page diff-page">
      <header className="workspace-view-header">
        <div><p className="eyebrow">Capsule review</p><h1>Working-tree diff</h1></div>
        <Link to={`/ui/capsules/${capsuleId}`}>Back to Capsule</Link>
      </header>
      <p className="notice">
        Changes are open in the Capsule tools pane. Comment on lines there and
        send the review to the agent, or inspect the exact Git state here before
        opening a pull request.
      </p>
      <PendingReviewNotice capsuleId={capsuleId} />
      {capabilities.data.delivery ? (
        <section className="panel">
          <h2>Create pull request</h2>
          <ShipPanel capsule={capsule.data} />
        </section>
      ) : (
        <p className="tool-empty">Delivery is unsupported by this provider.</p>
      )}
    </article>
  );
}

export function RunDetail() {
  const { runId = "" } = useParams();
  const run = useQuery(queries.run(runId));
  const capabilities = useQuery(queries.capabilities());
  const queryClient = useQueryClient();
  const cancellation = useMutation({
    mutationFn: (value: Run) => api.cancelRun(value.id, value.resourceVersion),
    onSuccess: async () => queryClient.invalidateQueries({ queryKey: ["run", runId] }),
  });
  if (run.isPending) return <p className="loading" role="status">Loading Run…</p>;
  if (run.isError) return <ErrorState error={run.error} />;
  const value = run.data;
  const active = ["Queued", "Starting", "Running"].includes(value.state);
  return (
    <article className="inspector-page run-page">
      <header className="workspace-view-header">
        <div><p className="eyebrow">Run</p><h1>{value.harness}</h1><p className="mono">{value.id}</p></div>
        <div className="workspace-header-meta">
          <Link
            className="button-link secondary"
            to={`/ui/capsules/${encodeURIComponent(value.capsuleId)}`}
          >
            Back to workspace
          </Link>
          <StateBadge state={value.state} />
        </div>
      </header>
      <dl className="facts panel">
        <div><dt>Created</dt><dd>{new Date(value.createdAt).toLocaleString()}</dd></div>
        <div><dt>Started</dt><dd>{value.startedAt ? new Date(value.startedAt).toLocaleString() : "Pending"}</dd></div>
        <div><dt>Finished</dt><dd>{value.finishedAt ? new Date(value.finishedAt).toLocaleString() : "Not finished"}</dd></div>
        <div><dt>Exit status</dt><dd>{value.exitStatus ?? "Unavailable"}</dd></div>
        <div><dt>Resource version</dt><dd>{value.resourceVersion}</dd></div>
      </dl>
      <div className="actions">
        {active && <button type="button" disabled={cancellation.isPending} onClick={() => cancellation.mutate(value)}>Cancel Run</button>}
        {capabilities.data?.attach && (
          <Link className="button-link" to={`/ui/runs/${value.id}/terminal`}>Open terminal</Link>
        )}
      </div>
      {value.failure && <p className="error-state" role="alert">{value.failure}</p>}
      {cancellation.isError && <ErrorState error={cancellation.error} />}
      <EventActivity
        runId={value.id}
        terminal={value.state === "Succeeded" || value.state === "Failed" || value.state === "Cancelled"}
      />
    </article>
  );
}

function MomentDetail() {
  const { momentId = "" } = useParams();
  const moment = useQuery(queries.moment(momentId));
  if (moment.isPending) return <p className="loading" role="status">Loading Moment…</p>;
  if (moment.isError) return <ErrorState error={moment.error} />;
  const value = moment.data;
  return (
    <article className="inspector-page">
      <header className="workspace-view-header">
        <div><p className="eyebrow">Immutable filesystem Moment</p><h1>{value.name}</h1></div>
        <span>{value.final ? "Final" : "Checkpoint"}</span>
      </header>
      <p className="notice">A Moment captures filesystem state only. It does not capture RAM, processes, sockets, or live terminal state.</p>
      <dl className="facts panel">
        <div><dt>Created</dt><dd>{new Date(value.createdAt).toLocaleString()}</dd></div>
        <div><dt>Archive size</dt><dd>{value.archiveSize.toLocaleString()} bytes</dd></div>
        <div><dt>Git branch</dt><dd>{value.gitBranch || "Unavailable"}</dd></div>
        <div><dt>Git HEAD</dt><dd className="mono">{value.gitHead || "Unavailable"}</dd></div>
        <div><dt>Dirty summary</dt><dd>{value.gitDirtySummary || "Clean or unavailable"}</dd></div>
        <div><dt>Image identity</dt><dd className="mono">{value.imageDigest}</dd></div>
        <div><dt>Parent Moment</dt><dd>{value.parentMomentId ? <Link to={`/ui/moments/${value.parentMomentId}`}>{value.parentMomentId}</Link> : "Root"}</dd></div>
        <div><dt>Timeline</dt><dd><Link to={`/ui/timelines/${value.timelineId}`}>{value.timelineId}</Link></dd></div>
      </dl>
    </article>
  );
}

export function Lineage({ view }: { view: TimelineView }) {
  const nodes = [...view.ancestry].reverse();
  if (!nodes.some((node) => node.id === view.timeline.id)) nodes.push(view.timeline);
  return (
    <div className="lineage">
      <svg
        viewBox={`0 0 640 ${Math.max(100, nodes.length * 82)}`}
        role="img"
        aria-labelledby="lineage-title lineage-description"
      >
        <title id="lineage-title">Timeline lineage</title>
        <desc id="lineage-description">Parent-to-child Timeline ancestry. A text alternative follows.</desc>
        {nodes.map((node, index) => {
          const y = 45 + index * 82;
          return (
            <g key={node.id}>
              {index > 0 && <line x1="32" y1={y - 58} x2="32" y2={y - 12} />}
              <circle cx="32" cy={y} r="11" />
              <text x="58" y={y - 5}>{node.reason}</text>
              <text x="58" y={y + 17}>{node.id}</text>
            </g>
          );
        })}
      </svg>
      <ol className="lineage-alternative" aria-label="Timeline ancestry text alternative">
        {nodes.map((node) => (
          <li key={node.id}>
            <strong>{node.reason}</strong> Timeline {node.id}
            {node.forkedFromMomentId && <> from Moment <Link to={`/ui/moments/${node.forkedFromMomentId}`}>{node.forkedFromMomentId}</Link></>}
          </li>
        ))}
      </ol>
    </div>
  );
}

function TimelinePage() {
  const { timelineId = "" } = useParams();
  const timeline = useQuery(queries.timeline(timelineId));
  if (timeline.isPending) return <p className="loading" role="status">Loading lineage…</p>;
  if (timeline.isError) return <ErrorState error={timeline.error} />;
  return (
    <article className="inspector-page">
      <header className="workspace-view-header">
        <div><p className="eyebrow">Timeline</p><h1>Lineage</h1><p className="mono">{timeline.data.timeline.id}</p></div>
      </header>
      <p className="notice">Fork and rewind create descendants; they never overwrite earlier filesystem history or imply process continuity.</p>
      <Lineage view={timeline.data} />
    </article>
  );
}

function TerminalPage() {
  const { runId = "" } = useParams();
  const run = useQuery(queries.run(runId));
  const capabilities = useQuery(queries.capabilities());
  if (run.isPending || capabilities.isPending) return <p className="loading" role="status">Preparing terminal…</p>;
  if (run.isError) return <ErrorState error={run.error} />;
  if (capabilities.isError) return <ErrorState error={capabilities.error} />;
  const reconnect = ["Queued", "Starting", "Running", "Cancelling"].includes(run.data.state);
  return (
    <article className="terminal-page">
      <header className="workspace-view-header">
        <div><p className="eyebrow">Run terminal</p><h1>{run.data.harness}</h1></div>
        <div className="workspace-header-meta">
          <Link to={`/ui/runs/${runId}`}>Run details</Link>
          <Link
            className="button-link secondary"
            to={`/ui/capsules/${encodeURIComponent(run.data.capsuleId)}`}
          >
            Back to workspace
          </Link>
        </div>
      </header>
      <ErrorBoundary compact resetKey={runId}>
        <Suspense fallback={<p role="status">Loading terminal renderer…</p>}>
          <TerminalView
            runId={runId}
            reconnect={reconnect}
            supported={capabilities.data.attach}
          />
        </Suspense>
      </ErrorBoundary>
    </article>
  );
}

function NotFound() {
  return <section className="empty-state"><h1>Page not found</h1><Link to="/ui/">Return to Capsules</Link></section>;
}

export function App() {
  const location = useLocation();
  return (
    <ErrorBoundary resetKey={`${location.pathname}${location.search}`}>
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<Home />} />
          <Route path="settings/harnesses" element={<SettingsRedirect section="models" />} />
          <Route path="settings/account" element={<SettingsRedirect section="account" />} />
          <Route path="routines" element={<SettingsRedirect section="routines" />} />
          <Route path="capsules/:capsuleId" element={<CapsuleDetail />} />
          <Route path="capsules/:capsuleId/diff" element={<DiffPage />} />
          <Route
            path="projects/:projectId"
            element={
              <Suspense fallback={<WorkspaceSkeleton label="Loading project…" />}>
                <ProjectSettings />
              </Suspense>
            }
          />
          <Route
            path="note-proposals/:proposalId"
            element={
              <Suspense fallback={<WorkspaceSkeleton label="Loading proposal…" />}>
                <NoteProposalReview />
              </Suspense>
            }
          />
          <Route path="board" element={<Navigate to="/ui/" replace />} />
          <Route path="threads" element={<ThreadFleet />} />
          <Route path="threads/:threadId" element={<ThreadDetail />} />
          <Route path="runs/:runId" element={<RunDetail />} />
          <Route path="runs/:runId/terminal" element={<TerminalPage />} />
          <Route path="moments/:momentId" element={<MomentDetail />} />
          <Route path="timelines/:timelineId" element={<TimelinePage />} />
          <Route path="*" element={<NotFound />} />
        </Route>
        <Route path="*" element={<Navigate to="/ui/" replace />} />
      </Routes>
    </ErrorBoundary>
  );
}
