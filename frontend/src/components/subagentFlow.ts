import type { Thread, ThreadLink } from "../api/generated/types.gen";
import { safeInline } from "./threadText";
import { MAX_SUBAGENT_NAME } from "./subagentReportModel";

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
