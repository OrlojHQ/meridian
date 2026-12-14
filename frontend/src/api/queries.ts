import { QueryClient, queryOptions } from "@tanstack/react-query";

import { MeridianAPIError, api, type BoardExpand } from "./client";

const retry = (failureCount: number, error: Error) =>
  failureCount < 2 &&
  (!(error instanceof MeridianAPIError) ||
    error.status === undefined ||
    error.status >= 500);

// Every request goes to the Meridian gateway, usually on loopback, so the
// browser's internet reachability says nothing about whether it will succeed.
// The default "online" network mode pauses queries and mutations after an
// `offline` event; a paused send leaves the composer disabled and the cached
// page looks live. Always run requests and let a real failure surface instead.
export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      networkMode: "always",
      retry,
      staleTime: 10_000,
      refetchOnReconnect: true,
      refetchOnWindowFocus: true,
    },
    mutations: { networkMode: "always", retry: false },
  },
});

export const queries = {
  mcpServers: () =>
    queryOptions({
      queryKey: ["mcp-servers"],
      queryFn: ({ signal }) => api.mcpServers(signal),
    }),
  projectMcpServers: (projectId: string) =>
    queryOptions({
      queryKey: ["project-mcp-servers", projectId],
      queryFn: ({ signal }) => api.projectMcpServers(projectId, signal),
      enabled: Boolean(projectId),
    }),
  authenticationMode: () =>
    queryOptions({
      queryKey: ["authentication-mode"],
      queryFn: ({ signal }) => api.authenticationMode(signal),
      staleTime: 30_000,
    }),
  currentMember: () =>
    queryOptions({
      queryKey: ["current-member"],
      queryFn: ({ signal }) => api.currentMember(signal),
    }),
  members: () =>
    queryOptions({
      queryKey: ["members"],
      queryFn: ({ signal }) => api.members(signal),
    }),
  personalAccessTokens: () =>
    queryOptions({
      queryKey: ["personal-access-tokens"],
      queryFn: ({ signal }) => api.personalAccessTokens(signal),
    }),
  sessions: () =>
    queryOptions({
      queryKey: ["sessions"],
      queryFn: ({ signal }) => api.sessions(signal),
    }),
  capabilities: () =>
    queryOptions({
      queryKey: ["capabilities"],
      queryFn: ({ signal }) => api.capabilities(signal),
      staleTime: 30_000,
    }),
  previewPorts: (capsuleId: string) =>
    queryOptions({
      queryKey: ["preview-ports", capsuleId],
      queryFn: ({ signal }) => api.previewPorts(capsuleId, signal),
      enabled: Boolean(capsuleId),
      refetchInterval: 5_000,
    }),
  projects: () =>
    queryOptions({
      queryKey: ["projects"],
      queryFn: ({ signal }) => api.projects(signal),
    }),
  capsules: (projectId: string) =>
    queryOptions({
      queryKey: ["capsules", projectId],
      queryFn: ({ signal }) => api.capsules(projectId, signal),
      enabled: Boolean(projectId),
      refetchInterval: 5_000,
    }),
  mainCapsules: (projectId: string) =>
    queryOptions({
      queryKey: ["capsules", projectId, "main"],
      queryFn: ({ signal }) => api.capsules(projectId, signal, "main"),
      enabled: Boolean(projectId),
      refetchInterval: 5_000,
    }),
  capsule: (capsuleId: string) =>
    queryOptions({
      queryKey: ["capsule", capsuleId],
      queryFn: ({ signal }) => api.capsule(capsuleId, signal),
      enabled: Boolean(capsuleId),
      refetchInterval: (query) => {
        const data = query.state.data;
        if (!data) return 3_000;
        if (data.state === "Creating" || data.state === "Preparing" || data.state === "Deleting") {
          return 1_000;
        }
        if (data.state === "Sealed" || data.state === "Deleted") {
          return false;
        }
        if (data.maintenance) {
          return 3_000;
        }
        if (data.state === "Paused") {
          return data.desiredState !== "Paused" ? 2_000 : 30_000;
        }
        if (data.state === "Failed") {
          return data.desiredState === "Deleted" ? 2_000 : false;
        }
        if (data.desiredState !== data.state) {
          return 3_000;
        }
        return 15_000;
      },
    }),
  runs: (capsuleId: string) =>
    queryOptions({
      queryKey: ["runs", capsuleId],
      queryFn: ({ signal }) => api.runs(capsuleId, signal),
      enabled: Boolean(capsuleId),
      refetchInterval: 3_000,
    }),
  run: (runId: string) =>
    queryOptions({
      queryKey: ["run", runId],
      queryFn: ({ signal }) => api.run(runId, signal),
      enabled: Boolean(runId),
      refetchInterval: (query) => {
        const state = query.state.data?.state;
        if (state === "Succeeded" || state === "Failed" || state === "Cancelled") {
          return false;
        }
        return 2_000;
      },
    }),
  harnessProfiles: (capsuleId: string) =>
    queryOptions({
      queryKey: ["harness-profiles", capsuleId],
      queryFn: ({ signal }) => api.harnessProfiles(capsuleId, signal),
      enabled: Boolean(capsuleId),
      staleTime: 60_000,
      refetchOnWindowFocus: false,
    }),
  threads: (capsuleId: string) =>
    queryOptions({
      queryKey: ["threads", capsuleId],
      queryFn: ({ signal }) => api.threads(capsuleId, signal),
      enabled: Boolean(capsuleId),
      refetchInterval: 3_000,
    }),
  thread: (threadId: string) =>
    queryOptions({
      queryKey: ["thread", threadId],
      queryFn: ({ signal }) => api.thread(threadId, signal),
      enabled: Boolean(threadId),
      refetchInterval: (query) => {
        const data = query.state.data;
        if (!data) return 3_000;
        if (data.state === "archived" || data.state === "deleted") {
          return false;
        }
        if (data.state === "paused") {
          return 15_000;
        }
        if (
          data.turn === "working" ||
          data.awaiting ||
          data.currentRunState === "Queued" ||
          data.currentRunState === "Starting" ||
          data.currentRunState === "Running" ||
          data.currentRunState === "Cancelling"
        ) {
          return 3_000;
        }
        return 15_000;
      },
    }),
  board: (expand: BoardExpand = "attention") =>
    queryOptions({
      queryKey: ["board", expand],
      queryFn: ({ signal }) => api.board(expand, signal),
      refetchInterval: 3_000,
    }),
  threadLinks: (threadId: string) =>
    queryOptions({
      queryKey: ["thread-links", threadId],
      queryFn: ({ signal }) => api.threadLinks(threadId, signal),
      enabled: Boolean(threadId),
      refetchInterval: 3_000,
    }),
  coordinationGrant: (grantId: string) =>
    queryOptions({
      queryKey: ["coordination-grant", grantId],
      queryFn: ({ signal }) => api.coordinationGrant(grantId, signal),
      enabled: Boolean(grantId),
      refetchInterval: 5_000,
    }),
  reportedModels: (projectId: string, harness: string) =>
    queryOptions({
      queryKey: ["reported-models", projectId, harness],
      queryFn: ({ signal }) => api.reportedModels(projectId, harness, signal),
      enabled: Boolean(projectId && harness),
      staleTime: 60_000,
      refetchOnWindowFocus: false,
    }),
  coordinationRequests: () =>
    queryOptions({
      queryKey: ["coordination-requests", "pending_approval"],
      queryFn: ({ signal }) => api.coordinationRequests(signal),
      refetchInterval: 3_000,
    }),
  threadBlocks: (threadId: string) =>
    queryOptions({
      queryKey: ["thread-blocks", threadId],
      queryFn: ({ signal }) => api.threadBlocks(threadId, 0, signal),
      enabled: Boolean(threadId),
      staleTime: 0,
      refetchOnMount: "always",
      refetchOnWindowFocus: false,
      refetchOnReconnect: false,
      refetchInterval: false,
    }),
  // Seed the inspector once. Its follower owns forward replay and reconnects;
  // a periodic tail refetch could skip events between snapshots.
  events: (runId: string, tail: number) =>
    queryOptions({
      queryKey: ["run-events", runId, tail],
      queryFn: ({ signal }) => api.events(runId, 0, signal, tail),
      enabled: Boolean(runId),
      gcTime: 0,
      staleTime: Infinity,
      refetchOnWindowFocus: false,
      refetchOnReconnect: false,
    }),
  gitStatus: (capsuleId: string) =>
    queryOptions({
      queryKey: ["git-status", capsuleId],
      queryFn: ({ signal }) => api.gitStatus(capsuleId, signal),
      enabled: Boolean(capsuleId),
    }),
  gitDiff: (capsuleId: string) =>
    queryOptions({
      queryKey: ["git-diff", capsuleId],
      queryFn: ({ signal }) => api.gitDiff(capsuleId, signal),
      enabled: Boolean(capsuleId),
    }),
  // Reading the workspace counts as Capsule activity, so listings and file
  // content refresh only when the operator asks, never on focus or reconnect.
  workspaceFiles: (capsuleId: string, path = "") =>
    queryOptions({
      queryKey: ["workspace-files", capsuleId, path],
      queryFn: ({ signal }) => api.workspaceFiles(capsuleId, path, signal),
      enabled: Boolean(capsuleId),
      staleTime: Infinity,
      refetchOnWindowFocus: false,
      refetchOnReconnect: false,
    }),
  workspaceFile: (capsuleId: string, path: string) =>
    queryOptions({
      queryKey: ["workspace-file", capsuleId, path],
      queryFn: ({ signal }) => api.workspaceFile(capsuleId, path, signal),
      enabled: Boolean(capsuleId && path),
      staleTime: Infinity,
      refetchOnWindowFocus: false,
      refetchOnReconnect: false,
    }),
  deliveryInspection: (capsuleId: string) =>
    queryOptions({
      queryKey: ["delivery-inspection", capsuleId],
      queryFn: ({ signal }) => api.deliveryInspection(capsuleId, signal),
      enabled: Boolean(capsuleId),
    }),
  delivery: (deliveryId: string) =>
    queryOptions({
      queryKey: ["delivery", deliveryId],
      queryFn: ({ signal }) => api.delivery(deliveryId, signal),
      enabled: Boolean(deliveryId),
      refetchInterval: 3_000,
    }),
  deliveries: (capsuleId: string) =>
    queryOptions({
      queryKey: ["deliveries", capsuleId],
      queryFn: ({ signal }) => api.deliveries(capsuleId, signal),
      enabled: Boolean(capsuleId),
      refetchInterval: 3_000,
    }),
  moments: (capsuleId: string) =>
    queryOptions({
      queryKey: ["moments", capsuleId],
      queryFn: ({ signal }) => api.moments(capsuleId, signal),
      enabled: Boolean(capsuleId),
    }),
  moment: (momentId: string) =>
    queryOptions({
      queryKey: ["moment", momentId],
      queryFn: ({ signal }) => api.moment(momentId, signal),
      enabled: Boolean(momentId),
      staleTime: Infinity,
    }),
  // Notes (ADR 0060). Lists are content-free; note and proposal content is
  // read on demand, never polled, and dropped from the cache when unused.
  projectNotes: (projectId: string) =>
    queryOptions({
      queryKey: ["project-notes", projectId],
      queryFn: ({ signal }) => api.projectNotes(projectId, signal),
      enabled: Boolean(projectId),
      refetchInterval: 15_000,
    }),
  projectNoteProposals: (projectId: string) =>
    queryOptions({
      queryKey: ["note-proposals", "project", projectId],
      queryFn: ({ signal }) => api.projectNoteProposals(projectId, true, signal),
      enabled: Boolean(projectId),
      refetchInterval: 15_000,
    }),
  pendingNoteProposals: () =>
    queryOptions({
      queryKey: ["note-proposals", "pending"],
      queryFn: ({ signal }) => api.pendingNoteProposals(signal),
      refetchInterval: 15_000,
    }),
  noteProposal: (proposalId: string) =>
    queryOptions({
      queryKey: ["note-proposal", proposalId],
      queryFn: ({ signal }) => api.noteProposal(proposalId, signal),
      enabled: Boolean(proposalId),
      gcTime: 0,
      refetchOnWindowFocus: false,
    }),
  workingNotes: (grantId: string) =>
    queryOptions({
      queryKey: ["working-notes", grantId],
      queryFn: ({ signal }) => api.workingNotes(grantId, signal),
      enabled: Boolean(grantId),
      refetchInterval: 10_000,
    }),
  threadNotes: (threadId: string) =>
    queryOptions({
      queryKey: ["thread-notes", threadId],
      queryFn: ({ signal }) => api.threadNotes(threadId, signal),
      enabled: Boolean(threadId),
    }),
  workQueue: (threadId: string) =>
    queryOptions({
      queryKey: ["work-queue", threadId],
      queryFn: ({ signal }) => api.workQueue(threadId, signal),
      enabled: Boolean(threadId),
      refetchInterval: 5_000,
    }),
  timeline: (timelineId: string) =>
    queryOptions({
      queryKey: ["timeline", timelineId],
      queryFn: ({ signal }) => api.timeline(timelineId, signal),
      enabled: Boolean(timelineId),
      staleTime: 10_000,
    }),
  githubApps: () =>
    queryOptions({
      queryKey: ["github-apps"],
      queryFn: ({ signal }) => api.githubApps(signal),
      staleTime: 15_000,
    }),
  githubAppAccess: (projectId: string) =>
    queryOptions({
      queryKey: ["github-app-access", projectId],
      queryFn: ({ signal }) => api.githubAppAccess(projectId, signal),
      enabled: Boolean(projectId),
      staleTime: 15_000,
    }),
  projectServices: (projectId: string) =>
    queryOptions({
      queryKey: ["project-services", projectId],
      queryFn: ({ signal }) => api.projectServices(projectId, signal),
      enabled: Boolean(projectId),
    }),
  capsuleServices: (capsuleId: string) =>
    queryOptions({
      queryKey: ["capsule-services", capsuleId],
      queryFn: ({ signal }) => api.capsuleServices(capsuleId, signal),
      enabled: Boolean(capsuleId),
      refetchInterval: 5_000,
    }),
  projectScreen: (projectId: string) =>
    queryOptions({
      queryKey: ["project-screen", projectId],
      queryFn: ({ signal }) => api.projectScreen(projectId, signal),
      enabled: Boolean(projectId),
    }),
  capsuleScreen: (capsuleId: string) =>
    queryOptions({
      queryKey: ["capsule-screen", capsuleId],
      queryFn: ({ signal }) => api.capsuleScreen(capsuleId, signal),
      enabled: Boolean(capsuleId),
      // Poll closely only while a screen is up; an asleep screen changes
      // only when someone (or the agent) starts it.
      refetchInterval: (query) => {
        const state = query.state.data?.state;
        return state === "active" || state === "starting" ? 3_000 : 15_000;
      },
    }),
  capsuleMedia: (capsuleId: string, live = false) =>
    queryOptions({
      queryKey: ["capsule-media", capsuleId],
      queryFn: ({ signal }) => api.capsuleMedia(capsuleId, signal),
      enabled: Boolean(capsuleId),
      // Only a gallery beside a live screen polls for new captures.
      refetchInterval: live ? 10_000 : false,
    }),
};
