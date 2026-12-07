import { useQuery } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";

import { api, normalizeAPIError } from "../api/client";
import type {
  Capsule,
  RemoteCiCheck,
  ThreadLink,
  ThreadLinkPullRequest,
} from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { relativeTime } from "../shell/capsuleActivity";
import { pullRequestNumberFromUrl, safeHttpsUrl } from "../shell/checks";
import { capsuleSearch, openSubagentIds } from "./subagentTabs";
import { safeInline } from "./threadChat";
import { PullRequestIcon } from "./ui/Icons";

type PullRequestEntry = {
  key: string;
  number: number;
  url: string;
  state: ThreadLinkPullRequest["state"];
  ciState?: ThreadLinkPullRequest["ciState"];
  ciLabel?: string;
  sourceName: string;
  sourceKind: "lead" | "subagent";
  capsuleId?: string;
  childThreadId?: string;
  updatedAt?: string;
};

type CheckState = "failed" | "pending" | "passed" | "neutral";

function remoteCheckState(conclusion: string): CheckState {
  if (conclusion === "pending") return "pending";
  if (conclusion === "success") return "passed";
  if (conclusion === "skipped" || conclusion === "neutral") return "neutral";
  return "failed";
}

function checkOrder(state: CheckState): number {
  switch (state) {
    case "failed":
      return 0;
    case "pending":
      return 1;
    case "passed":
      return 2;
    case "neutral":
      return 3;
  }
}

function ciPriority(ciState?: ThreadLinkPullRequest["ciState"]): number {
  switch (ciState) {
    case "failing":
      return 0;
    case "reconnect":
    case "connect":
    case "unreadable":
      return 1;
    case "waiting":
      return 2;
    case "passed":
      return 3;
    default:
      return 4;
  }
}

function ciTone(ciState?: ThreadLinkPullRequest["ciState"]): "passed" | "failing" | "working" | "warning" | "idle" {
  switch (ciState) {
    case "passed":
      return "passed";
    case "failing":
      return "failing";
    case "waiting":
      return "working";
    case "connect":
    case "reconnect":
    case "unreadable":
      return "warning";
    default:
      return "idle";
  }
}

function stateLabel(state: ThreadLinkPullRequest["state"]): string {
  switch (state) {
    case "open":
      return "Open";
    case "draft":
      return "Draft";
    case "merged":
      return "Merged";
    case "closed":
      return "Closed";
  }
}

function ciSummaryLabel(entry: PullRequestEntry): string {
  if (entry.ciLabel) return entry.ciLabel;
  switch (entry.ciState) {
    case "passed":
      return "CI passed";
    case "failing":
      return "CI failing";
    case "waiting":
      return "Waiting on CI";
    case "connect":
      return "Connect GitHub";
    case "reconnect":
      return "Reconnect GitHub";
    case "unreadable":
      return "CI unreadable";
    default:
      return "Checks";
  }
}

function CheckGlyph({ tone }: { tone: "passed" | "failing" | "failed" | "working" | "pending" | "warning" | "neutral" | "idle" }) {
  switch (tone) {
    case "passed":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="check-glyph check-glyph-passed">
          <circle cx="8" cy="8" r="6.25" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <path d="m5.3 8.1 1.8 1.8 3.6-3.7" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      );
    case "failing":
    case "failed":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="check-glyph check-glyph-failed">
          <circle cx="8" cy="8" r="6.25" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <path d="m5.8 5.8 4.4 4.4m0-4.4-4.4 4.4" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
        </svg>
      );
    case "working":
    case "pending":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="check-glyph check-glyph-working">
          <circle cx="8" cy="8" r="6.25" fill="none" stroke="currentColor" strokeWidth="1.4" strokeDasharray="10 6" />
        </svg>
      );
    case "warning":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="check-glyph check-glyph-warning">
          <path d="M8 2.4 14 13H2L8 2.4Z" fill="none" stroke="currentColor" strokeWidth="1.35" strokeLinejoin="round" />
          <path d="M8 6.4v2.9M8 11.2v.01" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
        </svg>
      );
    default:
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="check-glyph check-glyph-neutral">
          <circle cx="8" cy="8" r="6.25" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <path d="M5.5 8h5" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" />
        </svg>
      );
  }
}

