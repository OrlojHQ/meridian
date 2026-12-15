import { useMutation, useQuery } from "@tanstack/react-query";
import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link } from "react-router-dom";

import { api, normalizeAPIError } from "../api/client";
import type {
  Capabilities,
  Capsule,
  PreviewTicket,
  Run,
} from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { isStarting } from "../components/startup";
import { ErrorBoundary } from "../components/ui/ErrorBoundary";
import { WorkspaceSkeleton } from "../components/ui/loading";
import { moveTab } from "../components/ui/focus";
import { useSlidingIndicator } from "../components/ui/motion";
import {
  type DiffStats,
  diffStats,
  parseUnifiedDiff,
} from "../components/diffParser";
import { ReviewBatch } from "../components/ReviewComments";
import { useReviewComments } from "../components/reviewBatch";
import {
  ActivityIcon,
  ChangesIcon,
  FilesIcon,
  MoreIcon,
  PreviewIcon,
  PullRequestIcon,
  QueueIcon,
  ScreenIcon,
  TerminalIcon,
} from "../components/ui/Icons";
import { countOpenPullRequests, PullRequestsPane } from "../components/PullRequestsPane";
import { CapsuleServicesList } from "../components/ProjectServices";
import { ProofOfWorkGallery } from "../components/ProofOfWorkGallery";
import { WorkQueuePane } from "../components/WorkQueuePane";
import type { RequestedWorkspaceFile } from "./capsuleToolsContext";

const DiffViewer = lazy(() =>
  import("../components/DiffViewer").then((module) => ({
    default: module.DiffViewer,
  })),
);

const WorkspaceFiles = lazy(() =>
  import("../components/WorkspaceFiles").then((module) => ({
    default: module.WorkspaceFiles,
  })),
);

const TerminalView = lazy(() =>
  import("../components/Terminal").then((module) => ({
    default: module.TerminalView,
  })),
);

const ScreenView = lazy(() =>
  import("../components/ScreenView").then((module) => ({
    default: module.ScreenView,
  })),
);

export type ContextTab = "queue" | "prs" | "changes" | "preview" | "screen" | "files" | "terminal" | "activity";

// A location that asks for a Capsule tool. Opening a Thread or a Capsule
// does not: tools stay closed until the operator opens them, or follows
// one of these.
export function requestedTool(pathname: string, hash: string): ContextTab | undefined {
  if (hash === "#queue") return "queue";
  if (hash === "#prs") return "prs";
  if (hash === "#screen") return "screen";
  if (hash === "#terminal") return "terminal";
  if (pathname.endsWith("/diff")) return "changes";
  return undefined;
}

const tabFromPath = (pathname: string): ContextTab => {
  if (pathname.endsWith("/diff")) return "changes";
  if (pathname.endsWith("#terminal")) return "terminal";
  if (
    pathname.endsWith("/terminal") ||
    pathname.includes("/runs/") ||
    pathname.includes("/moments/") ||
    pathname.includes("/timelines/")
  ) {
    return "activity";
  }
  return "changes";
};

function InlineError({ error }: { error: unknown }) {
  return (
    <p className="inline-error" role="alert">
      {normalizeAPIError(error).message}
    </p>
  );
}

// Parses the Capsule's diff query. The tab label passes `fetch: false` so it
// only reads a diff the Changes tool already loaded: Git access counts as
// Capsule activity and must never happen in the background.
function useLoadedDiff(capsuleId: string, fetch: boolean) {
  const diff = useQuery({ ...queries.gitDiff(capsuleId), enabled: fetch });
  const content = diff.data?.content;
  const files = useMemo(
    () => (content === undefined ? undefined : parseUnifiedDiff(content)),
    [content],
  );
  return { diff, files, stats: files ? diffStats(files) : undefined };
}

const compactCount = (value: number) =>
  value < 1_000
    ? String(value)
    : `${(value / 1_000).toFixed(value < 10_000 ? 1 : 0)}k`;

