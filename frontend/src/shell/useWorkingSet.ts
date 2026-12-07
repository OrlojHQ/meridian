import { useQueries, useQuery } from "@tanstack/react-query";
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
  // the entire sidebar working set stays current in 2 requests instead of
  // 1 + P + 2M per-project/per-capsule polls.
  const projects = useQuery({ ...queries.projects(), refetchInterval: 10_000 });
  const projectItems = useMemo(() => projects.data?.items ?? [], [projects.data]);
  const board = useQuery(queries.board("attention"));
  const truncated = board.data?.truncated === true;

  // Fallback per-project/per-capsule fetches only run if /board truncated at
  // the 500-capsule cap.
  const capabilities = useQuery({
    ...queries.capabilities(),
    enabled: truncated,
  });
  const capsuleResults = useQueries({
    queries: truncated ? projectItems.map((project) => queries.mainCapsules(project.id)) : [],
  });
  const fallbackCapsules = useMemo(() => {
    if (!truncated) return [];
    const surfaced = (board.data?.items ?? [])
      .filter((item) => item.capsule.role === "sub")
      .map((item) => item.capsule);
    const seen = new Set<string>();
    return [...capsuleResults.flatMap((result) => result.data?.items ?? []), ...surfaced].filter(
      (capsule) => {
        if (capsule.state === "Deleted" || seen.has(capsule.id)) return false;
        seen.add(capsule.id);
        return true;
      },
    );
  }, [truncated, capsuleResults, board.data]);
  const rollups = useMemo(
    () =>
      new Map(
        (board.data?.items ?? []).flatMap((item) =>
          item.childRollup ? [[item.capsule.id, item.childRollup] as const] : [],
        ),
      ),
    [board.data],
  );
  const runResults = useQueries({
    queries: fallbackCapsules.map((capsule) => ({
      ...queries.runs(capsule.id),
      refetchInterval: 5_000,
    })),
  });
  const threadResults = useQueries({
    queries: fallbackCapsules.map((capsule) => ({
      ...queries.threads(capsule.id),
      enabled: capabilities.data?.structured === true,
      refetchInterval: 5_000,
    })),
  });

  const items = useMemo<WorkingSetItem[]>(() => {
    if (truncated) {
      return fallbackCapsules.map((capsule, index) => {
        const runs = runResults[index]?.data?.items ?? [];
        const threads = threadResults[index]?.data?.items ?? [];
        return {
          capsule,
          runs,
          threads,
          activity: describeCapsule(capsule, runs, threads),
          sessions: capsuleSessions(capsule, runs, threads),
          rollup: rollups.get(capsule.id),
          pinned: pinnedThread({ capsule, threads }),
        };
      });
    }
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
  }, [truncated, fallbackCapsules, runResults, threadResults, rollups, board.data]);

  const ready = truncated
    ? !projects.isPending &&
      !board.isPending &&
      !capabilities.isPending &&
      capsuleResults.every((result) => !result.isPending) &&
      runResults.every((result) => !result.isPending) &&
      threadResults.every((result) => !result.isPending)
    : !projects.isPending && !board.isPending;

  const sessionsReady = truncated
    ? !projects.isPending &&
      !capabilities.isPending &&
      capsuleResults.every((result) => !result.isPending) &&
      runResults.every((result) => !result.isPending) &&
      (capabilities.data?.structured !== true ||
        threadResults.every((result) => !result.isPending))
    : !projects.isPending && !board.isPending;

  return { projects, projectItems, capsuleResults, items, ready, sessionsReady };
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
