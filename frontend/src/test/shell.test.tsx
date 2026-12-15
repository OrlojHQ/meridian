import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation, useNavigate } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";

import { MeridianAPIError, api } from "../api/client";
import type {
  BoardItem,
  Capabilities,
  Capsule,
  Project,
  Run,
  Thread,
} from "../api/generated/types.gen";
import { AppShell } from "../shell/AppShell";
import { WorkspaceContext } from "../shell/WorkspaceContext";

function boardItem(
  item: Capsule,
  extra: Partial<BoardItem> & { thread?: Thread; currentRun?: Run } = {},
): BoardItem {
  return {
    capsule: item,
    status: item.state === "Failed" ? "needs_you" : "idle",
    since: item.updatedAt,
    surfaced: item.role === "sub",
    ...extra,
  };
}

const project: Project = {
  id: "project-1",
  name: "Meridian",
  harnessImages: [
    {
      name: "opencode",
      imageReference: "ghcr.io/orlojhq/meridian-capsule-opencode:v1",
    },
  ],
  createdAt: "2026-08-26T00:00:00Z",
  updatedAt: "2026-08-26T00:00:00Z",
  resourceVersion: 1,
};

const capsule: Capsule = {
  id: "capsule-1",
  projectId: project.id,
  timelineId: "timeline-1",
  name: "Review the launcher",
  harness: "opencode",
  state: "Ready",
  desiredState: "Ready",
  restoreComplete: true,
  createdAt: "2026-08-26T00:00:00Z",
  updatedAt: "2026-08-26T00:01:00Z",
  resourceVersion: 2,
};

const capabilities: Capabilities = {
  providerVersion: "docker/v1", isolation: "container" as const,
  attach: false,
  run: false,
  structured: false,
  git: false,
  pause: false,
  snapshot: false,
  clone: false,
  preview: false,
  browse: false,
  delivery: false,
  resourceMetrics: false,
  harnessImages: project.harnessImages,
};

function wrapper(node: React.ReactNode, initial = "/ui/") {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[initial]}>{node}</MemoryRouter>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  document.title = "";
  window.localStorage.clear();
  delete window.__MERIDIAN_DESKTOP__;
});

async function openMeridianLauncher() {
  await userEvent.click(await screen.findByRole("button", { name: /Commands/ }));
  await userEvent.click(await screen.findByRole("option", { name: "New Capsule in Meridian" }));
}