const plural = (count: number, noun: string) =>
  `${count} ${noun}${count === 1 ? "" : "s"}`;

function describeStats(stats: DiffStats, truncated: boolean) {
  return `${plural(stats.files, "file")} changed, ${plural(
    stats.additions,
    "addition",
  )}, ${plural(stats.deletions, "deletion")}${truncated ? " (diff truncated)" : ""}`;
}

function LineCounts({ stats }: { stats: DiffStats }) {
  return (
    <span className="diff-file-stats" aria-hidden="true">
      <i className="additions">+{compactCount(stats.additions)}</i>
      <i className="deletions">−{compactCount(stats.deletions)}</i>
    </span>
  );
}

function ChangesPane({
  capsule,
  supported,
  structured,
}: {
  capsule: Capsule;
  supported: boolean;
  structured: boolean;
}) {
  const { diff, files = [], stats } = useLoadedDiff(
    capsule.id,
    supported && capsule.state === "Ready",
  );
  const review = useReviewComments(capsule.id);
  if (!supported) {
    return <p className="tool-empty">Git review is unsupported by this provider.</p>;
  }
  if (capsule.state !== "Ready") {
    return <p className="tool-empty">Changes are available while the Capsule is Ready.</p>;
  }
  if (diff.isPending) return <p className="tool-loading" role="status">Loading changes…</p>;
  if (diff.isError && normalizeAPIError(diff.error).code === "no_repository") {
    return (
      <p className="tool-empty">
        This workspace has no Git repository, so there are no changes to
        review. Run <code>git init</code> in the terminal to start tracking
        changes.
      </p>
    );
  }
  if (diff.isError) return <InlineError error={diff.error} />;
  return (
    <div className="tool-pane-content">
      <div className="tool-pane-actions">
        {diff.data.content && stats ? (
          <span className="diff-summary">
            <strong>
              {plural(stats.files, "file")}
              {diff.data.truncated ? "+" : ""} changed
            </strong>
            <LineCounts stats={stats} />
            <span className="sr-only">
              {describeStats(stats, diff.data.truncated)}
            </span>
          </span>
        ) : (
          <span>Working tree clean</span>
        )}
        <Link to={`/ui/capsules/${encodeURIComponent(capsule.id)}/diff`}>
          Full review
        </Link>
      </div>
      <ProofOfWorkGallery capsuleId={capsule.id} compact collapsible />
      <ReviewBatch capsule={capsule} files={files} structured={structured} />
      <Suspense fallback={<p className="tool-loading" role="status">Loading diff…</p>}>
        <DiffViewer
          content={diff.data.content}
          truncated={diff.data.truncated}
          review={review}
        />
      </Suspense>
    </div>
  );
}

function FilesPane({
  capsule,
  supported,
  requestedFile,
}: {
  capsule: Capsule;
  supported: boolean;
  requestedFile?: RequestedWorkspaceFile;
}) {
  if (!supported) {
    return <p className="tool-empty">Workspace browsing is unsupported.</p>;
  }
  if (capsule.state !== "Ready") {
    return <p className="tool-empty">Files are available while the Capsule is Ready.</p>;
  }
  return (
    <Suspense fallback={<p className="tool-loading" role="status">Loading files…</p>}>
      <WorkspaceFiles capsuleId={capsule.id} requestedFile={requestedFile} />
    </Suspense>
  );
}

