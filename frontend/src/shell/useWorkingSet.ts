import { useQuery } from "@tanstack/react-query";
import { useMemo } from "react";

import type { Capsule, ChildRollup, Run, Thread } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import {
  capsuleSessions,
  describeCapsule,
  type CapsuleActivity,
  type CapsuleSession,
} from "./capsuleActivity";
import { pinnedThread } from "./pins";

export type WorkingSetItem = {
  capsule: Capsule;
  runs: Run[];
  threads: Thread[];
  activity: CapsuleActivity;
  sessions: CapsuleSession[];
  rollup?: ChildRollup;
  /** The current Thread when the operator pinned it (ADR 0059). */
  pinned?: Thread;
};

export function useWorkingSet() {
  // Projects can be created elsewhere (the CLI, another tab), so the list
  // refreshes on a light cadence. Combined with GET /board?expand=attention,
  // the sidebar needs one project request and one request per board page.
  const projects = useQuery({ ...queries.projects(), refetchInterval: 10_000 });
  const projectItems = useMemo(() => projects.data?.items ?? [], [projects.data]);
  const board = useQuery(queries.board("attention"));

  const items = useMemo<WorkingSetItem[]>(() => {
    const seen = new Set<string>();
    const derived: WorkingSetItem[] = [];
    for (const item of board.data?.items ?? []) {
      const capsule = item.capsule;
      if (capsule.state === "Deleted" || seen.has(capsule.id)) continue;
      seen.add(capsule.id);
      const runs = item.currentRun ? [item.currentRun] : [];
      const threads = item.thread ? [item.thread] : [];
      derived.push({
        capsule,
        runs,
        threads,
        activity: describeCapsule(capsule, runs, threads),
        sessions: capsuleSessions(capsule, runs, threads),
        rollup: item.childRollup,
        pinned: pinnedThread({ capsule, threads }),
      });
    }
    return derived;
  }, [board.data]);

  const ready = !projects.isPending && !board.isPending;
  return { projects, projectItems, items, ready, sessionsReady: ready };
}

// Subagent Capsules render under their lead so a coordinated tree reads as one
// unit. A subagent whose lead is not visible stays top-level, never hidden.
export function nestSubagents(items: WorkingSetItem[]) {
  const leadCapsule = new Map<string, string>();
  for (const item of items) {
    for (const thread of item.threads) leadCapsule.set(thread.id, item.capsule.id);
  }
  const subagents = new Map<string, WorkingSetItem[]>();
  const roots: WorkingSetItem[] = [];
  for (const item of items) {
    const lead = item.capsule.role === "sub" && item.capsule.leadThreadId
      ? leadCapsule.get(item.capsule.leadThreadId)
      : undefined;
    if (lead && lead !== item.capsule.id) {
      subagents.set(lead, [...(subagents.get(lead) ?? []), item]);
    } else {
      roots.push(item);
    }
  }
  return roots.map((item) => ({ item, subagents: subagents.get(item.capsule.id) ?? [] }));
}