export function countOpenPullRequests(
  links: readonly ThreadLink[] | undefined,
  leadCapsule?: Capsule,
): { open: number; failing: number } {
  const seen = new Set<string>();
  let open = 0;
  let failing = 0;
  for (const link of links ?? []) {
    const pr = link.pullRequest;
    const url = safeHttpsUrl(pr?.url);
    if (!pr || !url || seen.has(url)) continue;
    seen.add(url);
    if (pr.state === "open" || pr.state === "draft") {
      open += 1;
      if (pr.ciState === "failing") failing += 1;
    }
  }
  const leadCI = leadCapsule?.checks?.remoteCI;
  const leadUrl = safeHttpsUrl(leadCI?.pullRequestUrl);
  if (leadCI && leadUrl && !seen.has(leadUrl)) {
    const state = leadCI.pullState ?? "open";
    if (state === "open" || state === "draft") {
      open += 1;
      if (leadCI.state === "failing") failing += 1;
    }
  }
  return { open, failing };
}

export function PullRequestsRailButton({
  leadThreadId,
  leadCapsule,
  onOpen,
}: {
  leadThreadId: string;
  leadCapsule?: Capsule;
  onOpen: () => void;
}) {
  const links = useQuery(queries.threadLinks(leadThreadId));
  const counts = useMemo(
    () => countOpenPullRequests(links.data?.items, leadCapsule),
    [links.data?.items, leadCapsule],
  );
  const title =
    counts.open > 0
      ? `Pull requests (${counts.open} open${counts.failing > 0 ? `, ${counts.failing} failing` : ""})`
      : "Pull requests";
  return (
    <button
      type="button"
      className={counts.failing > 0 ? "tool-rail-has-alert" : undefined}
      title={title}
      aria-label={title}
      onClick={onOpen}
    >
      <span className="tool-rail-icon-wrap">
        <PullRequestIcon />
        {counts.open > 0 && (
          <b className={`tool-rail-badge${counts.failing > 0 ? " is-failing" : ""}`} aria-hidden="true">
            {counts.open > 9 ? "9+" : counts.open}
          </b>
        )}
      </span>
      PRs
    </button>
  );
}

function PullRequestCheckList({ capsuleId, waiting }: { capsuleId: string; waiting: boolean }) {
  const remote = useQuery({
    queryKey: ["remote-ci", capsuleId],
    queryFn: ({ signal }) => api.remoteCI(capsuleId, signal),
    refetchInterval: waiting ? 5000 : false,
  });

  const sortedChecks = useMemo(() => {
    const items: RemoteCiCheck[] = remote.data?.checks ?? [];
    return [...items].sort(
      (a, b) => checkOrder(remoteCheckState(a.conclusion)) - checkOrder(remoteCheckState(b.conclusion)),
    );
  }, [remote.data?.checks]);

  if (remote.isPending) {
    return <p className="pr-card-checks-note">Loading checks…</p>;
  }
  if (remote.isError) {
    return (
      <p className="pr-card-checks-error" role="alert">
        {normalizeAPIError(remote.error).message}
      </p>
    );
  }
  if (sortedChecks.length === 0) {
    return <p className="pr-card-checks-note">No check runs reported for this commit.</p>;
  }

  return (
    <ol className="check-results pr-card-checks-list">
      {sortedChecks.map((item) => {
        const state = remoteCheckState(item.conclusion);
        const url = safeHttpsUrl(item.url);
        const word =
          state === "pending"
            ? "Waiting"
            : state === "failed"
              ? "Failed"
              : state === "neutral"
                ? item.conclusion === "skipped"
                  ? "Skipped"
                  : "Neutral"
                : "Passed";
        return (
          <li key={`${item.source}-${item.name}`} className={`check-result ${state}`}>
            <div className="check-result-row">
              <CheckGlyph tone={state} />
              <span className="check-result-name" title={item.name}>
                {item.name}
              </span>
              <span className={state === "passed" ? "sr-only" : "check-result-status"}>
                {word}
              </span>
              {url && (
                <a
                  className="check-result-link"
                  href={url}
                  target="_blank"
                  rel="noreferrer noopener"
                  aria-label={`Open ${item.name}`}
                >
                  Open
                </a>
              )}
            </div>
            {state === "failed" && item.output && (
              <details className="check-result-output">
                <summary>Output</summary>
                <pre>{item.output}</pre>
              </details>
            )}
          </li>
        );
      })}
    </ol>
  );
}