function PreviewPane({
  capsule,
  supported,
}: {
  capsule: Capsule;
  supported: boolean;
}) {
  const ports = useQuery({
    ...queries.previewPorts(capsule.id),
    enabled: supported && capsule.state === "Ready",
  });
  const [ticket, setTicket] = useState<PreviewTicket & { port: number }>();
  const issue = useMutation({
    mutationFn: (port: number) => api.previewTicket(capsule.id, port),
    onSuccess: (value, port) => setTicket({ port, ...value }),
  });
  if (!supported) {
    return <p className="tool-empty">Previews are unsupported by this provider.</p>;
  }
  if (capsule.state !== "Ready") {
    return <p className="tool-empty">Preview links are revoked while this Capsule is not Ready.</p>;
  }
  if (ports.isPending) return <p className="tool-loading" role="status">Discovering ports…</p>;
  if (ports.isError) return <InlineError error={ports.error} />;
  return (
    <div className="tool-pane-content">
      <p className="tool-description">
        Preview applications open through short-lived Capsule-scoped links.
      </p>
      {ports.data.items.length === 0 ? (
        <p className="tool-empty">No reachable HTTP ports.</p>
      ) : (
        <ul className="context-resource-list" aria-label="Discovered preview ports">
          {ports.data.items.map(({ port }) => (
            <li key={port}>
              <span>
                <strong>Port {port}</strong>
                <small>HTTP preview</small>
              </span>
              <button
                type="button"
                className="text-button"
                disabled={issue.isPending}
                onClick={() => issue.mutate(port)}
              >
                Open
              </button>
            </li>
          ))}
        </ul>
      )}
      {issue.isError && <InlineError error={issue.error} />}
      {ticket && Date.parse(ticket.expiresAt) > Date.now() && (
        <a
          className="preview-launch"
          href={ticket.url}
          target="_blank"
          rel="noreferrer"
        >
          Open port {ticket.port} in a new tab
        </a>
      )}
    </div>
  );
}

function TerminalPane({
  capsule,
  runs,
  supported,
  focused,
}: {
  capsule: Capsule;
  runs: Run[];
  supported: boolean;
  focused: boolean;
}) {
  const profiles = useQuery({
    ...queries.harnessProfiles(capsule.id),
    enabled: capsule.state === "Ready",
  });
  const ptyNames = new Set(
    (profiles.data?.items ?? []).filter((item) => item.pty).map((item) => item.name),
  );
  const harnessRun = runs.find(
    (item) =>
      ptyNames.has(item.harness) &&
      ["Queued", "Starting", "Running", "Cancelling"].includes(item.state),
  );
  const [view, setView] = useState<"shell" | "harness">("shell");
  const requestTicket = useCallback(
    (signal: AbortSignal) => api.shellTicket(capsule.id, signal),
    [capsule.id],
  );
  if (!supported) {
    return <p className="tool-empty">Terminal attachment is unsupported.</p>;
  }
  if (capsule.state !== "Ready" && !harnessRun) {
    return <p className="tool-empty">The shell starts when the Capsule is ready.</p>;
  }
  if (focused && harnessRun && view === "harness") {
    return (
      <div className="tool-empty">
        Terminal is focused in the main workspace.
        <Link to={`/ui/runs/${encodeURIComponent(harnessRun.id)}`}>Inspect Run</Link>
      </div>
    );
  }
  const showHarness = view === "harness" && harnessRun;
  return (
    <div className="context-terminal">
      <div className="tool-pane-actions">
        <span>{showHarness ? `${harnessRun.harness} output` : "Shell"}</span>
        {harnessRun && (
          <button type="button" onClick={() => setView((current) => (current === "shell" ? "harness" : "shell"))}>
            {showHarness ? "Shell" : "Harness output"}
          </button>
        )}
      </div>
      <ErrorBoundary compact resetKey={`${capsule.id}:${showHarness ? harnessRun.id : "shell"}`}>
        <Suspense fallback={<p className="tool-loading">Loading terminal…</p>}>
          {showHarness ? (
            <TerminalView
              key={harnessRun.id}
              runId={harnessRun.id}
              reconnect={["Queued", "Starting", "Running", "Cancelling"].includes(harnessRun.state)}
              supported={supported}
              label="Harness output"
            />
          ) : (
            <TerminalView
              key="shell"
              reconnect={false}
              restartable
              supported={supported && capsule.state === "Ready"}
              requestTicket={requestTicket}
              label="Capsule shell"
            />
          )}
        </Suspense>
      </ErrorBoundary>
    </div>
  );
}

