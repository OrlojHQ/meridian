import { useQueryClient } from "@tanstack/react-query";
import { type Dispatch, type SetStateAction, useEffect, useRef, useState } from "react";

import type { Thread, ThreadLink } from "../api/generated/types.gen";
import { safeInline } from "./threadText";
import { MAX_SUBAGENT_NAME } from "./subagentReportModel";
import type { ChatItem } from "./threadChat";
import { usePrefersReducedMotion } from "./ui/loading";

export function laneName(link: ThreadLink) {
  return safeInline(link.name).trim().slice(0, MAX_SUBAGENT_NAME) || "Subagent";
}

export function laneStatus(link: ThreadLink) {
  if (link.state === "pending_approval") return "Awaiting approval";
  if (link.phase === "failed" || link.closeReason === "failed") return "Failed";
  if (link.closeReason === "denied") return "Denied";
  if (link.closeReason === "revoked") return "Revoked";
  if (link.closeReason === "cancelled") return "Cancelled";
  // Reports survive subsequent turns. The current live phase takes priority.
  if (link.state === "active") {
    if (link.phase === "awaiting_operator") return "Needs input";
    if (link.phase === "provisioning") return "Starting";
    if (link.phase === "working") return "Working";
  }
  if (link.reportSeq > 0) {
    if (link.lastReportStatus === "failed") return "Failed";
    if (link.lastReportStatus === "blocked") return "Blocked";
    if (link.lastReportStatus === "done") return "Done";
    return "Reported";
  }
  return link.phase === "idle" && link.state === "active" ? "Idle" : "Ended";
}

export type AgentLane = {
  link: ThreadLink;
  status: ReturnType<typeof laneStatus>;
  entering: boolean;
};

const reported = (lane: AgentLane) => lane.status === "Done" || lane.status === "Reported";

function liveStatus(status: AgentLane["status"]) {
  return status === "Starting" || status === "Working" || status === "Needs input" || status === "Awaiting approval";
}

export function flowSummary(lanes: AgentLane[]) {
  const waiting = lanes.filter(({ status }) => status === "Needs input");
  if (waiting.length === 1) return `${laneName(waiting[0].link)} needs input`;
  if (waiting.length) return `${waiting.length} need input`;
  const approvals = lanes.filter(({ status }) => status === "Awaiting approval");
  if (approvals.length) return `${approvals.length} awaiting approval`;
  const attention = lanes.find(({ status }) => status === "Blocked" || status === "Failed");
  if (attention) return `${laneName(attention.link)} · ${attention.status}`;
  const count = `${lanes.length} ${lanes.length === 1 ? "subagent" : "subagents"}`;
  if (lanes.every(reported)) return `${count} reported`;
  return lanes.some(({ status }) => liveStatus(status)) ? `Coordinating ${count}` : count;
}

export type Flow = {
  source?: readonly ThreadLink[];
  fresh: boolean;
  lanes: AgentLane[];
  folding: boolean;
  collapsed: boolean;
};

export const emptyFlow: Flow = { fresh: false, lanes: [], folding: false, collapsed: false };

// The initial link response (including a refresh of a cached page) establishes
// a baseline. A live group retains its finished members while peers are busy;
// historical reports remain behind Agents and the existing wake disclosures.
export function advanceFlow(
  previous: Flow,
  lead: Thread,
  source: readonly ThreadLink[],
  fresh: boolean,
): Flow {
  const baseline = !previous.fresh || !fresh;
  const before = new Map(previous.source?.map((link) => [link.id, link]));
  const group = new Map(previous.lanes.map((lane) => [lane.link.id, lane]));
  const wasActive = previous.lanes.some(({ status }) => liveStatus(status));
  const lanes: AgentLane[] = [];
  let changed = false;
  for (const link of source) {
    if (link.parentThreadId !== lead.id || link.parentCapsuleId !== lead.capsuleId ||
      link.grantId !== lead.coordinationGrantId || link.archivedAt || link.capsuleRemoved ||
      link.closeReason === "detached") continue;
    const status = laneStatus(link);
    const prior = before.get(link.id);
    const member = group.get(link.id);
    const live = liveStatus(status);
    const newReport = !baseline && link.reportSeq > (prior?.reportSeq ?? 0);
    const unresolved = link.state === "active" && (status === "Blocked" || status === "Failed");
    if (!live && !newReport && !member && !unresolved) continue;
    if (!prior || !member || member.status !== status || newReport) changed = true;
    lanes.push({ link, status, entering: !baseline && !prior && live });
  }
  // Starting another group must not bring back the previous receipt.
  const newGroup = !wasActive && lanes.some(({ status }) => liveStatus(status));
  const current = newGroup ? lanes.filter(({ link, status }) =>
    liveStatus(status) || status === "Blocked" || status === "Failed" && link.state === "active" ||
    link.reportSeq !== before.get(link.id)?.reportSeq,
  ) : lanes;
  const settled = current.length > 0 && current.every(reported);
  // A report being available is not evidence of delivery. Only the daemon's
  // delivered sequence confirms a full result read, not a wake headline.
  const delivered = settled && current.every(({ link }) => link.reportDeliveredSeq >= link.reportSeq);
  const newlyDelivered = delivered && current.some(({ link }) =>
    (before.get(link.id)?.reportDeliveredSeq ?? 0) < link.reportSeq);
  return {
    source,
    fresh,
    lanes: current,
    folding: !baseline && delivered && (previous.folding ||
      (newlyDelivered && !previous.collapsed && current.some(({ link }) => group.has(link.id)))),
    collapsed: delivered && (changed || newlyDelivered || previous.collapsed),
  };
}

