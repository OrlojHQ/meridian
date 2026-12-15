import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { MemoryRouter, Navigate, Route, Routes } from "react-router-dom";

import { CapsuleDetail } from "../App";
import { MeridianAPIError, api } from "../api/client";
import type { Capsule, ProfileDiagnostic, Thread } from "../api/generated/types.gen";
import * as threadEvents from "../api/threadEvents";

const project = {
  id: "project-1",
  name: "Project",
  createdAt: "2026-08-23T00:00:00Z",
  updatedAt: "2026-08-23T00:00:00Z",
  resourceVersion: 1,
};

const capsule: Capsule = {
  id: "capsule-1",
  projectId: project.id,
  timelineId: "timeline-1",
  name: "thread-ad942540f1e7",
  state: "Ready",
  desiredState: "Ready",
  restoreComplete: true,
  createdAt: "2026-08-23T00:00:00Z",
  updatedAt: "2026-08-23T00:00:00Z",
  resourceVersion: 2,
  harness: "opencode",
};

const thread: Thread = {
  id: "thread-1",
  capsuleId: capsule.id,
  state: "active",
  harness: "opencode",
  currentRunState: "Running",
  turn: "working",
  protocol: "meridian.adapter.v1",
  structuredSupported: true,
  encryptedAtRest: true,
  messageCount: 1,
  encryptedBytes: 40,
  createdAt: "2026-08-23T00:00:00Z",
  updatedAt: "2026-08-23T00:01:00Z",
  resourceVersion: 3,
};

const behind: ProfileDiagnostic = {
  capsuleId: capsule.id,
  nothingPinned: false,
  matchesProfile: false,
  harnesses: [],
  commitAuthor: { source: "none", name: "", email: "", profileName: "", profileEmail: "" },
};

const capabilities = {
  providerVersion: "docker/v1",
  isolation: "container" as const,
  attach: false,
  run: true,
  structured: true,
  git: true,
  pause: true,
  snapshot: false,
  clone: false,
  browse: false,
  delivery: true,
  preview: false,
  resourceMetrics: false,
};

function show(session = "thread-1") {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return {
    client,
    ...render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={[`/ui/capsules/capsule-1?session=${session}`]}>
          <Routes>
            <Route path="/ui/capsules/:capsuleId" element={<CapsuleDetail />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    ),
  };
}

const savedAt = "2026-11-10T09:00:00Z";
const pin = {
  setupId: "setup-1",
  setupName: "Saved setup",
  revision: "rev-1",
  savedAt,
};

function profile(partial: Partial<ProfileDiagnostic> & Pick<ProfileDiagnostic, "matchesProfile">): ProfileDiagnostic {
  return {
    ...behind,
    harnesses: [],
    commitAuthor: {
      source: "capsule",
      name: "Ada Lovelace",
      email: "ada@example.com",
      profileName: "Ada Lovelace",
      profileEmail: "ada@example.com",
    },
    ...partial,
  };
}

function harness(partial: Partial<ProfileDiagnostic["harnesses"][number]>) {
  return {
    harness: capsule.harness ?? "saved",
    pinned: pin,
    current: pin,
    projectOverride: "",
    filesAdded: [],
    filesRemoved: [],
    hasReport: true,
    exclusions: [],
    warnings: [],
    connection: { granted: false, revoked: false, needsSignIn: false },
    ...partial,
  };
}