function ActivityPane({
  capsule,
  runs,
  snapshotSupported,
}: {
  capsule: Capsule;
  runs: Run[];
  snapshotSupported: boolean;
}) {
  const moments = useQuery({
    ...queries.moments(capsule.id),
    enabled: snapshotSupported,
  });
  return (
    <div className="tool-pane-content">
      <dl className="context-facts">
        <div><dt>State</dt><dd>{capsule.state}</dd></div>
        <div><dt>Harness</dt><dd>{capsule.harness || "Structured"}</dd></div>
        <div><dt>Timeline</dt><dd><Link to={`/ui/timelines/${capsule.timelineId}`}>View</Link></dd></div>
        <div><dt>Updated</dt><dd>{new Date(capsule.updatedAt).toLocaleString()}</dd></div>
      </dl>
      <h3>Runs</h3>
      {runs.length === 0 ? (
        <p className="tool-empty">No Runs yet.</p>
      ) : (
        <ul className="context-resource-list">
          {runs.map((run) => (
            <li key={run.id}>
              <Link to={`/ui/runs/${encodeURIComponent(run.id)}`}>
                <strong>{run.harness}</strong>
                <small>{run.state}</small>
              </Link>
              <time dateTime={run.createdAt}>
                {new Date(run.createdAt).toLocaleTimeString()}
              </time>
            </li>
          ))}
        </ul>
      )}
      <CapsuleServicesList capsuleId={capsule.id} ready={capsule.state === "Ready"} />
      <h3>Moments</h3>
      {!snapshotSupported ? (
        <p className="tool-empty">Filesystem Moments are unsupported by this provider.</p>
      ) : moments.isPending ? (
        <p className="tool-loading" role="status">Loading Moments…</p>
      ) : moments.isError ? (
        <InlineError error={moments.error} />
      ) : moments.data.items.length === 0 ? (
        <p className="tool-empty">No Moments captured yet.</p>
      ) : (
        <ul className="context-resource-list">
          {moments.data.items.map((moment) => (
            <li key={moment.id}>
              <Link to={`/ui/moments/${encodeURIComponent(moment.id)}`}>
                <strong>{moment.name}</strong>
                <small>{moment.final ? "Final" : "Checkpoint"}</small>
              </Link>
              <time dateTime={moment.createdAt}>
                {new Date(moment.createdAt).toLocaleTimeString()}
              </time>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

export function WorkspaceContext({
  capsuleId,
  pathname,
  session = "",
  capabilities,
  initialTab,
  requestedTab,
  requestedFile,
  scope,
  leadThreadId,
  onTabChange,
  panelClassName,
  onPanelTransitionEnd,
}: {
  capsuleId: string;
  pathname: string;
  session?: string;
  capabilities?: Capabilities;
  /** Tab to open on mount, such as the one chosen from the collapsed rail. */
  initialTab?: ContextTab;
  /** Explicit tab switch requested while the panel may already be open. */
  requestedTab?: { tab: ContextTab; nonce: number };
  /** Specific workspace file requested from a transcript link. */
  requestedFile?: RequestedWorkspaceFile;
  /** Names whose Capsule the tools show when it is not the page's own. */
  scope?: string;
  panelClassName?: string;
  onPanelTransitionEnd?: (event: { target: EventTarget | null; currentTarget: EventTarget | null; propertyName: string }) => void;
  /** Present only when viewing a standing lead Thread; enables the Queue tab. */
  leadThreadId?: string;
  onTabChange?: (tab: ContextTab) => void;
}) {
  // A route change picks the tab for that route. Adjusting state during
  // render, rather than in an effect, keeps initialTab on the first render.
  const [selection, setSelection] = useState(() => ({
    pathname,
    tab: requestedTab?.tab ?? initialTab ?? tabFromPath(pathname),
    nonce: requestedTab?.nonce ?? 0,
  }));
  if (requestedTab && requestedTab.nonce !== selection.nonce) {
    setSelection({ pathname, tab: requestedTab.tab, nonce: requestedTab.nonce });
  } else if (selection.pathname !== pathname) {
    setSelection({ pathname, tab: tabFromPath(pathname), nonce: selection.nonce });
  }
  const rawTab =
    requestedTab && requestedTab.nonce !== selection.nonce
      ? requestedTab.tab
      : selection.pathname === pathname
        ? selection.tab
        : tabFromPath(pathname);
  const setTab = (next: ContextTab) =>
    setSelection((current) => ({ pathname, tab: next, nonce: current.nonce }));
  const capsule = useQuery(queries.capsule(capsuleId));
  const runs = useQuery(queries.runs(capsuleId));
  const leadLinks = useQuery({
    ...queries.threadLinks(leadThreadId ?? ""),
    enabled: Boolean(leadThreadId),
  });
  const loadedDiff = useLoadedDiff(capsuleId, false);
  const screenStatus = useQuery({
    ...queries.capsuleScreen(capsuleId),
    enabled: capabilities?.screen === true && capsule.data?.state === "Ready",
  });

  const allTabs: Array<{
    id: ContextTab;
    label: string;
    icon: typeof MoreIcon;
  }> = [
    ...(leadThreadId
      ? [
          { id: "queue" as const, label: "Queue", icon: QueueIcon },
          { id: "prs" as const, label: "PRs", icon: PullRequestIcon },
        ]
      : []),
    { id: "changes", label: "Changes", icon: ChangesIcon },
    { id: "preview", label: "Preview", icon: PreviewIcon },
    ...(capabilities?.screen === true
      ? [{ id: "screen" as const, label: "Screen", icon: ScreenIcon }]
      : []),
    { id: "files", label: "Files", icon: FilesIcon },
    { id: "terminal", label: "Terminal", icon: TerminalIcon },
    { id: "activity", label: "Activity", icon: ActivityIcon },
  ];
  const [page] = pathname.split("#");
  const terminalOnPage = page.endsWith("/terminal") ||
    (Boolean(capsule.data?.harness) && /^\/ui\/capsules\/[^/]+\/?$/.test(page) &&
      (session === "" || session === "terminal"));
  const tabs = allTabs.filter(({ id }) => id !== "terminal" || !terminalOnPage);
  // A deep link, session change or capability refresh can remove a tool.
  // Resolve selection, panel and title from the same visible set.
  const tab = tabs.some(({ id }) => id === rawTab) ? rawTab : "changes";
  useEffect(() => onTabChange?.(tab), [tab, onTabChange]);
  const tabsRef = useRef<HTMLDivElement>(null);
  const tabIndicator = useSlidingIndicator(
    tabsRef,
    '[aria-selected="true"]',
    [tab, tabs.map((item) => item.id).join(",")],
    "x",
  );
  const panelClass = ["context-panel", panelClassName].filter(Boolean).join(" ");

  if (capsule.isPending || runs.isPending) {
    return (
      <aside className={panelClass} onTransitionEnd={onPanelTransitionEnd}>
        <WorkspaceSkeleton label="Loading workspace…" />
      </aside>
    );
  }
  if (capsule.isError) {
    return <aside className={panelClass} onTransitionEnd={onPanelTransitionEnd}><InlineError error={capsule.error} /></aside>;
  }
  if (runs.isError) {
    return <aside className={panelClass} onTransitionEnd={onPanelTransitionEnd}><InlineError error={runs.error} /></aside>;
  }

  const prCounts = countOpenPullRequests(leadLinks.data?.items, capsule.data);

  const changes =
    capabilities?.git === true &&
    capsule.data.state === "Ready" &&
    loadedDiff.diff.data?.content &&
    loadedDiff.stats?.files
      ? {
          stats: loadedDiff.stats,
          truncated: loadedDiff.diff.data.truncated,
        }
      : undefined;

  return (
    <aside className={`${panelClass}${scope ? " has-scope" : ""}`} aria-label="Capsule tools" onTransitionEnd={onPanelTransitionEnd}>
      {scope && <p className="context-scope">{scope}</p>}
      <div
        className={`context-tabs${tabIndicator.ready ? " has-indicator" : ""}`}
        role="tablist"
        aria-label="Capsule tools"
        ref={tabsRef}
        onKeyDown={moveTab}
      >
        <span className="ui-sliding-indicator" style={tabIndicator.style} aria-hidden="true" />
        {tabs.map(({ id, label, icon: TabIcon }) => {
          const counts = id === "changes" ? changes : undefined;
          const prOpenCount = id === "prs" && prCounts.open > 0 ? prCounts.open : undefined;
          const name = counts
            ? `${label}, ${describeStats(counts.stats, counts.truncated)}`
            : prOpenCount
              ? `${label}, ${prOpenCount} open`
              : label;
          return (
            <button
              key={id}
              type="button"
              role="tab"
              tabIndex={tab === id ? 0 : -1}
              aria-selected={tab === id}
              aria-controls="context-panel"
              aria-label={name}
              title={name}
              onClick={() => setTab(id)}
            >
              <TabIcon />
              <span>{label}</span>
              {id === "screen" &&
                (screenStatus.data?.state === "active" || screenStatus.data?.state === "starting") && (
                  <small
                    className={`screen-live-dot${screenStatus.data.agentDriving ? " is-driving" : ""}`}
                    aria-hidden="true"
                  />
                )}
              {prOpenCount !== undefined && (
                <small
                  className={`tab-count${prCounts.failing > 0 ? " is-failing" : ""}`}
                  aria-hidden="true"
                >
                  {prOpenCount}
                </small>
              )}
              {counts && (
                <small className="tab-stats" aria-hidden="true">
                  <b>
                    {compactCount(counts.stats.files)}
                    {counts.truncated ? "+" : ""}
                  </b>
                  <LineCounts stats={counts.stats} />
                </small>
              )}
            </button>
          );
        })}
      </div>
      <section
        id="context-panel"
        className="context-tool"
        role="tabpanel"
        aria-label={tabs.find((item) => item.id === tab)?.label}
      >
        {tab === "queue" && leadThreadId ? (
          <WorkQueuePane threadId={leadThreadId} />
        ) : null}
        {tab === "prs" && leadThreadId ? (
          <PullRequestsPane leadThreadId={leadThreadId} leadCapsule={capsule.data} />
        ) : null}
        {tab !== "queue" && tab !== "prs" && isStarting(capsule.data) ? (
          <WorkspaceSkeleton label="Starting the workspace" />
        ) : null}
        {!isStarting(capsule.data) && tab === "changes" && (
          <ChangesPane
            capsule={capsule.data}
            supported={capabilities?.git === true}
            structured={capabilities?.structured === true || !capsule.data.harness}
          />
        )}
        {!isStarting(capsule.data) && tab === "preview" && (
          <PreviewPane capsule={capsule.data} supported={capabilities?.preview === true} />
        )}
        {!isStarting(capsule.data) && tab === "screen" && (
          <Suspense fallback={<p className="tool-loading" role="status">Loading screen…</p>}>
            <ScreenView
              key={capsule.data.id}
              capsule={capsule.data}
              supported={capabilities?.screen === true}
            />
          </Suspense>
        )}
        {!isStarting(capsule.data) && tab === "files" && (
          <FilesPane
            key={capsule.data.id}
            capsule={capsule.data}
            supported={capabilities?.browse === true}
            requestedFile={requestedFile}
          />
        )}
        {!isStarting(capsule.data) && tab === "terminal" && (
          <TerminalPane
            capsule={capsule.data}
            runs={runs.data.items}
            supported={capabilities?.attach === true}
            focused={pathname.endsWith("/terminal")}
          />
        )}
        {!isStarting(capsule.data) && tab === "activity" && (
          <ActivityPane
            capsule={capsule.data}
            runs={runs.data.items}
            snapshotSupported={capabilities?.snapshot === true}
          />
        )}
      </section>
    </aside>
  );
}
