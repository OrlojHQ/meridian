import { useMutation, useQuery, useQueryClient, type UseQueryResult } from "@tanstack/react-query";
import { useEffect, useId, useRef, useState, type Ref } from "react";
import { Link } from "react-router-dom";

import { api, normalizeAPIError } from "../api/client";
import type { CoordinationGrant, CoordinationRequest, Thread, ThreadLink, ThreadLinkPullRequest } from "../api/generated/types.gen";
import { packMayRunStructured } from "../api/harnessPacks";
import { queries } from "../api/queries";
import { harnessName } from "../shell/capsuleActivity";
import { PromoteSubagent } from "./PromoteSubagent";
import { SpawnApprovalList, SpawnDecision } from "./SpawnApprovals";
import { useSubagentTabs } from "./subagentTabs";
import { subagentDiffstat, subagentHref, subagentPhaseLabels, subagentReportStatusLabel } from "./subagentReportModel";
import { safeInline } from "./threadText";
import { HarnessMark } from "./ui/HarnessMark";
import { SettingsIcon, StopIcon } from "./ui/Icons";
import { Tabs } from "./ui/Tabs";
import { WorkingNotes } from "./WorkingNotes";
import { workQueueProgressText } from "./WorkQueuePane";

// subagentModel names the model (and effort) the subagent's live session last
// reported, or the requested model while provisioning.
export function subagentModel(link: Pick<ThreadLink, "model" | "requestedModel" | "effort">) {
  const model = safeInline(link.model ?? link.requestedModel ?? "").trim().slice(0, 128);
  if (!model) return "";
  const effort = safeInline(link.effort ?? "").trim().slice(0, 128);
  return effort ? `${model} · ${effort}` : model;
}

// removeNotice says what removing a subagent deletes. Its workspace goes with
// the Capsule, so changed files are named; the Thread history is kept.
export function removeNotice(link: Pick<ThreadLink, "name" | "filesChanged">) {
  const files = link.filesChanged ?? 0;
  const work = files > 0
    ? ` Its workspace goes with it, including ${files === 1 ? "1 changed file" : `${files} changed files`}.`
    : "";
  return `Stop ${link.name} and delete its Capsule?${work} The lead can still start new subagents.`;
}

function CapsulePageIcon() {
  return (
    <svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.5">
      <path d="M9.5 2.75h3.75v3.75M13.25 2.75 7.5 8.5" strokeLinecap="round" strokeLinejoin="round" />
      <path d="M11.5 9.5v3a.75.75 0 0 1-.75.75h-7.5a.75.75 0 0 1-.75-.75v-7.5a.75.75 0 0 1 .75-.75h3" strokeLinecap="round" />
    </svg>
  );
}