describe("application shell", () => {
  it.each(["/ui/", "/ui/settings/harnesses"])("closes the launcher when navigating to provider settings from %s", async (initial) => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [] });
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue({ ...capabilities, structured: true });
    vi.spyOn(api, "harnessSetups").mockResolvedValue({ items: [] });
    vi.spyOn(api, "providerConnections").mockResolvedValue({ items: [], enabled: true });
    vi.spyOn(api, "projectHarnessSetup").mockResolvedValue({ setup: "" });
    vi.spyOn(api, "projectConnection").mockResolvedValue({ connectionId: "" });
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
          <Route path="settings/harnesses" element={<h1>Import from your computer</h1>} />
        </Route>
      </Routes>, initial,
    );
    await openMeridianLauncher();
    expect(screen.getByRole("dialog", { name: "New Capsule" })).toBeInTheDocument();
    await userEvent.click(await screen.findByRole("link", { name: "Connect a provider" }));
    expect(await screen.findByRole("heading", { name: "Import from your computer" })).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    await openMeridianLauncher();
    expect(screen.getByRole("dialog", { name: "New Capsule" })).toBeInTheDocument();
  });

  it("closes the launcher as soon as a task starts", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [] });
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue({ ...capabilities, structured: true });
    vi.spyOn(api, "harnessSetups").mockResolvedValue({ items: [] });
    vi.spyOn(api, "providerConnections").mockResolvedValue({ items: [], enabled: false });
    vi.spyOn(api, "projectHarnessSetup").mockResolvedValue({ setup: "" });
    vi.spyOn(api, "projectConnection").mockResolvedValue({ connectionId: "" });
    const spawn = vi.spyOn(api, "createProjectThread").mockResolvedValue({
      id: "intent-1",
      projectId: project.id,
      capsuleId: "capsule-new",
      capsuleName: "new-session",
      threadId: "thread-new",
      runId: "run-new",
      messageId: "message-new",
      harness: "opencode",
      state: "provisioning",
      createdAt: "2026-08-26T12:00:00Z",
      updatedAt: "2026-08-26T12:00:00Z",
      resourceVersion: 1,
    });
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
          <Route path="capsules/:capsuleId" element={<p>Capsule workspace</p>} />
        </Route>
      </Routes>,
    );
    await openMeridianLauncher();
    expect(screen.getByRole("dialog", { name: "New Capsule" })).toBeInTheDocument();
    await userEvent.click(await screen.findByRole("button", { name: "Start" }));
    await waitFor(() =>
      expect(spawn).toHaveBeenCalledWith(project.id, "opencode", "", undefined, undefined),
    );
    await waitFor(() =>
      expect(
        screen.queryByRole("dialog", { name: "New Capsule" }),
      ).not.toBeInTheDocument(),
    );
    expect(await screen.findByText("Capsule workspace")).toBeInTheDocument();
  });

  it("closes the launcher as soon as a Capsule is created", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [] });
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    vi.spyOn(api, "harnessSetups").mockResolvedValue({ items: [] });
    vi.spyOn(api, "providerConnections").mockResolvedValue({ items: [], enabled: false });
    vi.spyOn(api, "projectHarnessSetup").mockResolvedValue({ setup: "" });
    vi.spyOn(api, "projectConnection").mockResolvedValue({ connectionId: "" });
    const launched: Capsule = {
      ...capsule,
      id: "capsule-native",
      name: "native-work",
      harness: "opencode",
      state: "Creating",
    };
    const create = vi.spyOn(api, "createCapsule").mockResolvedValue(launched);
    vi.spyOn(api, "board").mockImplementation(async () => ({
      items: create.mock.calls.length ? [boardItem(launched), boardItem(capsule)] : [boardItem(capsule)],
      truncated: false,
    }));
    vi.spyOn(api, "capsule").mockResolvedValue(launched);
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
          <Route path="capsules/:capsuleId" element={<p>Capsule workspace</p>} />
        </Route>
      </Routes>,
    );
    await openMeridianLauncher();
    expect(screen.getByRole("dialog", { name: "New Capsule" })).toBeInTheDocument();
    await userEvent.click(await screen.findByRole("tab", { name: "CLI" }));
    expect(document.querySelector("[data-capsule='capsule-1']")).not.toHaveAttribute("data-arriving");
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Start" })).toBeEnabled(),
    );
    await userEvent.click(screen.getByRole("button", { name: "Start" }));
    await waitFor(() =>
      expect(create).toHaveBeenCalledWith(project.id, expect.stringMatching(/^opencode-/), "opencode"),
    );
    await waitFor(() =>
      expect(
        screen.queryByRole("dialog", { name: "New Capsule" }),
      ).not.toBeInTheDocument(),
    );
    expect(await screen.findByText("Capsule workspace")).toBeInTheDocument();
    await waitFor(() => expect(document.querySelector("[data-capsule='capsule-native']")).toHaveAttribute("data-arriving"));
    expect(document.querySelectorAll("[data-arriving] .capsule-outline path")).toHaveLength(2);
  });

  it("keeps the launcher open when starting a task fails", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [] });
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue({ ...capabilities, structured: true });
    vi.spyOn(api, "harnessSetups").mockResolvedValue({ items: [] });
    vi.spyOn(api, "providerConnections").mockResolvedValue({ items: [], enabled: false });
    vi.spyOn(api, "projectHarnessSetup").mockResolvedValue({ setup: "" });
    vi.spyOn(api, "projectConnection").mockResolvedValue({ connectionId: "" });
    vi.spyOn(api, "createProjectThread").mockRejectedValue(
      new MeridianAPIError("Capsule quota exceeded", "resource_exhausted", 429),
    );
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );
    await openMeridianLauncher();
    await userEvent.click(await screen.findByRole("button", { name: "Start" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Capsule quota exceeded");
    expect(screen.getByRole("dialog", { name: "New Capsule" })).toBeInTheDocument();
  });

  it("creates Projects globally and Capsules within a Project", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [
        boardItem(capsule),
        boardItem({
          ...capsule,
          id: "capsule-deleted",
          name: "Deleted harness work",
          state: "Deleted",
          desiredState: "Deleted",
        }),
      ],
    });
    vi.spyOn(api, "capabilities").mockResolvedValue({ ...capabilities, structured: true });
    vi.spyOn(api, "harnessSetups").mockResolvedValue({ items: [] });
    vi.spyOn(api, "providerConnections").mockResolvedValue({ items: [], enabled: false });
    vi.spyOn(api, "projectHarnessSetup").mockResolvedValue({ setup: "" });
    vi.spyOn(api, "projectConnection").mockResolvedValue({ connectionId: "" });
    const createProject = vi.spyOn(api, "createProject").mockResolvedValue({
      ...project,
      id: "project-2",
      name: "Second Project",
    });

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );

    expect(
      await screen.findByRole("link", { name: /Review the launcher/ }),
    ).toBeInTheDocument();
    expect(screen.queryByText("Deleted harness work")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "New project" }));
    expect(
      screen.getByRole("dialog", { name: "Create a Project" }),
    ).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Project name"), "Second Project");
    await userEvent.click(screen.getByRole("button", { name: "Create Project" }));
    await waitFor(() =>
      expect(createProject).toHaveBeenCalledWith({
        name: "Second Project",
        harnessImages: project.harnessImages,
      }),
    );
    await waitFor(() =>
      expect(
        screen.queryByRole("dialog", { name: "Create a Project" }),
      ).not.toBeInTheDocument(),
    );

    await openMeridianLauncher();
    expect(
      screen.getByRole("dialog", { name: "New Capsule" }),
    ).toBeInTheDocument();
    expect(await screen.findByRole("combobox", { name: "Harness" })).toHaveTextContent("OpenCode");
    expect(screen.getByRole("tab", { name: "Thread" })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tab", { name: "CLI" })).toHaveAttribute("aria-selected", "false");
    await userEvent.keyboard("{Control>},kn{/Control}");
    expect(screen.getAllByRole("dialog")).toHaveLength(1);
    await userEvent.keyboard("{Escape}");
    await waitFor(() =>
      expect(
        screen.queryByRole("dialog", { name: "New Capsule" }),
      ).not.toBeInTheDocument(),
    );
    expect(screen.getByRole("button", { name: /Commands/ })).toHaveFocus();
  });

  it("shows what each Capsule is doing and filters by activity", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    const runningRun: Run = {
      id: "run-1",
      capsuleId: capsule.id,
      harness: "opencode",
      state: "Running",
      createdAt: "2026-08-26T00:02:00Z",
      startedAt: "2026-08-26T00:02:01Z",
      updatedAt: "2026-08-26T00:02:01Z",
      resourceVersion: 1,
    };
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [
        boardItem(capsule, { currentRun: runningRun, status: "working" }),
        boardItem({ ...capsule, id: "capsule-2", name: "Setup broke", state: "Failed", harness: undefined }),
      ],
    });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    const gitStatus = vi.spyOn(api, "gitStatus");

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );

    const working = await screen.findByRole("link", { name: /Review the launcher/ });
    await waitFor(() => expect(working).toHaveTextContent("OpenCode working"));
    expect(
      screen.getByRole("link", { name: /Setup broke/ }),
    ).toHaveTextContent("Capsule failed");
    expect(screen.getByRole("link", { name: /Setup broke/ })).toHaveTextContent("Thread");
    expect(working).toHaveTextContent("CLI");
    expect(screen.getByLabelText("1 need attention")).toBeInTheDocument();

    await userEvent.type(screen.getByPlaceholderText("Filter work"), "failed");
    expect(screen.queryByRole("link", { name: /Review the launcher/ })).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: /Setup broke/ })).toBeInTheDocument();
    expect(gitStatus).not.toHaveBeenCalled();
  });

  it("lists main Capsules with their subagent rollup and only subagents that need you", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    const lead: Capsule = { ...capsule, id: "capsule-lead", name: "Release lead", role: "main" };
    const leadThread: Thread = {
      id: "thread-lead",
      capsuleId: lead.id,
      state: "active",
      harness: "opencode",
      encryptedAtRest: true,
      messageCount: 1,
      encryptedBytes: 64,
      createdAt: "2026-08-26T00:00:00Z",
      updatedAt: "2026-08-26T00:00:00Z",
      resourceVersion: 1,
    };
    const blocked: Capsule = {
      ...capsule,
      id: "capsule-blocked",
      name: "Blocked subagent",
      role: "sub",
      leadThreadId: leadThread.id,
      linkId: "link-blocked",
    };
    const capsules = vi.spyOn(api, "capsules");
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [
        {
          capsule: lead,
          thread: leadThread,
          status: "working",
          since: "2026-08-26T00:00:00Z",
          surfaced: false,
          childRollup: { total: 5, working: 1, idle: 0, done: 3, needsYou: 1, failed: 0, archived: 2 },
        },
        { capsule: blocked, status: "needs_you", needsYou: "permission", since: "2026-08-26T00:00:00Z", surfaced: true },
      ],
    });
    const runs = vi.spyOn(api, "runs");
    const threads = vi.spyOn(api, "threads");
    vi.spyOn(api, "capabilities").mockResolvedValue({ ...capabilities, structured: true });

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );

    const leadRow = await screen.findByRole("link", { name: /Release lead/ });
    expect(leadRow).toHaveTextContent("3 subagents");
    expect(leadRow).not.toHaveTextContent(/done|archived/);
    expect(await screen.findByRole("link", { name: /Blocked subagent/ })).toBeInTheDocument();
    // Working set derives directly from /board without N+1 per-project/capsule polls.
    expect(capsules).not.toHaveBeenCalled();
    expect(runs).not.toHaveBeenCalled();
    expect(threads).not.toHaveBeenCalled();
  });

  it("keeps pinned leads above newer Threads, with their rollup, and pins from the row", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    const thread = (id: string, capsuleId: string, extra: Partial<Thread> = {}): Thread => ({
      id, capsuleId, state: "active", harness: "opencode", encryptedAtRest: true, messageCount: 1,
      encryptedBytes: 64, createdAt: "2026-08-26T00:00:00Z", updatedAt: "2026-08-26T00:00:00Z",
      resourceVersion: 3, ...extra,
    });
    const lead: Capsule = { ...capsule, id: "capsule-lead", name: "Migration lead", role: "main", harness: undefined,
      updatedAt: "2026-08-20T00:00:00Z" };
    const fresh: Capsule = { ...capsule, id: "capsule-fresh", name: "Quick fix", role: "main", harness: undefined,
      updatedAt: "2026-08-26T00:05:00Z" };
    const leadThread = thread("thread-lead", lead.id, {
      pinnedAt: "2026-08-21T00:00:00Z",
      coordinationGrantId: "grant",
      updatedAt: "2026-08-20T00:00:00Z",
    });
    const freshThread = thread("thread-fresh", fresh.id, { updatedAt: "2026-08-26T00:05:00Z" });
    const board = vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [
        {
          capsule: fresh,
          thread: freshThread,
          status: "idle",
          since: "2026-08-26T00:05:00Z",
          surfaced: false,
        },
        {
          capsule: lead,
          thread: leadThread,
          status: "idle",
          since: "2026-08-20T00:00:00Z",
          surfaced: false,
          childRollup: { total: 2, working: 0, idle: 2, done: 0, needsYou: 0, failed: 0, archived: 0 },
        },
      ],
    });
    vi.spyOn(api, "capabilities").mockResolvedValue({ ...capabilities, structured: true });
    const pin = vi.spyOn(api, "pinThread").mockResolvedValue(freshThread);
    const unpin = vi.spyOn(api, "unpinThread").mockResolvedValue(leadThread);

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );

    const list = await screen.findByRole("list", { name: "Meridian Capsules" });
    await waitFor(() => expect(within(list).getByRole("link", { name: /Migration lead/ })).toHaveTextContent("Pinned"));
    const rows = within(list).getAllByRole("link").map((row) => row.querySelector("strong")?.textContent);
    expect(rows).toEqual(["Migration lead", "Quick fix"]);
    expect(within(list).getByRole("link", { name: /Migration lead/ })).toHaveTextContent("2 subagents");
    // Rollups still come from the one board read.
    expect(board.mock.calls.every(([filter]) => filter === "attention")).toBe(true);

    await userEvent.click(screen.getByRole("button", { name: "Pin Quick fix" }));
    expect(pin).toHaveBeenCalledWith("thread-fresh", 3);
    await userEvent.click(screen.getByRole("button", { name: "Unpin Migration lead" }));
    expect(unpin).toHaveBeenCalledWith("thread-lead", 3);
  });

  it("places Inbox, Threads, and Harness settings at the top of the sidebar", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [boardItem({ ...capsule, name: "Setup broke", state: "Failed" })],
    });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );

    const sidebar = screen.getByRole("complementary", { name: "Activity" });
    const views = within(sidebar).getByRole("navigation", { name: "Views" });
    const links = within(views).getAllByRole("button");
    expect(links.map((link) => link.textContent?.replace(/\d+$/, ""))).toEqual([
      "Harness settings",
      "Account",
      "Routines",
    ]);
    expect(within(views).queryByRole("button", { name: "Station" })).not.toBeInTheDocument();
    links.forEach((link) => expect(link.querySelector("svg")).not.toBeNull());
    expect(await screen.findByLabelText("1 need attention")).toHaveTextContent("1");

    const filter = within(sidebar).getByPlaceholderText("Filter work");
    const work = within(sidebar).getByRole("navigation", { name: "Capsule activity" });
    expect(filter.compareDocumentPosition(views) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(views.compareDocumentPosition(work) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    const footer = sidebar.querySelector(".sidebar-footer")!;
    const header = sidebar.querySelector(".sidebar-header")!;
    expect(within(footer as HTMLElement).queryAllByRole("link")).toHaveLength(0);
    expect(within(footer as HTMLElement).getByRole("button", { name: "Settings" })).toBeInTheDocument();
    expect(within(header as HTMLElement).getByRole("button", { name: "Commands" })).toBeInTheDocument();
    expect(sidebar).not.toHaveTextContent(/Connected|Connecting/);
  });

  it("shows connection, provider, and activity counts in the status bar", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    const runningRun: Run = {
      id: "run-1",
      capsuleId: capsule.id,
      harness: "opencode",
      state: "Running",
      createdAt: "2026-08-26T00:02:00Z",
      startedAt: "2026-08-26T00:02:01Z",
      updatedAt: "2026-08-26T00:02:01Z",
      resourceVersion: 1,
    };
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [
        boardItem(capsule, { currentRun: runningRun, status: "working" }),
        boardItem({ ...capsule, id: "capsule-2", name: "Setup broke", state: "Failed" }),
      ],
    });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );

    const bar = screen.getByRole("contentinfo", { name: "Status bar" });
    await waitFor(() =>
      expect(within(bar).getByRole("status")).toHaveTextContent("Connected"),
    );
    expect(bar).toHaveTextContent("docker/v1");
    expect(bar).not.toHaveTextContent(/simulated/i);
    await waitFor(() =>
      expect(within(bar).getByRole("link", { name: "Needs attention: 1" })).toHaveAttribute(
        "href",
        "/ui/",
      ),
    );
    expect(within(bar).getByRole("link", { name: "Working: 1" })).toBeInTheDocument();
    expect(within(bar).getByRole("link", { name: "Ready for review: 0" })).toBeInTheDocument();
    expect(bar).not.toHaveTextContent(/cpu|memory/i);
    const sidebar = screen.getByRole("complementary", { name: "Activity" });
    expect(sidebar).not.toHaveTextContent("Connected");
  });

  it("reports an unreachable daemon without a simulated-provider warning", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockRejectedValue(
      new MeridianAPIError("Meridian API is unreachable", "network_error"),
    );

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );

    const bar = screen.getByRole("contentinfo", { name: "Status bar" });
    await waitFor(
      () => expect(within(bar).getByRole("status")).toHaveTextContent("Daemon unreachable"),
      { timeout: 5_000 },
    );
    expect(bar).not.toHaveTextContent("simulated");
  });

  it("marks a non-simulated provider plainly", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue({
      ...capabilities,
      providerVersion: "docker/v2", isolation: "container" as const,
    });

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );

    const bar = screen.getByRole("contentinfo", { name: "Status bar" });
    expect(await within(bar).findByText("docker/v2")).toBeInTheDocument();
    expect(bar).not.toHaveTextContent(/simulated/i);
  });

  it("flags Capsules whose Thread is waiting for the operator", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capabilities").mockResolvedValue({ ...capabilities, structured: true });
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [
        boardItem(capsule, {
          status: "needs_you",
          needsYou: "permission",
          thread: {
            id: "thread-1",
            capsuleId: capsule.id,
            state: "active",
            harness: "opencode",
            encryptedAtRest: true,
            messageCount: 3,
            encryptedBytes: 256,
            awaiting: { kind: "permission", since: "2026-08-26T00:03:00Z" },
            createdAt: "2026-08-26T00:02:00Z",
            updatedAt: "2026-08-26T00:03:00Z",
            resourceVersion: 2,
          },
        }),
      ],
    });
    const blocks = vi.spyOn(api, "threadBlocks");

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );

    await waitFor(() =>
      expect(screen.getByRole("link", { name: /Review the launcher/ })).toHaveTextContent(
        "Waiting for permission",
      ),
    );
    expect(screen.getByLabelText("1 need attention")).toBeInTheDocument();
    await waitFor(() => expect(document.title).toBe("(1) Meridian — Home"));
    expect(document.title).not.toContain("Review the launcher");
    expect(blocks).not.toHaveBeenCalled();
  });

  it("counts a failed Capsule in a Project created elsewhere without a reload", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const created: Project = { ...project, id: "project-2", name: "Created by the CLI" };
      const failedCapsule: Capsule = {
        ...capsule,
        id: "capsule-2",
        projectId: created.id,
        name: "Setup broke",
        state: "Failed",
      };
      const listed = vi
        .spyOn(api, "projects")
        .mockResolvedValueOnce({ items: [project] })
        .mockResolvedValue({ items: [project, created] });
      vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
      vi.spyOn(api, "board")
        .mockResolvedValueOnce({ items: [], truncated: false })
        .mockResolvedValue({ items: [boardItem(failedCapsule)], truncated: false });

      wrapper(
        <Routes>
          <Route path="/ui" element={<AppShell />}>
            <Route index element={<p>Activity home</p>} />
          </Route>
        </Routes>,
      );

      expect(await screen.findByText("Nothing waiting")).toBeInTheDocument();
      expect(listed).toHaveBeenCalledOnce();

      await vi.advanceTimersByTimeAsync(10_000);
      expect(await screen.findByLabelText("1 need attention")).toHaveTextContent("1");
      expect(screen.getByRole("link", { name: /Setup broke/ })).toBeInTheDocument();
      expect(listed.mock.calls.length).toBeGreaterThan(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("offers content-free browser notifications from the status bar", async () => {
    const posted: { title: string; options?: NotificationOptions }[] = [];
    class FakeNotification {
      static permission: NotificationPermission = "default";
      static requestPermission = vi.fn(async () => {
        FakeNotification.permission = "granted";
        return "granted" as NotificationPermission;
      });
      onclick: (() => void) | null = null;
      constructor(title: string, options?: NotificationOptions) {
        posted.push({ title, options });
      }
      close() {}
    }
    vi.stubGlobal("Notification", FakeNotification);
    const setItem = vi.spyOn(Storage.prototype, "setItem");
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [capsule] });
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );

    const enable = await screen.findByRole("button", { name: "Enable browser notifications" });
    expect(enable).toHaveAttribute(
      "title",
      expect.stringContaining("Meridian needs you"),
    );
    await userEvent.click(enable);
    expect(FakeNotification.requestPermission).toHaveBeenCalledTimes(1);
    expect(await screen.findByText("Alerts on")).toBeInTheDocument();
    expect(setItem).not.toHaveBeenCalled();
    expect(posted).toHaveLength(0);
  });

  it("nests the selected Capsule's sessions beneath it", async () => {
    const thread = {
      capsuleId: capsule.id,
      state: "active" as const,
      harness: "claude",
      encryptedAtRest: true as const,
      messageCount: 3,
      encryptedBytes: 256,
      createdAt: "2026-08-26T00:02:00Z",
      updatedAt: "2026-08-26T00:03:00Z",
      resourceVersion: 2,
    };
    const otherCapsule: Capsule = { ...capsule, id: "capsule-2", name: "Other work" };
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [
        boardItem(capsule, {
          status: "needs_you",
          needsYou: "permission",
          thread: {
            ...thread,
            id: `${capsule.id}-b`,
            capsuleId: capsule.id,
            createdAt: "2026-08-26T00:00:00Z",
            awaiting: { kind: "permission", since: "2026-08-26T00:04:00Z" },
          },
        }),
        boardItem(otherCapsule, {
          status: "needs_you",
          needsYou: "permission",
          thread: {
            ...thread,
            id: `${otherCapsule.id}-b`,
            capsuleId: otherCapsule.id,
            createdAt: "2026-08-26T00:00:00Z",
            awaiting: { kind: "permission", since: "2026-08-26T00:04:00Z" },
          },
        }),
      ],
    });
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "capabilities").mockResolvedValue({ ...capabilities, structured: true });

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route path="capsules/:capsuleId" element={<p>Capsule page</p>} />
        </Route>
      </Routes>,
      `/ui/capsules/${capsule.id}`,
    );

    const sessions = await screen.findByRole("list", { name: "Sessions" });
    await waitFor(() => expect(sessions.querySelectorAll("li")).toHaveLength(2));
    expect(sessions).toHaveTextContent("Waiting for permission");
    const waiting = screen.getByRole("link", { name: /^Thread\s*Waiting for permission/ });
    expect(waiting).toHaveAttribute("aria-current", "page");
    expect(waiting).toHaveAttribute(
      "href",
      `/ui/capsules/${capsule.id}?session=${capsule.id}-b`,
    );
    expect(screen.getByLabelText("2 sessions")).toBeInTheDocument();
  });

  it("starts a Thread with Capsule tools closed and opens them from the toggle", async () => {
    window.localStorage.setItem("meridian.contextPanel.open", "true");
    window.localStorage.setItem("meridian.contextPanel.width", "700");
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [capsule] });
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "threads").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    vi.spyOn(api, "thread").mockResolvedValue({
      id: "thread-1",
      capsuleId: capsule.id,
      state: "active",
      harness: "opencode",
      encryptedAtRest: true,
      messageCount: 1,
      encryptedBytes: 64,
      createdAt: "2026-08-26T00:02:00Z",
      updatedAt: "2026-08-26T00:03:00Z",
      resourceVersion: 1,
    });
    const user = userEvent.setup();

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route path="threads/:threadId" element={<p>Conversation</p>} />
        </Route>
      </Routes>,
      "/ui/threads/thread-1",
    );

    expect(screen.getByText("Conversation")).toBeInTheDocument();
    const rail = await screen.findByRole("navigation", { name: "Capsule tools" });
    expect(screen.queryByRole("complementary", { name: "Capsule tools" })).not.toBeInTheDocument();
    for (const name of ["Changes", "Files", "Preview", "Terminal"]) {
      expect(within(rail).getByRole("button", { name }).querySelector("svg")).not.toBeNull();
    }
    await user.click(within(rail).getByRole("button", { name: "Show Capsule tools" }));
    const tabs = await screen.findByRole("tablist", { name: "Capsule tools" });
    for (const name of ["Changes", "Preview", "Files", "Terminal", "Activity"]) {
      expect(within(tabs).getByRole("tab", { name }).querySelector("svg")).not.toBeNull();
    }
    expect(within(tabs).getByRole("tab", { name: "Terminal" }).querySelector("path")).toHaveAttribute(
      "d",
      "M4 6.5 8.5 10.5 4 14.5",
    );
    await user.click(screen.getByRole("button", { name: "Hide Capsule tools" }));
    expect(screen.queryByRole("complementary", { name: "Capsule tools" })).not.toBeInTheDocument();
    expect(await screen.findByRole("button", { name: "Show Capsule tools" })).toBeInTheDocument();
    window.localStorage.removeItem("meridian.contextPanel.open");
    window.localStorage.removeItem("meridian.contextPanel.width");
  });

  it("closes Capsule tools again on the next Thread", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [capsule] });
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "threads").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    vi.spyOn(api, "thread").mockImplementation(async (id: string) => ({
      id,
      capsuleId: capsule.id,
      state: "active" as const,
      harness: "opencode",
      encryptedAtRest: true,
      messageCount: 1,
      encryptedBytes: 64,
      createdAt: "2026-08-26T00:02:00Z",
      updatedAt: "2026-08-26T00:03:00Z",
      resourceVersion: 1,
    }));
    function Conversation() {
      const navigate = useNavigate();
      return (
        <button type="button" onClick={() => navigate("/ui/threads/thread-2")}>
          Next thread
        </button>
      );
    }
    const user = userEvent.setup();
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route path="threads/:threadId" element={<Conversation />} />
        </Route>
      </Routes>,
      "/ui/threads/thread-1",
    );

    await user.click(await screen.findByRole("button", { name: "Show Capsule tools" }));
    expect(await screen.findByRole("complementary", { name: "Capsule tools" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Next thread" }));
    expect(await screen.findByRole("button", { name: "Show Capsule tools" })).toBeInTheDocument();
    expect(screen.queryByRole("complementary", { name: "Capsule tools" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Next thread" })).toHaveFocus();
  });

  it("opens the tool a route asks for", async () => {
    const thread = {
      id: "thread-1",
      capsuleId: capsule.id,
      state: "active" as const,
      harness: "opencode",
      encryptedAtRest: true as const,
      messageCount: 1,
      encryptedBytes: 64,
      createdAt: "2026-08-26T00:02:00Z",
      updatedAt: "2026-08-26T00:03:00Z",
      resourceVersion: 1,
    };
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [boardItem(capsule, { thread })],
    });
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "threads").mockResolvedValue({ items: [thread] });
    vi.spyOn(api, "capabilities").mockResolvedValue({ ...capabilities, structured: true, attach: true });
    vi.spyOn(api, "harnessProfiles").mockResolvedValue({ items: [] });
    vi.spyOn(api, "thread").mockResolvedValue(thread);
    vi.spyOn(api, "gitDiff").mockResolvedValue({ content: "", truncated: false });

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route path="capsules/:capsuleId" element={<p>Capsule workspace</p>} />
          <Route path="capsules/:capsuleId/diff" element={<p>Full review</p>} />
        </Route>
      </Routes>,
      `/ui/capsules/${capsule.id}?session=thread-1#terminal`,
    );

    expect(await screen.findByRole("tab", { name: "Terminal" })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByText("Capsule workspace")).toBeInTheDocument();
    expect(screen.queryByRole("navigation", { name: "Capsule tools" })).not.toBeInTheDocument();
  });

  it("leaves the side terminal closed when the page is already the terminal", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [boardItem(capsule)],
    });
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "threads").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route path="capsules/:capsuleId" element={<p>Terminal page</p>} />
        </Route>
      </Routes>,
      `/ui/capsules/${capsule.id}#terminal`,
    );

    expect(await screen.findByRole("link", { name: /Review the launcher/ })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Show Capsule tools" })).toBeInTheDocument();
    expect(screen.queryByRole("complementary", { name: "Capsule tools" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Terminal" })).not.toBeInTheDocument();
  });

  it("leaves vertical arrow scrolling to the focused diff, not Capsule navigation", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "board").mockResolvedValue({ truncated: false, items: [boardItem(capsule)] });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<div className="diff-rows" role="table" tabIndex={0} />} />
        </Route>
      </Routes>,
    );
    await screen.findByRole("link", { name: /Review the launcher/ });
    const table = screen.getByRole("table");
    table.focus();
    for (const key of ["ArrowDown", "ArrowUp"]) {
      expect(fireEvent.keyDown(table, { key })).toBe(true);
      expect(table).toHaveFocus();
    }
  });

  it("opens Changes for a full review", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [capsule] });
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "threads").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    vi.spyOn(api, "gitDiff").mockResolvedValue({ content: "", truncated: false });

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route path="capsules/:capsuleId/diff" element={<p>Full review</p>} />
        </Route>
      </Routes>,
      `/ui/capsules/${capsule.id}/diff`,
    );

    expect(await screen.findByRole("tab", { name: "Changes" })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByText("Full review")).toBeInTheDocument();
  });

  it("lists Moments in the Activity tool", async () => {
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "moments").mockResolvedValue({
      items: [
        {
          id: "moment-1",
          projectId: project.id,
          capsuleId: capsule.id,
          timelineId: capsule.timelineId,
          name: "before refactor",
          archiveSha256: "a",
          archiveSize: 1,
          manifestSha256: "b",
          imageDigest: "c",
          projectSetupHash: "d",
          createdAt: "2026-08-26T00:05:00Z",
          final: false,
        },
      ],
    });

    wrapper(
      <WorkspaceContext
        capsuleId={capsule.id}
        pathname={`/ui/capsules/${capsule.id}`}
        capabilities={{ ...capabilities, snapshot: true }}
      />,
    );

    await userEvent.click(await screen.findByRole("tab", { name: "Activity" }));
    expect(await screen.findByRole("link", { name: /before refactor/ })).toHaveAttribute(
      "href",
      "/ui/moments/moment-1",
    );
  });

  it.each(["terminal", "screen"] as const)("keeps one reachable tab when %s is filtered out", async (initialTab) => {
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    const selected = vi.fn();
    wrapper(
      <WorkspaceContext
        capsuleId={capsule.id}
        pathname={`/ui/capsules/${capsule.id}#${initialTab}`}
        initialTab={initialTab}
        capabilities={capabilities}
        onTabChange={selected}
      />,
    );
    const changes = await screen.findByRole("tab", { name: "Changes" });
    expect(changes).toHaveAttribute("aria-selected", "true");
    expect(screen.getAllByRole("tab").filter((node) => node.tabIndex === 0)).toEqual([changes]);
    expect(selected).toHaveBeenLastCalledWith("changes");
  });

  it("gates unsupported context tools without issuing their requests", async () => {
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    const diff = vi.spyOn(api, "gitDiff");
    const files = vi.spyOn(api, "workspaceFiles");

    wrapper(
      <WorkspaceContext
        capsuleId={capsule.id}
        pathname={`/ui/capsules/${capsule.id}`}
        capabilities={capabilities}
      />,
    );

    expect(
      await screen.findByText(/Git review is unsupported/),
    ).toBeInTheDocument();
    expect(
      screen.queryByRole("tab", { name: "Terminal" }),
    ).not.toBeInTheDocument();
    expect(diff).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("tab", { name: "Files" }));
    expect(
      await screen.findByText(/Workspace browsing is unsupported/),
    ).toBeInTheDocument();
    expect(files).not.toHaveBeenCalled();
  });

  it("explains a workspace without a Git repository instead of showing an error", async () => {
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "gitDiff").mockRejectedValue(
      new MeridianAPIError("this Capsule's workspace has no Git repository", "no_repository", 422),
    );

    wrapper(
      <WorkspaceContext
        capsuleId={capsule.id}
        pathname={`/ui/capsules/${capsule.id}`}
        capabilities={{ ...capabilities, git: true }}
      />,
    );

    expect(await screen.findByText(/has no Git repository/)).toBeInTheDocument();
    expect(screen.getByText("git init")).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("opens the tool chosen from the collapsed rail", async () => {
    phoneLayout();
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [capsule] });
    vi.spyOn(api, "capsule").mockResolvedValue(capsule);
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "threads").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    vi.spyOn(api, "harnessProfiles").mockResolvedValue({ items: [] });
    vi.spyOn(api, "thread").mockResolvedValue({
      id: "thread-1",
      capsuleId: capsule.id,
      state: "active",
      harness: "opencode",
      encryptedAtRest: true,
      messageCount: 1,
      encryptedBytes: 64,
      createdAt: "2026-08-26T00:02:00Z",
      updatedAt: "2026-08-26T00:03:00Z",
      resourceVersion: 1,
    });
    const user = userEvent.setup();

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route path="threads/:threadId" element={<p>Conversation</p>} />
        </Route>
      </Routes>,
      "/ui/threads/thread-1",
    );

    const rail = await screen.findByRole("navigation", { name: "Capsule tools" });
    const menu = screen.getByRole("button", { name: "Open activity sidebar" });
    const drawer = document.getElementById("activity-sidebar")!;
    expect(drawer).toHaveAttribute("inert");
    await user.click(menu);
    expect(menu).toHaveAttribute("aria-expanded", "true");
    expect(drawer).not.toHaveAttribute("inert");
    expect(drawer.contains(document.activeElement)).toBe(true);
    await user.keyboard("{Escape}");
    expect(menu).toHaveFocus();
    expect(drawer).toHaveAttribute("inert");
    expect(document.title).toMatch(/Meridian — Capsule$/);
    await user.click(within(rail).getByRole("button", { name: "Files" }));
    expect(await screen.findByRole("tab", { name: "Files" })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tab", { name: "Changes" })).toHaveAttribute("aria-selected", "false");
    screen.getByRole("tab", { name: "Files" }).focus();
    await user.keyboard("{End}");
    expect(screen.getByRole("tab", { name: "Activity" })).toHaveFocus();
    await user.keyboard("{ArrowRight}");
    expect(screen.getByRole("tab", { name: "Changes" })).toHaveFocus();
    expect(screen.getAllByRole("tab").filter((tab) => tab.tabIndex === 0)).toHaveLength(1);
    expect(document.title).toMatch(/Meridian — Changes · Capsule$/);

    await user.click(screen.getByRole("button", { name: "Hide Capsule tools" }));
    const reopened = await screen.findByRole("navigation", { name: "Capsule tools" });
    expect(within(reopened).getByRole("button", { name: "Show Capsule tools" })).toHaveFocus();
    await user.click(within(reopened).getByRole("button", { name: "Preview" }));
    expect(await screen.findByRole("tab", { name: "Preview" })).toHaveAttribute("aria-selected", "true");

    await user.click(screen.getByRole("button", { name: "Hide Capsule tools" }));
    const withTerminal = await screen.findByRole("navigation", { name: "Capsule tools" });
    await user.click(within(withTerminal).getByRole("button", { name: "Terminal" }));
    expect(await screen.findByRole("tab", { name: "Terminal" })).toHaveAttribute("aria-selected", "true");
  });

  it("offers import, a provider, and a new Project when nothing exists yet", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    vi.spyOn(api, "board").mockResolvedValue({ items: [], truncated: false });
    const user = userEvent.setup();
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
          <Route path="settings/harnesses" element={<h1>Harness settings page</h1>} />
        </Route>
      </Routes>,
    );

    const start = await screen.findByRole("navigation", { name: "Get started" });
    expect(start).not.toHaveTextContent("No Projects");
    expect(within(start).getByRole("link", { name: "Import setup" })).toHaveAttribute(
      "href",
      "/ui/settings/harnesses#import-setup",
    );
    expect(within(start).getByRole("link", { name: "Connect a provider" })).toHaveAttribute(
      "href",
      "/ui/?settings=models",
    );
    await user.click(screen.getByRole("button", { name: "Create your first project" }));
    expect(screen.getByRole("dialog", { name: "Create a Project" })).toBeInTheDocument();
    await user.keyboard("{Escape}");
    await user.click(within(start).getByRole("link", { name: "Import setup" }));
    expect(await screen.findByRole("heading", { name: "Harness settings page" })).toBeInTheDocument();
  });

  it("keeps the first-run links hidden once a Project exists", async () => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    vi.spyOn(api, "board").mockResolvedValue({ items: [], truncated: false });
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );

    expect(await screen.findByRole("button", { name: "New project" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "New Capsule" })).not.toBeInTheDocument();
    expect(screen.queryByRole("navigation", { name: "Get started" })).not.toBeInTheDocument();
    expect(screen.queryByText("No Projects")).not.toBeInTheDocument();
  });

  it("lists Projects as a tree instead of a dropdown, with start and delete on the rows", async () => {
    function CapsulePage() {
      const location = useLocation();
      return <p data-testid="capsule-page">{JSON.stringify(location.state)}</p>;
    }
    vi.spyOn(api, "projects").mockResolvedValue({
      items: [project, { ...project, id: "project-2", name: "Empty", harnessImages: [] }],
    });
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [boardItem(capsule)],
    });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    vi.spyOn(api, "providerConnections").mockResolvedValue({ items: [], enabled: false });
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
          <Route path="capsules/:capsuleId" element={<CapsulePage />} />
        </Route>
      </Routes>,
    );

    const sidebar = screen.getByRole("complementary", { name: "Activity" });
    expect(within(sidebar).queryByRole("button", { name: "All projects" })).toBeNull();
    // A Project with no Capsules is listed right away.
    expect(await within(sidebar).findByText("Empty")).toBeInTheDocument();
    expect(within(sidebar).getByText(/No Capsules yet/)).toBeInTheDocument();
    const capsules = await within(sidebar).findByRole("list", { name: "Meridian Capsules" });
    expect(within(capsules).getByRole("link", { name: /Review the launcher/ })).toBeInTheDocument();

    // A Project row's + opens the New Capsule dialog on that Project.
    await userEvent.click(within(sidebar).getByRole("button", { name: "New Capsule in Empty" }));
    const dialog = await screen.findByRole("dialog", { name: "New Capsule" });
    expect(within(dialog).queryByRole("combobox", { name: "Project" })).not.toBeInTheDocument();
    expect(dialog).toHaveTextContent("Empty");
    await userEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog", { name: "New Capsule" })).not.toBeInTheDocument();

    // A Capsule's delete opens the Capsule page's own confirmation.
    await userEvent.click(within(capsules).getByRole("button", { name: "Delete Review the launcher" }));
    expect(await screen.findByTestId("capsule-page")).toHaveTextContent('{"capsuleAction":"delete"}');
  });

  it("offers the Project's pinned Threads in the New Capsule dialog, defaulting to a new Thread", async () => {
    const structured = { ...capabilities, structured: true, coordination: { supported: true, maxDepth: 1, maxDescendants: 16 } } as Capabilities;
    const lead: Thread = {
      id: "lead-thread", capsuleId: capsule.id, state: "paused", harness: "opencode", encryptedAtRest: true,
      messageCount: 40, encryptedBytes: 4096, coordinationGrantId: "grant-1", depth: 0,
      pinnedAt: "2026-08-26T00:02:00Z", createdAt: capsule.createdAt, updatedAt: capsule.updatedAt,
      resourceVersion: 7,
    };
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [boardItem(capsule, { thread: lead })],
    });
    vi.spyOn(api, "capabilities").mockResolvedValue(structured);
    vi.spyOn(api, "providerConnections").mockResolvedValue({ items: [], enabled: false });
    vi.spyOn(api, "projectConnection").mockResolvedValue({ connectionId: "" });
    vi.spyOn(api, "thread").mockResolvedValue(lead);
    const resume = vi.spyOn(api, "threadSession").mockResolvedValue({
      thread: { ...lead, state: "active", resourceVersion: 8 },
    } as never);
    const send = vi.spyOn(api, "sendThreadMessage").mockResolvedValue({
      thread: { ...lead, state: "active", resourceVersion: 9 },
    } as never);
    const spawn = vi.spyOn(api, "createProjectThread");
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
          <Route path="capsules/:capsuleId" element={<p>Capsule opened</p>} />
        </Route>
      </Routes>,
    );

    const sidebar = screen.getByRole("complementary", { name: "Activity" });
    await within(sidebar).findByRole("link", { name: /Review the launcher/ });
    await userEvent.click(within(sidebar).getByRole("button", { name: "New Capsule in Meridian" }));
    const dialog = await screen.findByRole("dialog", { name: "New Capsule" });
    const target = await within(dialog).findByRole("combobox", { name: "Send to" });
    // A new Thread is the default; the pinned lead is an explicit choice.
    expect(target).toHaveValue("");
    expect(within(dialog).getByRole("option", { name: "Review the launcher (lead)" })).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Start" })).toBeInTheDocument();

    await userEvent.selectOptions(target, "lead-thread");
    expect(within(dialog).queryByRole("combobox", { name: "Harness" })).toBeNull();
    expect(within(dialog).queryByRole("checkbox", { name: "Lead agent with subagents" })).toBeNull();
    await userEvent.type(within(dialog).getByRole("textbox", { name: "Message" }), "split the migration");
    await userEvent.click(within(dialog).getByRole("button", { name: "Send to Review the launcher" }));

    // The message goes through the Thread's own operator path, after resuming
    // the paused session, so it renews the lead's grant (ADR 0059).
    await waitFor(() => expect(send).toHaveBeenCalledWith("lead-thread", 8, "split the migration"));
    expect(resume).toHaveBeenCalledWith("resume", "lead-thread", 7);
    expect(spawn).not.toHaveBeenCalled();
    expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
    expect(screen.queryByRole("dialog", { name: "New Capsule" })).not.toBeInTheDocument();
  });

  it("keeps the phone sidebar open until the operator navigates", async () => {
    phoneLayout();
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "board").mockResolvedValue({
      truncated: false,
      items: [boardItem(capsule)],
    });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Home</p>} />
          <Route path="capsules/:capsuleId" element={<p>Capsule page</p>} />
        </Route>
      </Routes>,
    );
    const sidebar = screen.getByRole("complementary", { name: "Activity" });
    const row = await within(sidebar).findByRole("link", { name: /Review the launcher/ });
    await userEvent.click(screen.getByRole("button", { name: "Open activity sidebar" }));
    // The working set re-renders the shell; that must not close the sidebar.
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(sidebar).toHaveClass("open");
    await userEvent.click(row);
    await waitFor(() => expect(sidebar).not.toHaveClass("open"));
  });

  it("opens Station settings only when the desktop shell is present", async () => {
    const openGatewaySettings = vi.fn();
    window.__MERIDIAN_DESKTOP__ = {
      notify: vi.fn(),
      setAttention: vi.fn(),
      openGatewaySettings,
    };
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [] });
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<p>Activity home</p>} />
        </Route>
      </Routes>,
    );
    expect(await screen.findByRole("button", { name: "Desktop alerts" })).toBeInTheDocument();
    const views = screen.getByRole("navigation", { name: "Views" });
    const gateway = within(views).getByRole("button", { name: "Station" });
    expect(gateway.querySelector("svg")).not.toBeNull();
    await userEvent.click(gateway);
    expect(openGatewaySettings).toHaveBeenCalledOnce();
    delete window.__MERIDIAN_DESKTOP__;
  });
});