function PullRequestCard({
  entry,
  leadCapsuleId,
  openTabs,
}: {
  entry: PullRequestEntry;
  leadCapsuleId: string;
  openTabs: readonly string[];
}) {
  const [checksOpen, setChecksOpen] = useState(false);
  const canInspectChecks = Boolean(entry.capsuleId && entry.ciState && entry.ciState !== "absent");
  const tone = ciTone(entry.ciState);
  const subagentHref =
    entry.sourceKind === "subagent" && entry.childThreadId
      ? `/ui/capsules/${encodeURIComponent(leadCapsuleId)}${capsuleSearch(
          entry.childThreadId,
          openTabs.includes(entry.childThreadId) ? openTabs : [...openTabs, entry.childThreadId],
        )}`
      : undefined;

  return (
    <li className={`pr-card pr-card-${entry.state}${tone === "failing" ? " pr-card-failing" : ""}`}>
      <div className="pr-card-top">
        <a
          className="pr-card-number"
          href={entry.url}
          target="_blank"
          rel="noreferrer noopener"
        >
          <PullRequestIcon className="pr-card-icon" />
          <span>#{entry.number}</span>
        </a>
        <span className={`pr-state-pill pr-state-${entry.state}`}>{stateLabel(entry.state)}</span>
        {entry.updatedAt && (
          <time className="pr-card-time" dateTime={entry.updatedAt}>
            {relativeTime(entry.updatedAt)}
          </time>
        )}
      </div>

      <div className="pr-card-source">
        {subagentHref ? (
          <Link to={subagentHref} className="pr-card-source-link">
            {entry.sourceName}
          </Link>
        ) : (
          <span className="pr-card-source-name">
            {entry.sourceName}
            {entry.sourceKind === "lead" && <small> · Lead</small>}
          </span>
        )}
      </div>

      <div className="pr-card-footer">
        {entry.ciState && entry.ciState !== "absent" ? (
          canInspectChecks ? (
            <button
              type="button"
              className={`pr-ci-toggle tone-${tone}`}
              aria-expanded={checksOpen}
              onClick={() => setChecksOpen((current) => !current)}
            >
              <CheckGlyph tone={tone} />
              <span>{ciSummaryLabel(entry)}</span>
              <span className="pr-ci-chevron" aria-hidden="true">
                {checksOpen ? "▾" : "▸"}
              </span>
            </button>
          ) : (
            <span className={`pr-ci-static tone-${tone}`}>
              <CheckGlyph tone={tone} />
              <span>{ciSummaryLabel(entry)}</span>
            </span>
          )
        ) : (
          <span className="pr-ci-static tone-idle">No CI reported</span>
        )}
        <a
          className="pr-card-open"
          href={entry.url}
          target="_blank"
          rel="noreferrer noopener"
          aria-label={`Open PR #${entry.number} on GitHub`}
        >
          GitHub ↗
        </a>
      </div>

      {checksOpen && entry.capsuleId && (
        <div className="pr-card-checks">
          <PullRequestCheckList capsuleId={entry.capsuleId} waiting={entry.ciState === "waiting"} />
        </div>
      )}
    </li>
  );
}