function PullRequestIcon({ merged }: { merged: boolean }) {
  if (merged) {
    return (
      <svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.5">
        <circle cx="4.5" cy="3.5" r="1.5" />
        <circle cx="4.5" cy="12.5" r="1.5" />
        <circle cx="11.5" cy="10.5" r="1.5" />
        <path d="M4.5 5v6M4.5 5c0 2.75 2.25 4 5.5 4.75" strokeLinecap="round" strokeLinejoin="round" />
      </svg>
    );
  }
  return (
    <svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.5">
      <circle cx="4.5" cy="3.5" r="1.5" />
      <circle cx="4.5" cy="12.5" r="1.5" />
      <circle cx="11.5" cy="12.5" r="1.5" />
      <path d="M4.5 5v6M11.5 11V6.5a2 2 0 0 0-2-2H8M9.5 3 8 4.5 9.5 6" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

function subagentPullRequestBadge(pr: ThreadLinkPullRequest): {
  tone: "open" | "merged" | "failing" | "pending" | "closed";
  label: string;
} {
  if (pr.state === "merged") {
    return { tone: "merged", label: `Pull request #${pr.number} merged` };
  }
  if (pr.state === "closed") {
    return { tone: "closed", label: `Pull request #${pr.number} closed` };
  }
  if (pr.ciState === "failing") {
    return { tone: "failing", label: `Pull request #${pr.number}: ${pr.ciLabel || "CI failing"}` };
  }
  if (pr.state === "draft") {
    return { tone: "closed", label: `Draft pull request #${pr.number}` };
  }
  if (pr.ciState === "waiting") {
    return { tone: "pending", label: `Pull request #${pr.number}: ${pr.ciLabel || "Waiting on CI"}` };
  }
  if (pr.ciState === "passed") {
    return { tone: "open", label: `Pull request #${pr.number}: CI passed` };
  }
  return { tone: "open", label: `Pull request #${pr.number} open` };
}

function SubagentPullRequestBadge({ pr }: { pr: ThreadLinkPullRequest }) {
  const { tone, label } = subagentPullRequestBadge(pr);
  return (
    <a
      className={`subagent-pr pr-${tone}`}
      href={pr.url}
      target="_blank"
      rel="noreferrer"
      title={label}
      aria-label={label}
    >
      <PullRequestIcon merged={pr.state === "merged"} />
      <span>#{pr.number}</span>
    </a>
  );
}

function SubagentRow({ link, request }: { link: ThreadLink; request?: CoordinationRequest }) {
  const queryClient = useQueryClient();
  // On the lead Capsule's page the name opens the subagent as a tab there;
  // a separate link still opens the subagent's own Capsule page.
  const tabs = useSubagentTabs();
  const asTab = tabs !== null && link.parentCapsuleId === tabs.capsuleId;
  const [confirm, setConfirm] = useState(false);
  const remove = useMutation({
    mutationFn: () => api.removeSubagent(link),
    onSuccess: () => setConfirm(false),
    onSettled: async () => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ["thread-links", link.parentThreadId] }),
        queryClient.invalidateQueries({ queryKey: ["board"] }),
      ]);
    },
  });
  const needsYou = link.state === "pending_approval" || link.phase === "awaiting_operator";
  const removed = Boolean(link.capsuleRemoved);
  const removable = !removed && !link.promotedAt;
  const running = !removed && (link.phase === "working" || link.phase === "provisioning");
  const details = [
    harnessName(link.harness),
    subagentModel(link),
    // The phase pill already says a subagent reported, so one report and a
    // "done" status would repeat it; only a second report or another status
    // adds something.
    link.reportSeq > 1 ? `${link.reportSeq} reports` : "",
    link.lastReportStatus && link.lastReportStatus !== "done" ? subagentReportStatusLabel(link.lastReportStatus) : "",
    subagentDiffstat(link),
  ].filter(Boolean);
  return (
    <li className={`subagent-row${removed ? " removed" : ""}`} data-flip-id={link.id}>
      <HarnessMark harness={link.harness} size="md" />
      <div className="subagent-main">
        <div className="subagent-title">
          {asTab ? (
            <>
              <Link
                to={tabs.openHref(link.childThreadId)}
                replace
                className="subagent-name"
                title="Open as a tab on this page"
              >
                {link.name}
              </Link>
              <Link
                to={subagentHref(link)}
                className="subagent-capsule-link"
                aria-label={`Open ${link.name}'s Capsule page`}
                title="Open its Capsule page"
              >
                <CapsulePageIcon />
              </Link>
            </>
          ) : (
            <Link to={subagentHref(link)} className="subagent-name">{link.name}</Link>
          )}
          {link.pullRequest && <SubagentPullRequestBadge pr={link.pullRequest} />}
          {link.promotedAt && (
            <span className="subagent-tag">{link.closeReason === "detached" ? "Promoted, detached" : "Promoted"}</span>
          )}
          <span className={`subagent-phase phase-${removed ? "removed" : link.phase}${needsYou && !removed ? " needs-you" : ""}`}>
            {running && <span className="spinner" aria-hidden="true" />}
            {removed
              ? "Removed"
              : link.state === "pending_approval"
                ? "Waiting for approval"
                : subagentPhaseLabels[link.phase]}
          </span>
          {removable && (
            <button
              type="button"
              className="subagent-remove"
              aria-label={`Stop and remove ${link.name}`}
              title="Stop and remove"
              aria-expanded={confirm}
              disabled={remove.isPending}
              onClick={() => setConfirm((value) => !value)}
            >
              <StopIcon />
            </button>
          )}
        </div>
        <p className="subagent-details">
          {details.map((detail, index) => (
            <span key={index} title={detail === subagentModel(link) ? "Model the subagent last reported" : undefined}>
              {detail}
            </span>
          ))}
        </p>
        {confirm && removable && (
          <div className="subagent-remove-confirm" role="alertdialog" aria-label={`Remove ${link.name}`}>
            <p>{removeNotice(link)}</p>
            <div className="subagent-remove-actions">
              <button
                type="button"
                className="subagent-remove-yes"
                disabled={remove.isPending}
                onClick={() => remove.mutate()}
              >
                {remove.isPending ? "Removing…" : "Remove"}
              </button>
              <button type="button" className="subagent-remove-no" onClick={() => setConfirm(false)}>
                Keep
              </button>
            </div>
          </div>
        )}
        {remove.isError && (
          <p role="alert" className="inline-error">{normalizeAPIError(remove.error).message}</p>
        )}
        {request && <SpawnDecision request={request} />}
      </div>
    </li>
  );
}