describe("team mode sign-in", () => {
  function signedOutTeam() {
    const unauthorized = new MeridianAPIError("Sign in required", "unauthorized", 401);
    vi.spyOn(api, "authenticationMode").mockResolvedValue({ mode: "team", signIn: true, claimable: false });
    vi.spyOn(api, "capabilities").mockRejectedValue(unauthorized);
    vi.spyOn(api, "projects").mockRejectedValue(unauthorized);
    vi.spyOn(api, "board").mockRejectedValue(unauthorized);
  }

  function renderShell(initial: string) {
    return wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<h1>No projects yet</h1>} />
          <Route path="settings/account" element={<h1>Account page</h1>} />
        </Route>
      </Routes>,
      initial,
    );
  }

  it("sends a signed-out browser to the identity provider from Home", async () => {
    signedOutTeam();
    renderShell("/ui/");
    const main = document.getElementById("content")!;
    const signIn = await within(main).findByRole("link", { name: "Sign in" });
    expect(signIn).toHaveAttribute("href", "/auth/oidc/start");
    expect(screen.queryByRole("heading", { name: "No projects yet" })).toBeNull();
    const status = screen.getByRole("contentinfo", { name: "Status bar" });
    expect(within(status).getByRole("link", { name: "Sign in" })).toHaveAttribute(
      "href",
      "/auth/oidc/start",
    );
    expect(screen.getByText("Sign in to see your Projects")).toBeInTheDocument();
  });

  it("leaves Account to show its own signed-out state", async () => {
    signedOutTeam();
    renderShell("/ui/settings/account");
    const status = screen.getByRole("contentinfo", { name: "Status bar" });
    await within(status).findByRole("link", { name: "Sign in" });
    expect(screen.getByRole("heading", { name: "Account page" })).toBeInTheDocument();
  });

  it("asks a signed-out single-user browser for the installation token from Home", async () => {
    const unauthorized = new MeridianAPIError("Sign in required", "unauthorized", 401);
    vi.spyOn(api, "authenticationMode").mockResolvedValue({ mode: "single_user", signIn: false, claimable: false });
    vi.spyOn(api, "capabilities").mockRejectedValue(unauthorized);
    vi.spyOn(api, "projects").mockRejectedValue(unauthorized);
    renderShell("/ui/");
    expect(await screen.findByText("Sign-in required")).toBeInTheDocument();
    const main = document.getElementById("content")!;
    expect(await within(main).findByLabelText("Installation token")).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "No projects yet" })).toBeNull();
    expect(screen.queryByRole("link", { name: "Sign in" })).toBeNull();
    expect(screen.getByText("Sign in to see your Projects")).toBeInTheDocument();
  });
});

