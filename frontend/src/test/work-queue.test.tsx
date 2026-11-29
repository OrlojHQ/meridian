import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { Capabilities, Capsule, WorkQueue } from "../api/generated/types.gen";
import { WorkQueuePane } from "../components/WorkQueuePane";
import { WorkspaceContext } from "../shell/WorkspaceContext";

const capsule: Capsule = {
  id: "capsule-lead",
  projectId: "project-1",
  timelineId: "timeline-1",
  name: "Meridian lead",
  harness: "claude",
  state: "Ready",
  desiredState: "Ready",
  restoreComplete: true,
  createdAt: "2026-11-28T00:00:00Z",
  updatedAt: "2026-11-28T00:01:00Z",
  resourceVersion: 1,
};

const capabilities: Capabilities = {
  providerVersion: "docker/v1",
  isolation: "container",
  attach: true,
  run: true,
  structured: true,
  git: true,
  pause: true,
  snapshot: false,
  clone: false,
  preview: false,
  browse: true,
  delivery: true,
  resourceMetrics: false,
};

const sampleQueue: WorkQueue = {
  grantId: "grant-1",
  threadId: "thread-lead",
  projectId: "project-1",
  maxConcurrent: 2,
  effectiveMaxConcurrent: 2,
  failurePauseThreshold: 2,
  paused: false,
  consecutiveFailures: 0,
  summary: { total: 3, queued: 1, inProgress: 0, prOpen: 1, done: 0, failed: 1, skipped: 0 },
  resourceVersion: 4,
  items: [
    {
      id: "item-1",
      grantId: "grant-1",
      position: 0,
      title: "PR 1: schema migration",
      prompt: "Add work_queues migration",
      state: "pr_open",
      createdBy: "lead",
      pullNumber: 42,
      pullUrl: "https://github.com/OrlojHQ/meridian/pull/42",
      resourceVersion: 2,
      createdAt: "2026-11-28T00:00:00Z",
      updatedAt: "2026-11-28T00:05:00Z",
    },
    {
      id: "item-2",
      grantId: "grant-1",
      position: 1,
      title: "PR 2: HTTP handlers",
      prompt: "Wire REST endpoints",
      afterItemId: "item-1",
      state: "queued",
      createdBy: "operator",
      resourceVersion: 1,
      createdAt: "2026-11-28T00:01:00Z",
      updatedAt: "2026-11-28T00:01:00Z",
    },
    {
      id: "item-3",
      grantId: "grant-1",
      position: 2,
      title: "PR 3: flaky migration test",
      prompt: "Investigate timeout",
      state: "failed",
      createdBy: "operator",
      failureReason: "pr_closed",
      resourceVersion: 3,
      createdAt: "2026-11-28T00:02:00Z",
      updatedAt: "2026-11-28T00:06:00Z",
    },
  ],
};

function renderWithQuery(node: React.ReactNode) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>{node}</MemoryRouter>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("Work queue drawer", () => {
  it("shows the Queue tab in WorkspaceContext only for lead threads", async () => {
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "gitDiff").mockResolvedValue({ content: "", truncated: false });
    vi.spyOn(api, "workQueue").mockResolvedValue(sampleQueue);

    const { unmount } = renderWithQuery(
      <WorkspaceContext
        capsuleId={capsule.id}
        pathname={`/ui/capsules/${capsule.id}`}
        capabilities={capabilities}
      />,
    );
    await screen.findByRole("tab", { name: "Changes" });
    expect(screen.queryByRole("tab", { name: "Queue" })).toBeNull();
    unmount();

    renderWithQuery(
      <WorkspaceContext
        capsuleId={capsule.id}
        pathname={`/ui/capsules/${capsule.id}`}
        capabilities={capabilities}
        leadThreadId="thread-lead"
        initialTab="queue"
      />,
    );
    expect(await screen.findByRole("tab", { name: "Queue" })).toHaveAttribute("aria-selected", "true");
    expect(await screen.findByText("PR 1: schema migration")).toBeInTheDocument();
  });

  it("adds a task, pauses the queue, and retries a failed item", async () => {
    const user = userEvent.setup();
    vi.spyOn(api, "workQueue").mockResolvedValue(sampleQueue);
    const addSpy = vi.spyOn(api, "addWorkQueueItem").mockResolvedValue({
      ...sampleQueue.items[1],
      id: "item-4",
      position: 3,
      title: "PR 4: docs",
      prompt: "Update docs",
      afterItemId: "item-2",
    });
    const updateQueueSpy = vi.spyOn(api, "updateWorkQueue").mockResolvedValue({
      ...sampleQueue,
      paused: true,
      pauseReason: "operator",
      resourceVersion: 5,
    });
    const updateItemSpy = vi.spyOn(api, "updateWorkQueueItem").mockResolvedValue({
      ...sampleQueue.items[2],
      state: "queued",
      failureReason: undefined,
      resourceVersion: 4,
    });

    renderWithQuery(<WorkQueuePane threadId="thread-lead" />);
    expect(await screen.findByText("0 of 3 done · 1 PR open · 1 queued · 1 failed")).toBeInTheDocument();
    expect(screen.getByText("After #1 PR 1: schema migration")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "PR #42" })).toHaveAttribute(
      "href",
      "https://github.com/OrlojHQ/meridian/pull/42",
    );

    await user.click(screen.getByRole("button", { name: /add task/i }));
    await user.type(screen.getByLabelText("Title"), "PR 4: docs");
    await user.type(screen.getByLabelText("Prompt"), "Update docs");
    await user.selectOptions(screen.getByLabelText("After (optional)"), "item-2");
    await user.click(screen.getByRole("button", { name: "Add to queue" }));

    await waitFor(() =>
      expect(addSpy).toHaveBeenCalledWith("thread-lead", {
        title: "PR 4: docs",
        prompt: "Update docs",
        afterItemId: "item-2",
      }),
    );

    await user.click(screen.getByRole("button", { name: "Pause" }));
    await waitFor(() =>
      expect(updateQueueSpy).toHaveBeenCalledWith("thread-lead", {
        paused: true,
        expectedResourceVersion: 4,
      }),
    );

    await user.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() =>
      expect(updateItemSpy).toHaveBeenCalledWith("thread-lead", "item-3", {
        state: "queued",
        expectedResourceVersion: 3,
      }),
    );
  });
});