// A whole-unit duration in words: "1 day", "3 days", "4 hours", "90 minutes".
export function durationLabel(seconds: number) {
  const plural = (count: number, unit: string) => `${count} ${unit}${count === 1 ? "" : "s"}`;
  if (seconds > 0 && seconds % 86_400 === 0) return plural(seconds / 86_400, "day");
  if (seconds > 0 && seconds % 3_600 === 0) return plural(seconds / 3_600, "hour");
  return plural(Math.round(seconds / 60), "minute");
}

// Leads have depth 1, so every spawn is a direct subagent and the lead can
// start at most the smaller of the two caps in any 24 hours. The grant has
// no fixed end: it pauses after the unattended limit without the operator.
export function grantLimits(
  grant: Pick<
    CoordinationGrant,
    | "spawnsInWindow"
    | "maxChildren"
    | "maxDescendants"
    | "maxLiveCapsules"
    | "unattendedLimitSeconds"
    | "spawnApproval"
    | "state"
  >,
  open: boolean,
  { approval = true, live = true }: { approval?: boolean; live?: boolean } = {},
) {
  const total = Math.min(grant.maxChildren, grant.maxDescendants);
  const parts = [`${grant.spawnsInWindow} of ${total} started in 24 hours`];
  if (live) parts.push(`up to ${grant.maxLiveCapsules} at a time`);
  if (open) {
    parts.push(
      grant.state === "lapsed"
        ? "paused until you message the lead"
        : `pauses after ${durationLabel(grant.unattendedLimitSeconds)} without you`,
    );
  }
  if (approval && grant.spawnApproval === "operator") parts.push("approve each spawn");
  return parts.join(" · ");
}

// Subagent Threads name their lead above the transcript. A lead's subagents
// live behind the composer's Agents button (SubagentsButton) so they do not
// crowd the conversation. Neither view shows report text: that lives only in
// each subagent's encrypted transcript.
export function ThreadSubagents({ thread }: { thread: Thread }) {
  if (!thread.coordinationGrantId || !thread.parentThreadId) return null;
  return <SubagentOf thread={thread} />;
}

function AgentsIcon() {
  return (
    <svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.5">
      <circle cx="6" cy="5.5" r="2.25" />
      <path d="M1.75 13.25c.4-2.3 2.1-3.75 4.25-3.75s3.85 1.45 4.25 3.75" strokeLinecap="round" />
      <path d="M10.5 3.6a2.1 2.1 0 1 1 .6 4.1M12 9.7c1.3.4 2.1 1.6 2.3 3.2" strokeLinecap="round" />
    </svg>
  );
}

function agentQueryStatus(query: UseQueryResult, subject: string) {
  if (query.isFetching && (query.failureCount > 0 || query.isError || (query.isPending && query.errorUpdateCount > 0))) {
    return `Retrying ${subject}…`;
  }
  if (query.isPending) return `Loading ${subject}…`;
  if (query.isError) return query.data ? `Could not refresh ${subject}.` : `Could not load ${subject}.`;
  return "";
}

function AgentQueryNotice({ query, subject }: { query: UseQueryResult; subject: string }) {
  const status = agentQueryStatus(query, subject);
  if (!status) return null;
  const failed = query.isError && !query.isFetching;
  const updated = query.dataUpdatedAt ? new Date(query.dataUpdatedAt) : undefined;
  return (
    <p role={failed ? "alert" : "status"} className={failed ? "inline-error" : "tool-loading"}>
      {status}{query.data !== undefined && " Showing the last known data."}{" "}
      {updated && (
        <>Last updated <time dateTime={updated.toISOString()}>{updated.toLocaleString()}</time>.{" "}</>
      )}
      {failed && (
        <button type="button" className="text-button" aria-label={`Retry ${subject}`} onClick={() => void query.refetch()}>
          Retry
        </button>
      )}
    </p>
  );
}