export type FlowController = {
  flow: Flow;
  setFlow: Dispatch<SetStateAction<Flow>>;
  hidden: boolean;
  setHidden: Dispatch<SetStateAction<boolean>>;
};

// Live lane state for one lead. ThreadConversation owns this so the flow can
// move into the transcript without remounting and resetting entry or fold.
export function useSubagentFlow(
  lead: Thread,
  links: readonly ThreadLink[],
  fresh: boolean,
  enabled = true,
): FlowController {
  const reduced = usePrefersReducedMotion();
  const [flow, setFlow] = useState(emptyFlow);
  const [hidden, setHidden] = useState(false);
  const scope = `${lead.id}:${lead.capsuleId}`;
  const [seenScope, setSeenScope] = useState(scope);
  const client = useQueryClient();
  if (seenScope !== scope) {
    setSeenScope(scope);
    setFlow(emptyFlow);
    setHidden(false);
  } else if (!enabled && (flow.folding || flow.lanes.some((lane) => lane.entering))) {
    setFlow({ ...flow, folding: false, lanes: flow.lanes.map((lane) => ({ ...lane, entering: false })) });
  } else if (enabled && (flow.source !== links || flow.fresh !== fresh)) {
    const next = advanceFlow(flow, lead, links, fresh);
    setFlow({
      ...next,
      lanes: reduced ? next.lanes.map((lane) => ({ ...lane, entering: false })) : next.lanes,
      folding: next.folding && !reduced && !hidden,
    });
    if (hidden && next.lanes.some(({ link, entering, status }) => entering ||
      ((status === "Needs input" || status === "Awaiting approval") &&
        !flow.lanes.some((old) => old.link.id === link.id && old.status === status)))) {
      setHidden(false);
    }
  } else if (enabled && reduced && (flow.folding || flow.lanes.some((lane) => lane.entering))) {
    setFlow({ ...flow, folding: false, lanes: flow.lanes.map((lane) => ({ ...lane, entering: false })) });
  }
  const attention = JSON.stringify(
    flow.lanes
      .filter(({ status }) => status === "Needs input" || status === "Awaiting approval")
      .map(({ link }) => link.id)
      .sort(),
  );
  const previousAttention = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (!enabled) {
      previousAttention.current = undefined;
      return;
    }
    if (fresh && previousAttention.current && previousAttention.current !== attention) {
      void client.invalidateQueries({ queryKey: ["board"] });
    }
    previousAttention.current = fresh ? attention : undefined;
  }, [client, enabled, fresh, attention]);
  return { flow, setFlow, hidden, setHidden };
}

const COORD_PROTOCOL = "meridian.coord.v1";

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function linkIdOf(value: unknown) {
  if (!isRecord(value)) return undefined;
  return typeof value.id === "string" && value.id.length > 0 ? value.id : undefined;
}

