import { safeInline } from "./threadText";

export type PlanStepStatus = "pending" | "in_progress" | "completed" | "skipped" | "failed";

export type PlanStep = {
  title: string;
  activeTitle?: string;
  status: PlanStepStatus;
};

export type ThreadPlan = {
  steps: PlanStep[];
  more: number;
};

const MAX_STEPS = 64;
const MAX_TITLE = 240;

const cleanTitle = (value: unknown) => {
  if (typeof value !== "string") return "";
  const cleaned = safeInline(value).trim();
  return cleaned.length > MAX_TITLE ? `${cleaned.slice(0, MAX_TITLE - 1)}…` : cleaned;
};

function normalizeStatus(value: unknown): PlanStepStatus {
  if (typeof value !== "string") return "pending";
  switch (value.trim().toLowerCase()) {
    case "completed":
    case "done":
      return "completed";
    case "in_progress":
    case "inprogress":
    case "running":
      return "in_progress";
    case "skipped":
    case "cancelled":
    case "canceled":
      return "skipped";
    case "failed":
    case "error":
      return "failed";
    default:
      return "pending";
  }
}

// ACP harnesses prefix tool summaries with the tool's title line before JSON.
function extractJSONObject(summary: string): Record<string, unknown> | undefined {
  const trimmed = summary.trim();
  const candidates = [trimmed];
  const newline = trimmed.indexOf("\n");
  if (newline >= 0) {
    const rest = trimmed.slice(newline + 1).trim();
    if (rest.startsWith("{")) candidates.push(rest);
  }
  const brace = trimmed.indexOf("{");
  if (brace > 0) candidates.push(trimmed.slice(brace));
  for (const candidate of candidates) {
    if (!candidate.startsWith("{")) continue;
    try {
      const parsed: unknown = JSON.parse(candidate);
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
        return parsed as Record<string, unknown>;
      }
    } catch {
      // Try next candidate.
    }
  }
  return undefined;
}

// isPlanToolName reports whether a tool call carries a harness's native
// step checklist (ACP/Codex "plan", Claude/OpenCode TodoWrite, or update_plan /
// update_steps).
export function isPlanToolName(toolName: string): boolean {
  const normalized = toolName.trim();
  if (!normalized) return false;
  switch (normalized.toLowerCase()) {
    case "plan":
    case "todowrite":
    case "update_plan":
    case "update_steps":
      return true;
    default:
      return false;
  }
}

// isChecklistResultTool reports whether the checklist arrives in the
// tool_result body (ACP/Codex "plan") rather than the tool_start input.
export function isChecklistResultTool(toolName: string): boolean {
  return toolName.trim().toLowerCase() === "plan";
}

// parsePlanFromToolInput parses Claude's TodoWrite, OpenCode's todowrite, and
// update_plan / update_steps JSON inputs into a bounded ThreadPlan.
export function parsePlanFromToolInput(toolName: string, summary: string): ThreadPlan | undefined {
  if (!isPlanToolName(toolName) || isChecklistResultTool(toolName)) return undefined;
  const payload = extractJSONObject(summary);
  if (!payload) return undefined;
  const rawList = Array.isArray(payload.todos)
    ? payload.todos
    : Array.isArray(payload.steps)
      ? payload.steps
      : Array.isArray(payload.plan)
        ? payload.plan
        : undefined;
  if (!rawList || rawList.length === 0) return undefined;
  const steps: PlanStep[] = [];
  for (const entry of rawList) {
    if (!entry || typeof entry !== "object" || Array.isArray(entry)) continue;
    const item = entry as Record<string, unknown>;
    const title = cleanTitle(item.content ?? item.title ?? item.step);
    if (!title) continue;
    if (steps.length >= MAX_STEPS) break;
    const activeTitle = cleanTitle(item.activeForm);
    steps.push({
      title,
      ...(activeTitle ? { activeTitle } : {}),
      status: normalizeStatus(item.status),
    });
  }
  if (steps.length === 0) return undefined;
  return { steps, more: Math.max(0, rawList.length - steps.length) };
}

// parsePlanFromChecklist parses the "[x] / [~] / [ ] / [-] / [!]" checklist
// emitted by the ACP and Codex adapters for their native plan updates.
export function parsePlanFromChecklist(text: string): ThreadPlan | undefined {
  const lines = text.replace(/\r\n?/g, "\n").split("\n");
  const steps: PlanStep[] = [];
  let more = 0;
  for (const rawLine of lines) {
    const line = rawLine.trim();
    if (!line) continue;
    const moreMatch = /^…\s+(\d+)\s+more$/i.exec(line);
    if (moreMatch) {
      const count = Number.parseInt(moreMatch[1], 10);
      if (Number.isFinite(count) && count > 0) more = count;
      continue;
    }
    const match = /^\[(x|~| |-|!)\]\s+(.+)$/i.exec(line);
    if (!match) return undefined;
    const title = cleanTitle(match[2]);
    if (!title) continue;
    if (steps.length >= MAX_STEPS) {
      more += 1;
      continue;
    }
    let status: PlanStepStatus = "pending";
    switch (match[1].toLowerCase()) {
      case "x":
        status = "completed";
        break;
      case "~":
        status = "in_progress";
        break;
      case "-":
        status = "skipped";
        break;
      case "!":
        status = "failed";
        break;
    }
    steps.push({ title, status });
  }
  if (steps.length === 0) return undefined;
  return { steps, more };
}

export function planCounts(plan: ThreadPlan) {
  let completed = 0;
  let inProgress = 0;
  for (const step of plan.steps) {
    if (step.status === "completed") completed += 1;
    else if (step.status === "in_progress") inProgress += 1;
  }
  return { completed, inProgress, total: plan.steps.length + plan.more };
}

export function activePlanFocus(plan: ThreadPlan | undefined): string | undefined {
  if (!plan) return undefined;
  const active = plan.steps.find((step) => step.status === "in_progress");
  if (!active) return undefined;
  return active.activeTitle || active.title;
}

// formatToolFocus produces a concise live focus line for a currently running
// tool when no in-progress plan step is active.
export function formatToolFocus(name: string, summary: string): string | undefined {
  const cleanName = safeInline(name).trim();
  if (!cleanName) return undefined;
  const cleanSummary = safeInline(summary).trim();
  if (!cleanSummary || cleanSummary.startsWith("{") || cleanSummary.startsWith("[")) {
    return `Running ${cleanName}`;
  }
  const combined = cleanSummary.toLowerCase().startsWith(cleanName.toLowerCase())
    ? cleanSummary
    : `${cleanName}: ${cleanSummary}`;
  return combined.length > 88 ? `${combined.slice(0, 87)}…` : combined;
}

// formatElapsed formats a bounded elapsed duration in seconds (1s..23h 59m).
// Returns empty string for sub-second or stale (>= 24h) timestamps.
export function formatElapsed(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 1 || seconds >= 86_400) return "";
  const whole = Math.floor(seconds);
  if (whole < 60) return `${whole}s`;
  const minutes = Math.floor(whole / 60);
  const remSeconds = whole % 60;
  if (minutes < 60) {
    return remSeconds > 0 ? `${minutes}m ${remSeconds}s` : `${minutes}m`;
  }
  const hours = Math.floor(minutes / 60);
  const remMinutes = minutes % 60;
  return remMinutes > 0 ? `${hours}h ${remMinutes}m` : `${hours}h`;
}