// The lead's Agents button: a count with an attention dot when a subagent or a
// queued spawn waits on the operator. It opens the subagent list above the
// composer; Escape or a click elsewhere closes it.
export function SubagentsButton({ thread, buttonRef }: { thread: Thread; buttonRef?: Ref<HTMLButtonElement> }) {
  const grantId = thread.coordinationGrantId ?? "";
  const lead = Boolean(thread.coordinationGrantId && !thread.parentThreadId);
  const [open, setOpen] = useState(false);
  const panelId = useId();
  const root = useRef<HTMLDivElement>(null);
  const links = useQuery({ ...queries.threadLinks(thread.id), enabled: lead });
  const pending = useQuery({ ...queries.coordinationRequests(), enabled: lead });
  const workQueue = useQuery({ ...queries.workQueue(thread.id), enabled: lead });
  useEffect(() => {
    if (!open) return;
    const onPointer = (event: PointerEvent) => {
      if (root.current && !root.current.contains(event.target as Node)) setOpen(false);
    };
    const onKey = (event: globalThis.KeyboardEvent) => {
      if (event.key === "Escape") setOpen(false);
    };
    document.addEventListener("pointerdown", onPointer);
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("pointerdown", onPointer);
      document.removeEventListener("keydown", onKey);
    };
  }, [open]);
  if (!lead) return null;
  const current = (links.data?.items ?? []).filter((link) => !link.archivedAt && !link.capsuleRemoved);
  const queuePausedFailures = Boolean(
    workQueue.data?.paused && workQueue.data.pauseReason === "failure_threshold",
  );
  const requests = (pending.data?.items ?? []).filter((item) => item.grantId === grantId);
  const waiting =
    current.filter((link) =>
      (link.phase === "awaiting_operator" || link.state === "pending_approval") &&
      !requests.some((request) => request.linkId === link.id),
    ).length +
    requests.length +
    (queuePausedFailures ? 1 : 0);
  // Provisioning counts as working, matching the spinner on each row.
  const working = current.filter((link) => link.phase === "working" || link.phase === "provisioning").length;
  const linkStatus = agentQueryStatus(links, "subagents");
  const status = [linkStatus, agentQueryStatus(pending, "pending approvals")].filter(Boolean).join(" ");
  const label = [
    !current.length && (linkStatus || requests.length > 0)
      ? "Agents"
      : `${current.length} ${current.length === 1 ? "agent" : "agents"}`,
    working > 0 ? `${working} working` : "",
    waiting > 0 ? `${waiting} need you` : "",
    status,
  ].filter(Boolean).join(", ");
  return (
    <div className="composer-agents" ref={root}>
      <button
        ref={buttonRef}
        type="button"
        className={`composer-chip${waiting > 0 ? " needs-you" : ""}`}
        aria-expanded={open}
        aria-controls={open ? panelId : undefined}
        aria-label={label}
        title={status || "Subagents"}
        onClick={() => setOpen((value) => !value)}
      >
        <AgentsIcon />
        <span>Agents</span>
        {working > 0 ? (
          <span className="composer-chip-working" aria-hidden="true">
            <span className="spinner" />
            {working} working
          </span>
        ) : (
          current.length > 0 && <span className="composer-chip-count">{current.length}</span>
        )}
        {status && (
          <span className="composer-chip-count" aria-hidden="true">
            {links.isError || pending.isError ? "!" : "…"}
          </span>
        )}
        {waiting > 0 && <span className="composer-chip-dot" aria-hidden="true" />}
      </button>
      {open && (
        <div className="composer-popover" id={panelId}>
          <SubagentsPanel thread={thread} grantId={grantId} />
        </div>
      )}
    </div>
  );
}

function SubagentOf({ thread }: { thread: Thread }) {
  // Shown as a tab on the lead Capsule's page, the page header and its pull
  // request controls stay the lead's, so this notice says whose they are.
  const tabs = useSubagentTabs();
  const asTab = tabs !== null && tabs.capsuleId !== thread.capsuleId;
  const lead = useQuery(queries.thread(thread.parentThreadId ?? ""));
  const capsule = useQuery(queries.capsule(thread.capsuleId));
  const leadCapsule = useQuery({
    ...queries.capsule(lead.data?.capsuleId ?? ""),
    enabled: Boolean(lead.data?.capsuleId),
  });
  const parentLinks = useQuery({
    ...queries.threadLinks(thread.parentThreadId ?? ""),
    enabled: Boolean(thread.parentThreadId),
  });
  const link = parentLinks.data?.items.find((item) => item.childThreadId === thread.id);
  const modelLabel = link ? subagentModel(link) : "";
  const leadHref = lead.data
    ? asTab && lead.data.capsuleId === tabs.capsuleId
      ? tabs.sessionHref(lead.data.id)
      : `/ui/capsules/${encodeURIComponent(lead.data.capsuleId)}?session=${encodeURIComponent(lead.data.id)}`
    : undefined;
  const leadName = leadCapsule.data ? safeInline(leadCapsule.data.name) || "Lead" : "Lead";
  const leadLink = leadHref ? (
    <Link to={leadHref} replace={asTab} aria-label="Open the lead">
      {leadName}
    </Link>
  ) : null;
  const promoted = capsule.data?.role === "main";
  return (
    <div className="notice subagent-of" role="status">
      <div className="subagent-of-header">
        {!promoted && (
          <nav className="thread-breadcrumb" aria-label="Lead Thread">
            {leadLink ?? <span>Lead</span>}
            <span aria-hidden="true"> / </span>
            <span>This subagent</span>
          </nav>
        )}
        <span className="subagent-runtime-badge">
          <HarnessMark harness={thread.harness} size="sm" />
          <span>{harnessName(thread.harness)}</span>
          {modelLabel && (
            <>
              <span aria-hidden="true">·</span>
              <span>{modelLabel}</span>
            </>
          )}
        </span>
      </div>
      <p>
        {promoted
          ? capsule.data?.linkId
            ? "Promoted from a subagent; its lead can still message it."
            : "Promoted from a subagent and detached from its lead."
          : "Permission and input requests come to you, not the lead."}{" "}
        {promoted ? leadLink : null}
      </p>
      {asTab && (
        <p className="subagent-tab-scope">
          It runs in its own Capsule. The page header and pull request controls are the lead
          Capsule&apos;s; Changes, Preview and Files show this subagent&apos;s.{" "}
          <Link to={subagentHref({ childCapsuleId: thread.capsuleId, childThreadId: thread.id })}>
            Open its Capsule page
          </Link>
        </p>
      )}
      {capsule.data && <PromoteSubagent capsule={capsule.data} />}
    </div>
  );
}