// Tool output is untrusted. A malformed receipt yields no ids and never throws.
export function coordinationLinkIds(output: string | undefined): string[] {
  if (!output || !output.includes(COORD_PROTOCOL)) return [];
  try {
    const parsed = JSON.parse(output) as unknown;
    if (!isRecord(parsed)) return [];
    let receipt: unknown = parsed;
    const content = parsed.content;
    if (Array.isArray(content) && content.length === 1 && isRecord(content[0]) &&
      typeof content[0].text === "string") {
      receipt = JSON.parse(content[0].text) as unknown;
    }
    if (!isRecord(receipt) || receipt.protocol !== COORD_PROTOCOL) return [];
    const ids: string[] = [];
    const single = linkIdOf(receipt.link);
    if (single) ids.push(single);
    if (Array.isArray(receipt.links)) {
      for (const item of receipt.links) {
        const id = linkIdOf(item);
        if (id) ids.push(id);
      }
    }
    return ids;
  } catch {
    return [];
  }
}

function parsedTime(value: string | undefined) {
  if (!value) return undefined;
  const parsed = Date.parse(value);
  return Number.isFinite(parsed) ? parsed : undefined;
}

function extremeTime(
  lanes: readonly AgentLane[],
  pick: (lane: AgentLane) => string | undefined,
  max: boolean,
) {
  let best: number | undefined;
  for (const lane of lanes) {
    const parsed = parsedTime(pick(lane));
    if (parsed === undefined) continue;
    if (best === undefined || (max ? parsed > best : parsed < best)) best = parsed;
  }
  return best;
}

function reportsMatch(reports: readonly { linkId?: string }[], laneIds: ReadonlySet<string>) {
  return reports.some((report) => report.linkId !== undefined && laneIds.has(report.linkId));
}

function callsMatch(calls: readonly { output?: string }[], laneIds: ReadonlySet<string>) {
  if (laneIds.size === 0) return false;
  return calls.some((call) => coordinationLinkIds(call.output).some((id) => laneIds.has(id)));
}

// Assistant and tool rows that still belong to the spawn turn, before a
// report arrives or before the lead's post-report reply.
function inSpawnTurn(item: ChatItem, latestReportAt: number | undefined) {
  if (item.kind === "tools") {
    if (latestReportAt === undefined) return true;
    return !item.calls.some((call) => {
      const started = parsedTime(call.startedAt);
      return started !== undefined && started >= latestReportAt;
    });
  }
  if (item.kind !== "assistant") return false;
  if (latestReportAt === undefined) return true;
  const created = parsedTime(item.createdAt);
  return created === undefined || created < latestReportAt;
}

// Insertion index in [0, items.length]. The flow renders before items[index].
export function findSubagentFlowAnchor(items: readonly ChatItem[], lanes: readonly AgentLane[]) {
  const laneIds = new Set(lanes.map((lane) => lane.link.id));
  for (let index = items.length - 1; index >= 0; index -= 1) {
    const item = items[index];
    const matched = item.kind === "subagent_reports"
      ? reportsMatch(item.reports, laneIds)
      : item.kind === "coordination_activity" && item.entries.some((entry) =>
        entry.kind === "subagent_reports" && reportsMatch(entry.reports, laneIds));
    if (matched) return index + 1;
  }
  const latestReportAt = extremeTime(lanes, (lane) => lane.link.lastReportAt, true);
  for (let index = items.length - 1; index >= 0; index -= 1) {
    const item = items[index];
    const matched = item.kind === "tools"
      ? callsMatch(item.calls, laneIds)
      : item.kind === "coordination_activity" && item.entries.some((entry) =>
        entry.kind === "tools" && callsMatch(entry.calls, laneIds));
    if (!matched) continue;
    let cursor = index + 1;
    while (cursor < items.length && inSpawnTurn(items[cursor], latestReportAt)) cursor += 1;
    return cursor;
  }
  const reported = lanes.filter((lane) => lane.link.lastReportAt);
  const earliestReportAt = extremeTime(reported, (lane) => lane.link.lastReportAt, false);
  if (earliestReportAt !== undefined) {
    const index = items.findIndex((item) =>
      (item.kind === "assistant" || item.kind === "user") &&
      (parsedTime(item.createdAt) ?? Number.NEGATIVE_INFINITY) >= earliestReportAt);
    if (index >= 0) return index;
  } else {
    const earliestCreatedAt = extremeTime(lanes, (lane) => lane.link.createdAt, false);
    if (earliestCreatedAt !== undefined) {
      const index = items.findIndex((item) =>
        item.kind === "user" &&
        (parsedTime(item.createdAt) ?? Number.NEGATIVE_INFINITY) > earliestCreatedAt);
      if (index >= 0) return index;
    }
  }
  return items.length;
}