function ready(options?: {
  name?: string;
  turn?: Thread["turn"];
  awaiting?: Thread["awaiting"];
  runState?: Thread["currentRunState"];
  delivery?: boolean;
  dirty?: boolean;
  branch?: string;
  aheadCount?: number;
  unpushedCount?: number;
  hasDeliverableChanges?: boolean;
  pullRequest?: boolean;
  checks?: Capsule["checks"];
  matches?: boolean;
  diagnostic?: ProfileDiagnostic;
}) {
  vi.spyOn(api, "capsule").mockResolvedValue({
    ...capsule,
    name: options?.name ?? capsule.name,
    checks: options?.checks,
  });
  vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
  vi.spyOn(api, "threads").mockResolvedValue({
    items: [{
      ...thread,
      turn: options?.turn ?? "idle",
      awaiting: options?.awaiting,
      currentRunState: options?.runState ?? (options?.turn === "working" ? "Running" : "Succeeded"),
    }],
  });
  vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
  vi.spyOn(api, "harnessProfiles").mockResolvedValue({
    items: [{ name: "opencode-structured", structured: true, pty: false }],
  });
  vi.spyOn(api, "capabilities").mockResolvedValue({
    ...capabilities,
    delivery: options?.delivery ?? true,
    git: options?.delivery ?? true,
  });
  vi.spyOn(api, "threadBlocks").mockResolvedValue({
    items: [{
      id: "block-1",
      messageId: "message-1",
      messageSequence: 1,
      sequence: 1,
      role: "user",
      messageKind: "prompt",
      kind: "text",
      content: "Fix the header so the title can be read.",
      createdAt: capsule.createdAt,
    }],
    nextCursor: 1,
    more: false,
  });
  const dirty = options?.dirty ?? true;
  const aheadCount = options?.aheadCount ?? 0;
  const unpushedCount = options?.unpushedCount ?? 0;
  vi.spyOn(api, "deliveryInspection").mockResolvedValue({
    capsuleResourceVersion: capsule.resourceVersion,
    head: "a".repeat(40),
    tree: "b".repeat(40),
    branch: options?.branch ?? "feature/header",
    defaultBranch: "main",
    dirty,
    aheadCount,
    unpushedCount,
    hasDeliverableChanges: options?.hasDeliverableChanges ?? (dirty || aheadCount > 0),
  });
  vi.spyOn(api, "gitDiff").mockResolvedValue({ content: "", truncated: false });
  vi.spyOn(api, "deliveries").mockResolvedValue({
    items: options?.pullRequest
      ? [{
          id: "delivery-1",
          capsuleId: capsule.id,
          projectId: project.id,
          state: "succeeded",
          action: "open_pull_request",
          proposedBy: "operator",
          approved: true,
          remoteBranch: "feature/header",
          destinationRef: "refs/heads/feature/header",
          resultPullRequestUrl: "https://github.com/OrlojHQ/meridian/pull/18",
          resultPullRequestNumber: 18,
          createdAt: capsule.createdAt,
          updatedAt: capsule.updatedAt,
          resourceVersion: 4,
        }]
      : [],
  });
  vi.spyOn(api, "capsuleProfileDiagnostic").mockResolvedValue(
    options?.diagnostic ?? {
      ...behind,
      matchesProfile: options?.matches ?? false,
    },
  );
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

function showNewLaunch() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <Routes>
          <Route path="/" element={<Navigate to="/ui/capsules/capsule-1?session=thread-1"
            state={{ launch: { id: capsule.id, harness: thread.harness } }} />} />
          <Route path="/ui/capsules/:capsuleId" element={<CapsuleDetail />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return client;
}

describe("Capsule header", () => {
  it("can send once from a confirmed launch before the session list, detail and replay catch up", async () => {
    ready({ matches: true });
    const owner = { ...capsule, harness: undefined };
    const empty = { ...thread, messageCount: 0, turn: "idle" as const };
    const sent = { ...thread, resourceVersion: thread.resourceVersion + 1 };
    vi.mocked(api.capsule).mockResolvedValue(owner);
    vi.mocked(api.threads).mockResolvedValueOnce({ items: [] }).mockResolvedValue({ items: [sent] });
    let release!: () => void;
    const pending = new Promise<void>((resolve) => { release = resolve; });
    vi.mocked(api.threadBlocks).mockReturnValue(pending.then(() => ({ items: [], nextCursor: 0, more: false })));
    vi.spyOn(api, "thread").mockReturnValue(pending.then(() => empty));
    const board = vi.spyOn(api, "board");
    const follow = vi.spyOn(threadEvents, "followThreadBlocks").mockResolvedValue(undefined);
    const send = vi.spyOn(api, "sendThreadMessage").mockResolvedValue({ thread: sent });
    const client = showNewLaunch();
    await screen.findByRole("heading", { name: "Capsule ready" });
    const updateBoard = (value: Thread) => act(async () => {
      client.setQueryData(["board", "attention"], { items: [{ capsule: owner, thread: value }] });
    });
    await updateBoard({ ...empty, capsuleId: "other" });
    expect(api.thread).not.toHaveBeenCalled();
    expect(api.threadBlocks).not.toHaveBeenCalled();
    expect(screen.queryByLabelText("Message")).toBeNull();
    await updateBoard(empty);
    const field = await screen.findByRole("combobox", { name: "Message" });
    await userEvent.type(field, "First message{Enter}");
    await waitFor(() => expect(client.getQueryData(["thread", thread.id])).toEqual(sent));
    expect(send).toHaveBeenCalledExactlyOnceWith(thread.id, empty.resourceVersion, "First message");
    expect(board).not.toHaveBeenCalled();
    expect(follow).not.toHaveBeenCalled();
    expect(document.querySelector(".startup-hero")).toBeNull();
    await act(async () => release());
    await waitFor(() => expect(follow).toHaveBeenCalledTimes(1));
    expect(client.getQueryData(["thread", thread.id])).toEqual(sent);
    expect(screen.getByLabelText("Message")).toBe(field);
    expect(screen.getByText("First message")).toBeInTheDocument();
  });

  it.each([false, true])("dismisses Ready without moving the composer or restarting on Thread arrival (late: %s)", async (late) => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    ready({ matches: true });
    const empty = { ...thread, messageCount: 0, turn: "idle" as const };
    vi.mocked(api.capsule).mockResolvedValue({ ...capsule, harness: undefined });
    vi.mocked(api.threads).mockResolvedValue({ items: [empty] });
    if (late) vi.mocked(api.threads).mockResolvedValueOnce({ items: [] });
    vi.mocked(api.threadBlocks).mockResolvedValue({ items: [], nextCursor: 0, more: false });
    vi.spyOn(api, "thread").mockResolvedValue(empty);
    vi.spyOn(threadEvents, "followThreadBlocks").mockResolvedValue(undefined);
    const client = showNewLaunch();
    await screen.findByRole("heading", { name: "Capsule ready" });
    if (late) {
      await act(() => vi.advanceTimersByTimeAsync(2_000));
      expect(screen.getByText("Loading Thread…")).toBeInTheDocument();
      expect(document.querySelector(".startup-hero, .skeleton")).toBeNull();
      client.setQueryData(["threads", capsule.id], { items: [empty] });
    }
    const field = await screen.findByRole("combobox", { name: "Message" });
    expect(Boolean(document.querySelector(".startup-hero"))).toBe(!late);
    field.focus();
    fireEvent.change(field, { target: { value: "Unsent draft" } });
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    expect(screen.getByText("No messages yet.")).toBeInTheDocument();
    expect(document.querySelector(".startup-hero")).toBeNull();
    expect(screen.getByRole("combobox", { name: "Message" })).toBe(field);
    expect(field).toHaveFocus();
    expect(field).toHaveValue("Unsent draft");
  });

  it("keeps startup mounted when the empty new Thread arrives ahead of its Ready snapshot", async () => {
    ready();
    vi.mocked(api.capsule).mockResolvedValue({
      ...capsule, harness: undefined, state: "Creating",
      startup: { phase: "connecting", phases: ["connecting"], updatedAt: capsule.updatedAt },
    });
    vi.mocked(api.threads).mockResolvedValue({ items: [{ ...thread, messageCount: 0, turn: "idle" }] });
    const client = showNewLaunch();
    expect(await screen.findByRole("heading", { name: "Connecting" })).toBeInTheDocument();
    await waitFor(() => expect(client.getQueryData(["threads", capsule.id])).toBeDefined());
    expect(document.querySelector(".session-panel > .startup-hero")).toBeInTheDocument();
    expect(screen.queryByRole("tablist", { name: "Sessions" })).toBeNull();
    expect(api.threadBlocks).not.toHaveBeenCalled();
  });

  it("identifies a failed Thread before its session is available", async () => {
    ready();
    vi.mocked(api.capsule).mockResolvedValue({
      ...capsule, state: "Failed", harness: undefined, failureCode: "image_not_found",
      failure: "The Capsule image was not found.",
    });
    vi.mocked(api.threads).mockResolvedValue({ items: [] });
    show();
    expect(await screen.findByText(/The Thread couldn’t start/)).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent("Build or load");
  });

  it.each([
    ["Meridian couldn't access octocat/hidden. It may be private.", true],
    ["Workspace preparation failed.", false],
  ] as const)("announces an uncoded failure once: %s", async (failure, access) => {
    ready();
    vi.mocked(api.capsule).mockResolvedValue({ ...capsule, state: "Failed", failure });
    vi.spyOn(api, "githubConnection").mockResolvedValue({ connected: false, deviceFlow: true });
    show();
    await screen.findByText(failure);
    expect(screen.getByRole("alert")).toHaveTextContent(failure);
    expect(Boolean(screen.queryByRole("button", { name: "Connect GitHub" }))).toBe(access);
  });

  it("titles the thread from the first message and shows attention without an idle pill", async () => {
    ready({ turn: "working", runState: "Running" });
    show();
    expect(await screen.findByRole("heading", { name: "Fix the header so the title can be read" })).toBeInTheDocument();
    expect(screen.queryByText("thread-ad942540f1e7")).not.toBeInTheDocument();
    expect(document.querySelector(".header-status")).toHaveTextContent("Working");
    expect(screen.getByText("feature/header")).toBeInTheDocument();
    expect(screen.queryByText(/idle/i)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Profile…" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Ship…" })).not.toBeInTheDocument();
  });

  it("saves an edited title as the Capsule name", async () => {
    ready({ turn: "idle" });
    const rename = vi.spyOn(api, "renameCapsule").mockResolvedValue({ ...capsule, name: "Header layout", resourceVersion: 3 });
    show();
    await userEvent.click(await screen.findByRole("button", { name: "Fix the header so the title can be read" }));
    const input = screen.getByLabelText("Thread title");
    await userEvent.clear(input);
    await userEvent.type(input, "Header layout");
    input.blur();
    await waitFor(() => expect(rename).toHaveBeenCalledWith(capsule.id, "Header layout", capsule.resourceVersion));
  });

  it("offers to update only when the profile differs, from the menu and the note", async () => {
    ready({ matches: false, delivery: false });
    const update = vi.spyOn(api, "updateCapsuleProfile").mockResolvedValue({ ...behind, matchesProfile: true });
    show();
    expect(await screen.findByRole("button", { name: "Update?" })).toBeInTheDocument();
    expect(screen.getByText("Your setup changed.")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Capsule actions" }));
    await userEvent.click(screen.getByRole("menuitem", { name: "Setup details" }));
    expect(await screen.findByRole("dialog", { name: "Setup details" })).toBeInTheDocument();
    expect(screen.getByText("This Capsule differs from your current profile:")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Update?" }));
    await waitFor(() => expect(update).toHaveBeenCalledWith(capsule.id));
  });

  it("hides the update note when the Capsule matches the profile", async () => {
    ready({ matches: true, delivery: false });
    show();
    await screen.findByRole("heading", { name: "Fix the header so the title can be read" });
    expect(screen.queryByText("Your setup changed.")).not.toBeInTheDocument();
  });

  it("hides the update note when pins match and the import report has warnings", async () => {
    ready({
      delivery: false,
      diagnostic: profile({
        matchesProfile: true,
        harnesses: [harness({ warnings: [{ path: "settings/local.json", reason: "Absolute path kept" }] })],
      }),
    });
    show();
    await screen.findByRole("heading", { name: "Fix the header so the title can be read" });
    expect(screen.queryByText("Your setup changed.")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Capsule actions" }));
    await userEvent.click(screen.getByRole("menuitem", { name: "Setup details" }));
    const dialog = await screen.findByRole("dialog", { name: "Setup details" });
    expect(dialog).toHaveTextContent("This Capsule matches your current profile; some files were kept with a warning when it was imported.");
    expect(dialog).toHaveTextContent("settings/local.json");
    expect(dialog).not.toHaveTextContent("This Capsule differs from your current profile:");
    expect(screen.queryByRole("button", { name: "Update this Capsule to my current profile" })).not.toBeInTheDocument();
  });

  it("shows the update note when a pinned revision differs", async () => {
    ready({
      delivery: false,
      diagnostic: profile({
        matchesProfile: false,
        harnesses: [harness({
          current: { ...pin, revision: "rev-2", savedAt: "2026-11-12T09:00:00Z" },
          warnings: [{ path: "settings/local.json", reason: "Absolute path kept" }],
        })],
      }),
    });
    show();
    expect(await screen.findByText("Your setup changed.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Update?" })).toBeInTheDocument();
  });

  it("shows the update note when the commit identity differs", async () => {
    ready({
      delivery: false,
      diagnostic: profile({
        matchesProfile: false,
        commitAuthor: {
          source: "capsule",
          name: "Ada Lovelace",
          email: "ada@example.com",
          profileName: "Ada King",
          profileEmail: "ada@example.com",
        },
      }),
    });
    show();
    expect(await screen.findByText("Your setup changed.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Update?" })).toBeInTheDocument();
  });

  it("hides Create PR when delivery is unsupported or there is nothing to send", async () => {
    ready({ delivery: false, dirty: false, branch: "main" });
    show();
    await screen.findByRole("heading", { name: "Fix the header so the title can be read" });
    expect(screen.queryByRole("button", { name: "Create PR" })).not.toBeInTheDocument();
  });

  it("hides Create PR on a clean checkout and on a branch with no commits", async () => {
    ready({
      dirty: false,
      branch: "master",
      aheadCount: 0,
      unpushedCount: 0,
      hasDeliverableChanges: false,
    });
    const { unmount } = show();
    await screen.findByRole("heading", { name: "Fix the header so the title can be read" });
    expect(screen.getByText("master")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Create PR" })).not.toBeInTheDocument();
    unmount();
    cleanup();
    vi.restoreAllMocks();
    ready({
      dirty: false,
      branch: "topic",
      aheadCount: 0,
      unpushedCount: 0,
      hasDeliverableChanges: false,
    });
    show();
    await screen.findByRole("heading", { name: "Fix the header so the title can be read" });
    expect(screen.queryByRole("button", { name: "Create PR" })).not.toBeInTheDocument();
  });

  it("shows Create PR for commits ahead or an untracked project file", async () => {
    ready({ dirty: false, branch: "topic", aheadCount: 2, unpushedCount: 2, hasDeliverableChanges: true });
    const { unmount } = show();
    expect(await screen.findByRole("button", { name: "Create PR" })).toBeInTheDocument();
    unmount();
    cleanup();
    vi.restoreAllMocks();
    ready({ dirty: true, branch: "master", aheadCount: 0, unpushedCount: 0, hasDeliverableChanges: true });
    show();
    expect(await screen.findByRole("button", { name: "Create PR" })).toBeInTheDocument();
  });

  it("keeps Push update only when commits or edits are not on the remote branch", async () => {
    ready({
      dirty: false,
      branch: "feature/header",
      aheadCount: 3,
      unpushedCount: 0,
      hasDeliverableChanges: true,
      pullRequest: true,
    });
    const { unmount } = show();
    expect(await screen.findByRole("link", { name: "PR #18" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Push update" })).not.toBeInTheDocument();
    unmount();
    cleanup();
    vi.restoreAllMocks();
    ready({
      dirty: false,
      branch: "feature/header",
      aheadCount: 4,
      unpushedCount: 1,
      hasDeliverableChanges: true,
      pullRequest: true,
    });
    show();
    expect(await screen.findByRole("button", { name: "Push update" })).toBeInTheDocument();
  });

  it("stops polling Delivery state for a workspace with no Git repository", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      ready({ turn: "working" });
      const inspection = vi.mocked(api.deliveryInspection).mockRejectedValue(
        new MeridianAPIError("this Capsule's workspace has no Git repository", "no_repository", 422),
      );
      show();
      await screen.findByRole("heading", { name: "Fix the header so the title can be read" });
      await waitFor(() => expect(inspection).toHaveBeenCalledOnce());
      await vi.advanceTimersByTimeAsync(10_000);
      expect(inspection).toHaveBeenCalledOnce();
      expect(screen.queryByText("feature/header")).not.toBeInTheDocument();
      expect(screen.queryByRole("button", { name: "Create PR" })).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it("shows Create PR after a turn finishes with something to deliver", async () => {
    ready({ turn: "working", dirty: false, branch: "master", hasDeliverableChanges: false });
    let changed = false;
    vi.mocked(api.deliveryInspection).mockImplementation(async () => ({
      capsuleResourceVersion: capsule.resourceVersion,
      head: "a".repeat(40),
      tree: "b".repeat(40),
      branch: "master",
      defaultBranch: "main",
      dirty: changed,
      aheadCount: changed ? 1 : 0,
      unpushedCount: changed ? 1 : 0,
      hasDeliverableChanges: changed,
    }));
    const view = show();
    await screen.findByRole("heading", { name: "Fix the header so the title can be read" });
    await waitFor(() => expect(api.deliveryInspection).toHaveBeenCalled());
    expect(screen.queryByRole("button", { name: "Create PR" })).not.toBeInTheDocument();
    changed = true;
    view.client.setQueryData(["threads", capsule.id], {
      items: [{ ...thread, turn: "idle", currentRunState: "Succeeded" }],
    });
    expect(await screen.findByRole("button", { name: "Create PR" })).toBeInTheDocument();
  });

  it("opens a pull request sheet and becomes a link once a pull request exists", async () => {
    ready({ dirty: true, pullRequest: false });
    const { unmount } = show();
    await userEvent.click(await screen.findByRole("button", { name: "Create PR" }));
    const dialog = await screen.findByRole("dialog", { name: "Create pull request" });
    expect(dialog).toHaveTextContent("Fix the header so the title can be read");
    expect(dialog.querySelector("details")).not.toHaveAttribute("open");
    unmount();
    cleanup();
    vi.restoreAllMocks();
    ready({ dirty: true, pullRequest: true });
    show();
    const link = await screen.findByRole("link", { name: "PR #18" });
    expect(link).toHaveAttribute("href", "https://github.com/OrlojHQ/meridian/pull/18");
    expect(screen.getByRole("button", { name: "Push update" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Create PR" })).not.toBeInTheDocument();
  });

  it("shows PR link and hides Create PR when an autonomous subagent PR exists in remoteCI", async () => {
    ready({
      dirty: false,
      branch: "fix/agentsandbox-idle-ttl",
      aheadCount: 2,
      unpushedCount: 0,
      hasDeliverableChanges: true,
      pullRequest: false,
      checks: {
        configured: false,
        autoRework: false,
        remoteCI: {
          state: "passed",
          label: "CI passed",
          passed: 10,
          pullRequestUrl: "https://github.com/OrlojHQ/meridian/pull/358",
          pullState: "open",
        },
      },
    });
    const { unmount } = show();
    const link = await screen.findByRole("link", { name: "PR #358" });
    expect(link).toHaveAttribute("href", "https://github.com/OrlojHQ/meridian/pull/358");
    expect(screen.queryByRole("button", { name: "Create PR" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Push update" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /CI passed/ })).toHaveTextContent("10/10");
    unmount();
    cleanup();
    vi.restoreAllMocks();

    ready({
      dirty: false,
      branch: "fix/agentsandbox-idle-ttl",
      aheadCount: 3,
      unpushedCount: 1,
      hasDeliverableChanges: true,
      pullRequest: false,
      checks: {
        configured: false,
        autoRework: false,
        remoteCI: {
          state: "passed",
          label: "CI passed",
          passed: 10,
          pullRequestUrl: "https://github.com/OrlojHQ/meridian/pull/358",
          pullState: "open",
        },
      },
    });
    show();
    expect(await screen.findByRole("link", { name: "PR #358" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Push update" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Create PR" })).not.toBeInTheDocument();
  });

  it("labels needs input and failed without an always-on status", async () => {
    ready({ awaiting: { kind: "input", since: capsule.updatedAt }, runState: "Running", turn: "idle", delivery: false });
    show();
    expect(await screen.findByText("Needs input")).toBeInTheDocument();
    expect(document.querySelector(".header-status")).toHaveTextContent("Needs input");
    cleanup();
    vi.restoreAllMocks();
    ready({ runState: "Failed", turn: "idle", delivery: false });
    show();
    await screen.findByRole("heading", { name: "Fix the header so the title can be read" });
    expect(document.querySelector(".header-status")).toHaveTextContent("Failed");
  });
});