// The daemon allows 1 to 16 subagent Capsules at a time.
const AT_ONCE_CHOICES = Array.from({ length: 16 }, (_, index) => index + 1);

// How long a finished subagent idles before it is archived and, when nothing
// in its workspace is unsaved, its Capsule deleted. 0 turns both off.
const CLEANUP_CHOICES: { seconds: number; label: string }[] = [
  { seconds: 15 * 60, label: "15 minutes" },
  { seconds: 60 * 60, label: "1 hour" },
  { seconds: 4 * 60 * 60, label: "4 hours" },
  { seconds: 24 * 60 * 60, label: "1 day" },
  { seconds: 0, label: "Never" },
];

// How long the lead keeps coordinating after your last message, spawn
// approval, or settings change. The server allows 5 minutes to 3 days.
const UNATTENDED_CHOICES: { seconds: number; label: string }[] = [
  { seconds: 60 * 60, label: "1 hour" },
  { seconds: 4 * 60 * 60, label: "4 hours" },
  { seconds: 24 * 60 * 60, label: "1 day" },
  { seconds: 3 * 24 * 60 * 60, label: "3 days" },
];

export function unattendedChoices(current: number) {
  if (UNATTENDED_CHOICES.some((choice) => choice.seconds === current)) return UNATTENDED_CHOICES;
  return [...UNATTENDED_CHOICES, { seconds: current, label: durationLabel(current) }].sort(
    (a, b) => a.seconds - b.seconds,
  );
}

export function cleanupChoices(current: number) {
  if (CLEANUP_CHOICES.some((choice) => choice.seconds === current)) return CLEANUP_CHOICES;
  const hours = current / 3600;
  const label = Number.isInteger(hours) ? `${hours} hours` : `${Math.round(current / 60)} minutes`;
  return [...CLEANUP_CHOICES, { seconds: current, label }].sort(
    (a, b) => (a.seconds || Infinity) - (b.seconds || Infinity),
  );
}

const grantStateLabels: Record<CoordinationGrant["state"], string> = {
  active: "Active",
  lapsed: "Paused",
  revoked: "Stopped",
  expired: "Ended",
};