function phoneLayout() {
  vi.spyOn(window, "matchMedia").mockImplementation(
    (query) =>
      ({
        matches: query === "(max-width: 720px)",
        addEventListener: () => undefined,
        removeEventListener: () => undefined,
      }) as unknown as MediaQueryList,
  );
}

describe("shell route-scoped overlays on back navigation", () => {
  it("does not reopen the mobile sidebar or New Capsule dialog when navigating back", async () => {
    phoneLayout();
    vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
    vi.spyOn(api, "capsules").mockResolvedValue({ items: [] });
    vi.spyOn(api, "runs").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capabilities").mockResolvedValue({ ...capabilities, structured: true });
    vi.spyOn(api, "harnessSetups").mockResolvedValue({ items: [] });
    vi.spyOn(api, "providerConnections").mockResolvedValue({ items: [], enabled: true });
    vi.spyOn(api, "projectHarnessSetup").mockResolvedValue({ setup: "" });
    vi.spyOn(api, "projectConnection").mockResolvedValue({ connectionId: "" });

    function RouteControls() {
      const navigate = useNavigate();
      const loc = useLocation();
      return (
        <div>
          <span data-testid="path">{loc.pathname}</span>
          <button type="button" onClick={() => navigate("/ui/other")}>
            Go other
          </button>
          <button type="button" onClick={() => navigate(-1)}>
            Go back
          </button>
        </div>
      );
    }

    wrapper(
      <Routes>
        <Route path="/ui" element={<AppShell />}>
          <Route index element={<RouteControls />} />
          <Route path="other" element={<RouteControls />} />
        </Route>
      </Routes>,
      "/ui",
    );

    // Open mobile sidebar on /ui, navigate to /ui/other (closes it), then go Back.
    await userEvent.click(await screen.findByRole("button", { name: "Open activity sidebar" }));
    expect(screen.getByRole("button", { name: "Close activity sidebar" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Go other" }));
    expect(screen.getByTestId("path")).toHaveTextContent("/ui/other");
    expect(screen.queryByRole("button", { name: "Close activity sidebar" })).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: "Go back" }));
    expect(screen.getByTestId("path")).toHaveTextContent("/ui");
    expect(screen.queryByRole("button", { name: "Close activity sidebar" })).toBeNull();

    // Open New Capsule dialog on /ui, navigate away (closes it), then go Back.
    await openMeridianLauncher();
    expect(screen.getByRole("dialog", { name: "New Capsule" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Go other" }));
    expect(screen.queryByRole("dialog", { name: "New Capsule" })).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: "Go back" }));
    expect(screen.getByTestId("path")).toHaveTextContent("/ui");
    expect(screen.queryByRole("dialog", { name: "New Capsule" })).toBeNull();
  });
});