export function PullRequestsPane({
  leadThreadId,
  leadCapsule,
}: {
  leadThreadId: string;
  leadCapsule: Capsule;
}) {
  const [searchParams] = useSearchParams();
  const openTabs = openSubagentIds(searchParams);
  const linksQuery = useQuery(queries.threadLinks(leadThreadId));
  const deliveriesQuery = useQuery(queries.deliveries(leadCapsule.id));
  const [closedOpen, setClosedOpen] = useState(false);

  const entries = useMemo<PullRequestEntry[]>(() => {
    const list: PullRequestEntry[] = [];
    const seen = new Set<string>();

    for (const link of linksQuery.data?.items ?? []) {
      const pr = link.pullRequest;
      const url = safeHttpsUrl(pr?.url);
      if (!pr || !url || seen.has(url)) continue;
      seen.add(url);
      list.push({
        key: `link-${link.id}`,
        number: pr.number,
        url,
        state: pr.state,
        ciState: pr.ciState,
        ciLabel: pr.ciLabel,
        sourceName: safeInline(link.name) || "Subagent",
        sourceKind: "subagent",
        capsuleId: link.capsuleRemoved ? undefined : link.childCapsuleId,
        childThreadId: link.childThreadId,
        updatedAt: link.updatedAt,
      });
    }

    const leadDelivery = deliveriesQuery.data?.items.find((item) => item.resultPullRequestUrl);
    const leadCI = leadCapsule.checks?.remoteCI;
    const leadUrl =
      safeHttpsUrl(leadDelivery?.resultPullRequestUrl) ?? safeHttpsUrl(leadCI?.pullRequestUrl);
    if (leadUrl && !seen.has(leadUrl)) {
      const number =
        leadDelivery?.resultPullRequestNumber ?? pullRequestNumberFromUrl(leadUrl);
      if (number) {
        seen.add(leadUrl);
        list.push({
          key: `lead-${leadCapsule.id}`,
          number,
          url: leadUrl,
          state: leadCI?.pullState ?? "open",
          ciState: leadCI?.state,
          ciLabel: leadCI?.label,
          sourceName: safeInline(leadCapsule.name) || "Lead",
          sourceKind: "lead",
          capsuleId: leadCapsule.id,
          updatedAt: leadDelivery?.updatedAt ?? leadCapsule.updatedAt,
        });
      }
    }

    return list;
  }, [linksQuery.data?.items, deliveriesQuery.data?.items, leadCapsule]);

  const openEntries = useMemo(
    () =>
      entries
        .filter((entry) => entry.state === "open" || entry.state === "draft")
        .sort((a, b) => {
          const priority = ciPriority(a.ciState) - ciPriority(b.ciState);
          if (priority !== 0) return priority;
          return Date.parse(b.updatedAt ?? "") - Date.parse(a.updatedAt ?? "");
        }),
    [entries],
  );

  const closedEntries = useMemo(
    () =>
      entries
        .filter((entry) => entry.state === "merged" || entry.state === "closed")
        .sort((a, b) => Date.parse(b.updatedAt ?? "") - Date.parse(a.updatedAt ?? "")),
    [entries],
  );

  if (linksQuery.isPending) {
    return (
      <p className="tool-loading" role="status">
        Loading pull requests…
      </p>
    );
  }
  if (linksQuery.isError) {
    return (
      <p className="inline-error" role="alert">
        {normalizeAPIError(linksQuery.error).message}
      </p>
    );
  }

  if (entries.length === 0) {
    return (
      <div className="pull-requests-pane">
        <div className="pull-requests-empty">
          <PullRequestIcon className="pull-requests-empty-icon" />
          <p>No pull requests yet</p>
          <small>
            Pull requests opened by this lead or its subagents appear here with live CI status.
          </small>
        </div>
      </div>
    );
  }

  const readyCount = openEntries.filter((entry) => entry.ciState === "passed").length;
  const failingCount = openEntries.filter((entry) => entry.ciState === "failing").length;
  const summaryParts: string[] = [];
  if (openEntries.length > 0) summaryParts.push(`${openEntries.length} open`);
  if (readyCount > 0) summaryParts.push(`${readyCount} ready`);
  if (failingCount > 0) summaryParts.push(`${failingCount} failing`);
  if (closedEntries.length > 0) summaryParts.push(`${closedEntries.length} completed`);
  const showClosed = closedOpen || openEntries.length === 0;

  return (
    <div className="pull-requests-pane">
      <div className="pull-requests-header">
        <span className="pull-requests-summary">{summaryParts.join(" · ")}</span>
      </div>

      {openEntries.length > 0 && (
        <section className="pr-group" aria-label="Open pull requests">
          <h3 className="pr-group-heading">
            Open <span>{openEntries.length}</span>
          </h3>
          <ul className="pr-list">
            {openEntries.map((entry) => (
              <PullRequestCard
                key={entry.key}
                entry={entry}
                leadCapsuleId={leadCapsule.id}
                openTabs={openTabs}
              />
            ))}
          </ul>
        </section>
      )}

      {closedEntries.length > 0 && (
        <section className="pr-group" aria-label="Merged and closed pull requests">
          <button
            type="button"
            className="work-queue-group-toggle"
            aria-expanded={showClosed}
            onClick={() => setClosedOpen((current) => !current)}
          >
            <span className="work-queue-group-chevron" aria-hidden="true">
              {showClosed ? "▾" : "▸"}
            </span>
            <span className="work-queue-group-title">Merged &amp; closed</span>
            <span className="work-queue-group-count">{closedEntries.length}</span>
          </button>
          {showClosed && (
            <ul className="pr-list">
              {closedEntries.map((entry) => (
                <PullRequestCard
                  key={entry.key}
                  entry={entry}
                  leadCapsuleId={leadCapsule.id}
                  openTabs={openTabs}
                />
              ))}
            </ul>
          )}
        </section>
      )}
    </div>
  );
}