export function SubagentsPanel({ thread, grantId }: { thread: Thread; grantId: string }) {
  const queryClient = useQueryClient();
  const [confirm, setConfirm] = useState(false);
  const [settings, setSettings] = useState(false);
  // The Notes tab holds the tree's working notes (ADR 0060 section 1).
  const [tab, setTab] = useState("subagents");
  const settingsId = useId();
  const grant = useQuery(queries.coordinationGrant(grantId));
  const links = useQuery(queries.threadLinks(thread.id));
  const pending = useQuery(queries.coordinationRequests());
  const workQueue = useQuery(queries.workQueue(thread.id));
  const projects = useQuery({
    ...queries.projects(),
    enabled: Boolean(settings && grant.data?.projectId),
  });
  const capabilities = useQuery({
    ...queries.capabilities(),
    enabled: settings,
  });
  const project = projects.data?.items.find((item) => item.id === grant.data?.projectId);
  const structuredHarnesses = (project?.harnessImages ?? [])
    .filter((item) => packMayRunStructured(item, capabilities.data?.harnessImages ?? []))
    .map((item) => item.name);
  const workerHarness =
    grant.data?.workerModel?.mode === "custom" && grant.data.workerModel.harness
      ? grant.data.workerModel.harness
      : thread.harness;
  const pendingByLink = new Map(
    (pending.data?.items ?? []).filter((item) => item.grantId === grantId).map((item) => [item.linkId, item]),
  );
  const grantKey = queries.coordinationGrant(grantId).queryKey;
  const optimisticGrant = (patch: Partial<CoordinationGrant>) => async () => {
    await queryClient.cancelQueries({ queryKey: grantKey });
    const previous = queryClient.getQueryData<CoordinationGrant>(grantKey);
    if (previous) {
      queryClient.setQueryData<CoordinationGrant>(grantKey, { ...previous, ...patch });
    }
    return { previous };
  };
  const rollbackGrant = (_error: unknown, _vars: unknown, context?: { previous?: CoordinationGrant }) => {
    if (context?.previous) {
      queryClient.setQueryData(grantKey, context.previous);
    }
    void queryClient.invalidateQueries({ queryKey: grantKey });
  };
  const applyGrant = (updated: CoordinationGrant) => {
    queryClient.setQueryData(grantKey, updated);
  };
  const harnesses = useMutation({
    mutationFn: (allowedHarnesses: string[]) => {
      if (!grant.data) throw new Error("Grant is not loaded");
      return api.updateCoordinationGrant(grant.data, { allowedHarnesses });
    },
    onMutate: (allowedHarnesses) => optimisticGrant({ allowedHarnesses })(),
    onError: rollbackGrant,
    onSuccess: applyGrant,
  });
  const approval = useMutation({
    mutationFn: (spawnApproval: "auto" | "operator") => {
      if (!grant.data) throw new Error("Grant is not loaded");
      return api.updateCoordinationGrant(grant.data, { spawnApproval });
    },
    onMutate: (spawnApproval) => optimisticGrant({ spawnApproval })(),
    onError: rollbackGrant,
    onSuccess: applyGrant,
  });
  const cleanup = useMutation({
    mutationFn: (archiveAfterSeconds: number) => {
      if (!grant.data) throw new Error("Grant is not loaded");
      return api.updateCoordinationGrant(grant.data, { archiveAfterSeconds });
    },
    onMutate: (archiveAfterSeconds) => optimisticGrant({ archiveAfterSeconds })(),
    onError: rollbackGrant,
    onSuccess: applyGrant,
  });
  const unattended = useMutation({
    mutationFn: (unattendedLimitSeconds: number) => {
      if (!grant.data) throw new Error("Grant is not loaded");
      return api.updateCoordinationGrant(grant.data, { unattendedLimitSeconds });
    },
    onMutate: (unattendedLimitSeconds) => optimisticGrant({ unattendedLimitSeconds })(),
    onError: rollbackGrant,
    onSuccess: applyGrant,
  });
  const atOnce = useMutation({
    mutationFn: (maxLiveCapsules: number) => {
      if (!grant.data) throw new Error("Grant is not loaded");
      return api.updateCoordinationGrant(grant.data, { maxLiveCapsules });
    },
    onMutate: (maxLiveCapsules) => optimisticGrant({ maxLiveCapsules })(),
    onError: rollbackGrant,
    onSuccess: applyGrant,
  });
  const revoke = useMutation({
    mutationFn: () => {
      if (!grant.data) throw new Error("Grant is not loaded");
      return api.revokeCoordinationGrant(grant.data);
    },
    onSettled: async () => {
      setConfirm(false);
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ["coordination-grant", grantId] }),
        queryClient.invalidateQueries({ queryKey: ["thread-links", thread.id] }),
      ]);
    },
  });
  const grantBusy =
    harnesses.isPending ||
    approval.isPending ||
    cleanup.isPending ||
    unattended.isPending ||
    atOnce.isPending;
  const items = links.data?.items ?? [];
  const current = items.filter((link) => !link.archivedAt && !link.capsuleRemoved);
  // Approvals and links poll independently. Keep a decision visible until
  // its current row can host it, even if the links lookup failed.
  const unmatched = Array.from(pendingByLink.values()).filter(
    (request) => !current.some((link) => link.id === request.linkId),
  );
  const archived = items.filter((link) => link.archivedAt && !link.capsuleRemoved);
  const removed = items.filter((link) => link.capsuleRemoved);
  // A lapsed lead is paused, not ended: its settings stay editable, and
  // changing one counts as you coming back.
  const active = grant.data?.state === "active";
  const lapsed = grant.data?.state === "lapsed";
  const open = active || lapsed;
  const approvalId = `grant-spawn-approval-${grantId}`;
  const unattendedId = `grant-unattended-${grantId}`;
  const atOnceId = `grant-at-once-${grantId}`;
  const cleanupId = `grant-cleanup-${grantId}`;
  return (
    <section className="thread-subagents" aria-label="Subagents">
      <header className="subagents-header">
        <div className="subagents-heading">
          {/* The tabs name the panel, so it has no separate title. */}
          <Tabs
            label="Agents panel"
            value={tab}
            onChange={setTab}
            variant="underline"
            tabs={[
              { id: "subagents", label: "Subagents" },
              { id: "notes", label: "Notes" },
            ]}
          />
          {grant.data && (
            <span className={`subagents-state state-${grant.data.state}`}>{grantStateLabels[grant.data.state]}</span>
          )}
          {active && grant.data?.spawnApproval === "operator" && (
            <span className="subagents-approving">Approving spawns</span>
          )}
          <span className="subagents-tools">
            {grant.data && tab === "subagents" && (
              <button
                type="button"
                className="subagents-settings-toggle"
                aria-label="Subagent settings"
                title="Limits and spawn approval"
                aria-expanded={settings}
                aria-controls={settings ? settingsId : undefined}
                onClick={() => setSettings((value) => !value)}
              >
                <SettingsIcon />
              </button>
            )}
            {open && !confirm && tab === "subagents" && (
              <button type="button" className="subagents-stop" onClick={() => setConfirm(true)}>
                Stop subagents
              </button>
            )}
          </span>
        </div>
      </header>
      <AgentQueryNotice query={grant} subject="coordination grant" />
      {tab === "notes" ? (
        <WorkingNotes grantId={grantId} grant={grant.data} />
      ) : (
      <>
      <AgentQueryNotice query={links} subject="subagents" />
      <AgentQueryNotice query={pending} subject="pending approvals" />
      {lapsed && (
        <p className="subagents-lapsed">
          Paused while you were away. Send the lead a message to let it start subagents again.
        </p>
      )}
      {workQueue.data && workQueue.data.summary.total > 0 && (
        <p
          className={`subagents-queue-summary${
            workQueue.data.paused && workQueue.data.pauseReason === "failure_threshold" ? " warning" : ""
          }`}
        >
          <span>
            Queue: {workQueueProgressText(workQueue.data)}
            {workQueue.data.paused
              ? workQueue.data.pauseReason === "failure_threshold"
                ? " · paused on failures"
                : " · paused"
              : ""}
          </span>
          <Link to="#queue">Open queue</Link>
        </p>
      )}
      {settings && grant.data && (
        <div className="subagents-settings" id={settingsId} role="group" aria-label="Subagent settings">
          {open && (
            <label className="subagents-setting" htmlFor={unattendedId}>
              <span className="subagents-switch-text">
                <span>Pause without you</span>
                <small>The lead stops starting subagents after this long without a message from you.</small>
              </span>
              <select
                id={unattendedId}
                className="subagents-unattended"
                value={grant.data.unattendedLimitSeconds}
                disabled={grantBusy}
                onChange={(event) => unattended.mutate(Number(event.currentTarget.value))}
              >
                {unattendedChoices(grant.data.unattendedLimitSeconds).map((choice) => (
                  <option key={choice.seconds} value={choice.seconds}>{choice.label}</option>
                ))}
              </select>
            </label>
          )}
          {open && (
            <label className="subagents-setting" htmlFor={atOnceId}>
              <span className="subagents-switch-text">
                <span>Run at once</span>
                <small>Subagents the lead can run at a time.</small>
              </span>
              <select
                id={atOnceId}
                value={grant.data.maxLiveCapsules}
                disabled={grantBusy}
                onChange={(event) => atOnce.mutate(Number(event.currentTarget.value))}
              >
                {AT_ONCE_CHOICES.map((count) => (
                  <option key={count} value={count}>{count}</option>
                ))}
              </select>
            </label>
          )}
          {open && (
            <label className="subagents-setting" htmlFor={cleanupId}>
              <span className="subagents-switch-text">
                <span>Clean up finished subagents</span>
                <small>Deletes a done subagent's Capsule after this long idle, unless it has unsaved changes.</small>
              </span>
              <select
                id={cleanupId}
                className="subagents-cleanup"
                value={grant.data.archiveAfterSeconds}
                disabled={grantBusy}
                onChange={(event) => cleanup.mutate(Number(event.currentTarget.value))}
              >
                {cleanupChoices(grant.data.archiveAfterSeconds).map((choice) => (
                  <option key={choice.seconds} value={choice.seconds}>{choice.label}</option>
                ))}
              </select>
            </label>
          )}
          {open && (
            <label className="subagents-switch" htmlFor={approvalId}>
              <input
                id={approvalId}
                type="checkbox"
                role="switch"
                checked={grant.data.spawnApproval === "operator"}
                disabled={grantBusy}
                onChange={(event) => approval.mutate(event.currentTarget.checked ? "operator" : "auto")}
              />
              <span className="subagents-switch-text">
                <span>Approve each spawn</span>
                <small>When off, the lead starts subagents on its own.</small>
              </span>
            </label>
          )}
          {open && structuredHarnesses.length > 1 && (
            <fieldset className="subagents-harnesses">
              <legend>Allowed harnesses</legend>
              <div className="subagents-harness-list">
                {structuredHarnesses.map((harness) => {
                  const checked = grant.data.allowedHarnesses.includes(harness);
                  const onlyOne = checked && grant.data.allowedHarnesses.length <= 1;
                  // Spawns that name no harness go to the worker default, so
                  // that harness stays allowed until the Worker Model moves.
                  const workerDefault = checked && harness === workerHarness;
                  return (
                    <label
                      key={harness}
                      className="subagents-harness-option"
                      title={workerDefault ? "New workers use this harness by default" : undefined}
                    >
                      <input
                        type="checkbox"
                        checked={checked}
                        disabled={grantBusy || onlyOne || workerDefault}
                        onChange={(event) => {
                          const next = event.currentTarget.checked
                            ? [...grant.data.allowedHarnesses, harness]
                            : grant.data.allowedHarnesses.filter((item) => item !== harness);
                          if (next.length > 0) harnesses.mutate(next);
                        }}
                      />
                      <span>{harnessName(harness)}</span>
                    </label>
                  );
                })}
              </div>
            </fieldset>
          )}
          <p
            className="subagents-limits"
            title={active ? `Pauses ${new Date(grant.data.lapsesAt).toLocaleString()} unless you message the lead` : undefined}
          >
            {grantLimits(grant.data, open, { approval: false, live: !open })}
          </p>
        </div>
      )}
      {confirm && (
        <div className="subagents-confirm" role="alertdialog" aria-label="Stop subagents">
          <p>The lead can no longer start subagents, and running subagents are cancelled and paused.</p>
          <div className="subagents-confirm-actions">
            <button type="button" className="danger" disabled={revoke.isPending} onClick={() => revoke.mutate()}>
              Confirm stop
            </button>
            <button type="button" className="secondary" onClick={() => setConfirm(false)}>Keep running</button>
          </div>
        </div>
      )}
      {revoke.isError && (
        <p role="alert" className="inline-error">{normalizeAPIError(revoke.error).message}</p>
      )}
      {approval.isError && (
        <p role="alert" className="inline-error">{normalizeAPIError(approval.error).message}</p>
      )}
      {cleanup.isError && (
        <p role="alert" className="inline-error">{normalizeAPIError(cleanup.error).message}</p>
      )}
      {unattended.isError && (
        <p role="alert" className="inline-error">{normalizeAPIError(unattended.error).message}</p>
      )}
      {atOnce.isError && (
        <p role="alert" className="inline-error">{normalizeAPIError(atOnce.error).message}</p>
      )}
      {harnesses.isError && (
        <p role="alert" className="inline-error">{normalizeAPIError(harnesses.error).message}</p>
      )}
      {items.length === 0 && unmatched.length === 0 && links.isSuccess && pending.isSuccess && grant.isSuccess && (
        <div className="subagents-empty">
          <p className="subagents-empty-title">No subagents yet</p>
          <p>
            {open
              ? "The lead starts subagents when work splits up, or when you ask it to. Each runs in its own Capsule and shows up here."
              : "This lead did not start any subagents."}
          </p>
        </div>
      )}
      {(items.length > 0 || unmatched.length > 0) && (
        <SpawnApprovalList
          className="subagent-list"
          signature={[...unmatched.map((request) => request.id), ...current.map((link) => link.id)].join("|")}
        >
          {unmatched.map((request) => (
            <li key={request.id} className="subagent-row" data-flip-id={request.id}>
              <div className="subagent-main">
                <p>Pending spawn request <bdi>{safeInline(request.id)}</bdi>. Subagent details unavailable.</p>
                <SpawnDecision request={request} />
              </div>
            </li>
          ))}
          {current.map((link) => (
            <SubagentRow key={link.id} link={link} request={pendingByLink.get(link.id)} />
          ))}
          {archived.length > 0 && (
            <li className="subagent-archived">
              <details>
                <summary>Archived ({archived.length})</summary>
                <ul className="subagent-list">
                  {archived.map((link) => <SubagentRow key={link.id} link={link} />)}
                </ul>
              </details>
            </li>
          )}
          {removed.length > 0 && (
            <li className="subagent-archived">
              <details>
                <summary>Removed ({removed.length})</summary>
                <ul className="subagent-list">
                  {removed.map((link) => <SubagentRow key={link.id} link={link} />)}
                </ul>
              </details>
            </li>
          )}
        </SpawnApprovalList>
      )}
      </>
      )}
    </section>
  );
}
