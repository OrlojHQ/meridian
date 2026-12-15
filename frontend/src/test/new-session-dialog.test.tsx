import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { Capabilities, Capsule, Project, Thread } from "../api/generated/types.gen";
import { MakeLeadDialog } from "../components/MakeLeadDialog";
import { NewSessionDialog } from "../components/NewSessionDialog";

const project: Project = {
  id: "project-1",
  name: "testing",
  harnessImages: [{ name: "opencode", imageReference: "example.test/opencode:v1" }],
  createdAt: "2026-11-11T00:00:00Z",
  updatedAt: "2026-11-11T00:00:00Z",
  resourceVersion: 1,
};
const capabilities: Capabilities = {
  providerVersion: "docker/v1", isolation: "container" as const,
  attach: true,
  run: true,
  structured: true,
  git: false,
  pause: false,
  snapshot: false,
  clone: false,
  browse: false,
  delivery: false,
  preview: false,
  resourceMetrics: false,
  harnessImages: project.harnessImages,
};
const capsule: Capsule = {
  id: "capsule-new",
  projectId: project.id,
  timelineId: "timeline-new",
  name: "opencode-work",
  state: "Creating",
  desiredState: "Ready",
  restoreComplete: false,
  createdAt: project.createdAt,
  updatedAt: project.updatedAt,
  resourceVersion: 1,
};

function renderDialog(onClose = vi.fn()) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/ui/"]}>
        <Routes>
          <Route
            path="/ui/"
            element={<NewSessionDialog projectId={project.id} onProjectChange={vi.fn()} onClose={onClose} />}
          />
          <Route path="/ui/capsules/:capsuleId" element={<p>Capsule opened</p>} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return onClose;
}

beforeEach(() => {
  vi.spyOn(api, "projects").mockResolvedValue({ items: [project] });
  vi.spyOn(api, "capsules").mockResolvedValue({ items: [] });
  vi.spyOn(api, "board").mockResolvedValue({ items: [], truncated: false });
  vi.spyOn(api, "capabilities").mockResolvedValue(capabilities);
  vi.spyOn(api, "providerConnections").mockResolvedValue({ items: [], enabled: true });
  vi.spyOn(api, "projectConnection").mockResolvedValue({ connectionId: "" });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("New Capsule dialog", () => {
  it("explains the Thread requirement and lets CLI start without a saved connection", async () => {
    const create = vi.spyOn(api, "createCapsule").mockResolvedValue(capsule);
    const spawn = vi.spyOn(api, "createProjectThread");
    const grant = vi.spyOn(api, "grantConnection");
    renderDialog();

    const start = await screen.findByRole("button", { name: "Start" });
    await waitFor(() => expect(start).toHaveAccessibleDescription(/Thread mode needs a provider connection/));
    expect(start).toBeDisabled();
    expect(screen.getByText(/switch to CLI to sign in inside OpenCode/)).toBeInTheDocument();
    expect(spawn).not.toHaveBeenCalled();

    await userEvent.click(screen.getByRole("tab", { name: "CLI" }));
    expect(start).toBeEnabled();
    expect(screen.queryByRole("link", { name: "Connect a provider" })).not.toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Project" })).not.toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Harness" })).toHaveTextContent("OpenCode");
    await userEvent.click(start);
    expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
    expect(create).toHaveBeenCalledWith(project.id, expect.stringMatching(/^opencode-/), "opencode");
    expect(grant).not.toHaveBeenCalled();
    expect(spawn).not.toHaveBeenCalled();
  });

  it("starts a Thread with a compatible connection", async () => {
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true,
      items: [{
        id: "connection-1", name: "OpenAI", provider: "openai", revoked: false,
        createdAt: project.createdAt, resourceVersion: 1,
      }],
    });
    vi.mocked(api.projectConnection).mockResolvedValue({ connectionId: "connection-1" });
    const spawn = vi.spyOn(api, "createProjectThread").mockResolvedValue({
      id: "intent-1", projectId: project.id, capsuleId: capsule.id, capsuleName: "new-task", threadId: "thread-1",
      runId: "run-1", messageId: "message-1", harness: "opencode", state: "provisioning",
      createdAt: project.createdAt, updatedAt: project.updatedAt, resourceVersion: 1,
    });
    const onClose = renderDialog();

    expect(await screen.findByRole("dialog", { name: "New Capsule" })).toBeInTheDocument();
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();
    const harness = await screen.findByRole("combobox", { name: "Harness" });
    expect(harness).toHaveTextContent("OpenCode");
    expect(harness).toHaveAttribute("aria-expanded", "false");
    await waitFor(() => expect(screen.getByRole("button", { name: "Start" })).toBeEnabled());
    harness.focus();
    await userEvent.keyboard("{Enter}");
    expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
    // The Thread starts without a first message.
    expect(spawn).toHaveBeenCalledWith(project.id, "opencode", "", undefined, undefined);
    expect(onClose).toHaveBeenCalled();
    // Without coordination support there is no lead option.
    expect(screen.queryByRole("checkbox", { name: "Lead agent with subagents" })).not.toBeInTheDocument();
  });

  it("starts a lead Thread with fixed limits and optional spawn approval", async () => {
    vi.mocked(api.capabilities).mockResolvedValue({
      ...capabilities,
      coordination: { supported: true, maxDepth: 1, maxDescendants: 8 },
    });
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true,
      items: [{
        id: "connection-1", name: "OpenAI", provider: "openai", revoked: false,
        createdAt: project.createdAt, resourceVersion: 1,
      }],
    });
    vi.mocked(api.projectConnection).mockResolvedValue({ connectionId: "connection-1" });
    const spawn = vi.spyOn(api, "createProjectThread").mockResolvedValue({
      id: "intent-1", projectId: project.id, capsuleId: capsule.id, capsuleName: "lead", threadId: "thread-1",
      runId: "run-1", messageId: "message-1", harness: "opencode", state: "provisioning",
      createdAt: project.createdAt, updatedAt: project.updatedAt, resourceVersion: 1,
    });
    renderDialog();

    const lead = await screen.findByRole("checkbox", { name: "Lead agent with subagents" });
    // New Threads lead by default.
    expect(lead).toBeChecked();
    // No numbers to guess: the daemon keeps its own limits.
    expect(screen.queryByRole("spinbutton")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("checkbox", { name: "Approve each subagent spawn" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Start" }));
    expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
    expect(spawn).toHaveBeenCalledWith(project.id, "opencode", "", undefined, {
      maxChildren: 16, maxDescendants: 16, spawnApproval: "operator",
    });
  });

  it("checks every structured project harness and sends only an unticked list", async () => {
    const packs = [
      { name: "opencode", imageReference: "example.test/opencode:v1" },
      { name: "pi", imageReference: "example.test/pi:v1" },
      { name: "dsh", imageReference: "example.test/dsh:v1" },
      { name: "grok", imageReference: "example.test/grok:v1" },
    ];
    vi.mocked(api.projects).mockResolvedValue({ items: [{ ...project, harnessImages: packs }] });
    vi.mocked(api.capabilities).mockResolvedValue({
      ...capabilities,
      coordination: { supported: true, maxDepth: 1, maxDescendants: 8 },
      harnessImages: [
        { ...packs[0], interactionModes: ["native", "structured"] },
        { ...packs[1], interactionModes: ["native"] },
        { ...packs[2], interactionModes: ["structured"] },
        { ...packs[3], interactionModes: ["native", "structured"] },
      ],
    });
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true,
      items: [{
        id: "connection-1", name: "OpenAI", provider: "openai", revoked: false,
        createdAt: project.createdAt, resourceVersion: 1,
      }],
    });
    vi.mocked(api.projectConnection).mockResolvedValue({ connectionId: "connection-1" });
    const spawn = vi.spyOn(api, "createProjectThread").mockResolvedValue({
      id: "intent-1", projectId: project.id, capsuleId: capsule.id, capsuleName: "lead", threadId: "thread-1",
      runId: "run-1", messageId: "message-1", harness: "opencode", state: "provisioning",
      createdAt: project.createdAt, updatedAt: project.updatedAt, resourceVersion: 1,
    });
    renderDialog();

    const openCode = await screen.findByRole("checkbox", { name: "OpenCode" });
    expect(openCode).toBeChecked();
    expect(openCode).toBeDisabled();
    expect(screen.getByRole("checkbox", { name: "DeepSeek Harness" })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: "Grok Build" })).toBeChecked();
    expect(screen.queryByRole("checkbox", { name: "Pi" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("checkbox", { name: "DeepSeek Harness" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Start" }));
    expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
    expect(spawn).toHaveBeenCalledWith(project.id, "opencode", "", undefined, {
      maxChildren: 16,
      maxDescendants: 16,
      allowedHarnesses: ["opencode", "grok"],
    });
  });

  it("leaves allowed harnesses unset when every structured harness stays checked", async () => {
    const packs = [
      { name: "opencode", imageReference: "example.test/opencode:v1" },
      { name: "dsh", imageReference: "example.test/dsh:v1" },
    ];
    vi.mocked(api.projects).mockResolvedValue({ items: [{ ...project, harnessImages: packs }] });
    vi.mocked(api.capabilities).mockResolvedValue({
      ...capabilities,
      coordination: { supported: true, maxDepth: 1, maxDescendants: 8 },
      harnessImages: packs.map((pack) => ({ ...pack, interactionModes: ["structured" as const] })),
    });
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true,
      items: [{
        id: "connection-1", name: "OpenAI", provider: "openai", revoked: false,
        createdAt: project.createdAt, resourceVersion: 1,
      }],
    });
    vi.mocked(api.projectConnection).mockResolvedValue({ connectionId: "connection-1" });
    const spawn = vi.spyOn(api, "createProjectThread").mockResolvedValue({
      id: "intent-1", projectId: project.id, capsuleId: capsule.id, capsuleName: "lead", threadId: "thread-1",
      runId: "run-1", messageId: "message-1", harness: "opencode", state: "provisioning",
      createdAt: project.createdAt, updatedAt: project.updatedAt, resourceVersion: 1,
    });
    renderDialog();

    expect(await screen.findByRole("checkbox", { name: "OpenCode" })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: "DeepSeek Harness" })).toBeChecked();
    await waitFor(() => expect(screen.getByRole("button", { name: "Start" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Start" }));
    expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
    expect(spawn).toHaveBeenCalledWith(project.id, "opencode", "", undefined, {
      maxChildren: 16,
      maxDescendants: 16,
    });
  });

  describe("Make this a lead", () => {
    const leadThread: Thread = {
      id: "thread-1",
      capsuleId: capsule.id,
      state: "active",
      harness: "opencode",
      protocol: "meridian.adapter.v1",
      structuredSupported: true,
      encryptedAtRest: true,
      messageCount: 1,
      encryptedBytes: 20,
      createdAt: project.createdAt,
      updatedAt: project.updatedAt,
      resourceVersion: 4,
    };

    function renderLead() {
      const client = new QueryClient({
        defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
      });
      render(
        <QueryClientProvider client={client}>
          <MakeLeadDialog thread={leadThread} onClose={vi.fn()} onDone={vi.fn()} />
        </QueryClientProvider>,
      );
    }

    it("checks every structured project harness and sends only an unticked list", async () => {
      const packs = [
        { name: "opencode", imageReference: "example.test/opencode:v1" },
        { name: "pi", imageReference: "example.test/pi:v1" },
        { name: "dsh", imageReference: "example.test/dsh:v1" },
      ];
      vi.mocked(api.projects).mockResolvedValue({ items: [{ ...project, harnessImages: packs }] });
      vi.mocked(api.capabilities).mockResolvedValue({
        ...capabilities,
        harnessImages: [
          { ...packs[0], interactionModes: ["native", "structured"] },
          { ...packs[1], interactionModes: ["native"] },
          { ...packs[2], interactionModes: ["structured"] },
        ],
      });
      vi.spyOn(api, "capsule").mockResolvedValue({ ...capsule, projectId: project.id });
      const makeLead = vi.spyOn(api, "makeThreadLead").mockResolvedValue({
        thread: { ...leadThread, coordinationGrantId: "grant-1", resourceVersion: 5 },
        restarted: false,
        grant: {
          id: "grant-1", projectId: project.id, rootThreadId: leadThread.id, rootCapsuleId: capsule.id,
          state: "active", spawnApproval: "auto", maxDepth: 1, maxChildren: 16, maxDescendants: 16,
          maxLiveCapsules: 4, maxMessagesPerLink: 50, allowedHarnesses: ["opencode"],
          lastOperatorAt: project.createdAt, unattendedLimitSeconds: 86400, lapsesAt: project.createdAt,
          onDeadline: "cancel_and_pause", archiveAfterSeconds: 3600, descendantsCreated: 0,
          spawnsInWindow: 0, createdAt: project.createdAt, updatedAt: project.updatedAt, resourceVersion: 1,
        },
      });
      renderLead();
      const dialog = await screen.findByRole("dialog", { name: "Make this a lead" });
      const openCode = await within(dialog).findByRole("checkbox", { name: "OpenCode" });
      expect(openCode).toBeChecked();
      expect(openCode).toBeDisabled();
      expect(within(dialog).getByRole("checkbox", { name: "DeepSeek Harness" })).toBeChecked();
      expect(within(dialog).queryByRole("checkbox", { name: "Pi" })).not.toBeInTheDocument();
      await userEvent.click(within(dialog).getByRole("checkbox", { name: "DeepSeek Harness" }));
      await userEvent.click(within(dialog).getByRole("button", { name: "Make lead" }));
      expect(makeLead).toHaveBeenCalledWith(leadThread.id, leadThread.resourceVersion, {
        maxChildren: 16,
        maxDescendants: 16,
        allowedHarnesses: ["opencode"],
      });
    });
  });

describe("Include Project notes", () => {
    const notes = (notesDelivery: "all_threads" | "leads_only" | "off") => ({
      items: [], liveCount: 0, totalBytes: 0, maxNotes: 32, maxBytes: 131072,
      notesDelivery, settingsVersion: 1, pendingProposals: 0,
    });
    const ready = (coordination: boolean) => {
      if (coordination) {
        vi.mocked(api.capabilities).mockResolvedValue({
          ...capabilities,
          coordination: { supported: true, maxDepth: 1, maxDescendants: 8 },
        });
      }
      vi.mocked(api.providerConnections).mockResolvedValue({
        enabled: true,
        items: [{
          id: "connection-1", name: "OpenAI", provider: "openai", revoked: false,
          createdAt: project.createdAt, resourceVersion: 1,
        }],
      });
      vi.mocked(api.projectConnection).mockResolvedValue({ connectionId: "connection-1" });
      return vi.spyOn(api, "createProjectThread").mockResolvedValue({
        id: "intent-1", projectId: project.id, capsuleId: capsule.id, capsuleName: "new", threadId: "thread-1",
        runId: "run-1", messageId: "message-1", harness: "opencode", state: "provisioning",
        createdAt: project.createdAt, updatedAt: project.updatedAt, resourceVersion: 1,
      });
    };

    it("defaults on for every Thread and sends nothing when kept", async () => {
      vi.spyOn(api, "projectNotes").mockResolvedValue(notes("all_threads"));
      const spawn = ready(false);
      renderDialog();
      expect(await screen.findByRole("checkbox", { name: "Include Project notes" })).toBeChecked();
      await waitFor(() => expect(screen.getByRole("button", { name: "Start" })).toBeEnabled());
      await userEvent.click(screen.getByRole("button", { name: "Start" }));
      expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
      expect(spawn).toHaveBeenCalledWith(project.id, "opencode", "", undefined, undefined);
    });

    it("follows leads_only for a plain Thread and sends the operator's change", async () => {
      vi.spyOn(api, "projectNotes").mockResolvedValue(notes("leads_only"));
      const spawn = ready(true);
      renderDialog();
      const include = await screen.findByRole("checkbox", { name: "Include Project notes" });
      // Leads receive notes under leads_only.
      expect(include).toBeChecked();
      await userEvent.click(screen.getByRole("checkbox", { name: "Lead agent with subagents" }));
      expect(include).not.toBeChecked();
      await userEvent.click(include);
      await waitFor(() => expect(screen.getByRole("button", { name: "Start" })).toBeEnabled());
      await userEvent.click(screen.getByRole("button", { name: "Start" }));
      expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
      expect(spawn).toHaveBeenCalledWith(project.id, "opencode", "", undefined, undefined, undefined, true);
    });

    it("is not offered when the Project delivers notes to no Thread", async () => {
      const list = vi.spyOn(api, "projectNotes").mockResolvedValue(notes("off"));
      ready(false);
      renderDialog();
      await screen.findByRole("combobox", { name: "Harness" });
      await waitFor(() => expect(list).toHaveBeenCalled());
      expect(screen.queryByRole("checkbox", { name: "Include Project notes" })).not.toBeInTheDocument();
    });
  });

  it("chooses a harness from the dropdown with the keyboard", async () => {
    const packs = [
      { name: "opencode", imageReference: "example.test/opencode:v1" },
      { name: "pi", imageReference: "example.test/pi:v1" },
    ];
    vi.mocked(api.projects).mockResolvedValue({ items: [{ ...project, harnessImages: packs }] });
    vi.mocked(api.capabilities).mockResolvedValue({ ...capabilities, harnessImages: packs });
    renderDialog();

    const harness = await screen.findByRole("combobox", { name: "Harness" });
    expect(harness).toHaveTextContent("OpenCode");
    harness.focus();
    await userEvent.keyboard("{ArrowDown}");
    const list = screen.getByRole("listbox", { name: "Harness" });
    const openCode = within(list).getByRole("option", { name: "OpenCode" });
    expect(openCode).toHaveAttribute("aria-selected", "true");
    expect(openCode.querySelector(".harness-mark")).toHaveClass("harness-mark-md");
    expect(openCode.querySelector(".harness-logo")).not.toHaveClass("harness-select-check");
    expect(openCode.querySelector(":scope > .harness-select-check")).toBeInTheDocument();
    expect(within(list).getByRole("option", { name: "Pi" })).toHaveAttribute("aria-selected", "false");
    const pi = within(list).getByRole("option", { name: "Pi" });
    pi.scrollIntoView = vi.fn();
    await userEvent.keyboard("{End}");
    expect(harness).toHaveAttribute("aria-activedescendant", pi.id);
    expect(pi.scrollIntoView).toHaveBeenCalledWith({ block: "nearest" });
    await userEvent.keyboard("{Home}");
    expect(harness).toHaveAttribute("aria-activedescendant", openCode.id);
    await userEvent.keyboard("{ArrowDown}{Escape}");
    expect(screen.queryByRole("listbox", { name: "Harness" })).not.toBeInTheDocument();
    expect(harness).toHaveTextContent("OpenCode");
    expect(harness).toHaveFocus();

    harness.focus();
    await userEvent.keyboard("p");
    expect(harness).toHaveTextContent("Pi");
    await userEvent.keyboard("{ArrowDown}{ArrowDown}{Enter}");
    expect(harness).toHaveTextContent("OpenCode");
    expect(screen.queryByRole("listbox", { name: "Harness" })).not.toBeInTheDocument();
    await userEvent.click(harness);
    await userEvent.click(screen.getByRole("option", { name: "Pi" }));
    expect(harness).toHaveFocus();
  });

  it("asks which Project only when none is current, recent first", async () => {
    const older = { ...project, id: "project-old", name: "Older", updatedAt: "2026-01-01T00:00:00Z" };
    const newer = { ...project, id: "project-new", name: "Newer", updatedAt: "2026-11-01T00:00:00Z" };
    vi.mocked(api.projects).mockResolvedValue({ items: [older, newer] });
    const onProjectChange = vi.fn();
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <NewSessionDialog projectId="" onProjectChange={onProjectChange} onClose={vi.fn()} />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    const dialog = await screen.findByRole("dialog", { name: "Choose a project" });
    const options = within(dialog).getAllByRole("option");
    expect(options.map((option) => option.textContent)).toEqual(["Newer", "Older"]);
    expect(within(dialog).getByRole("searchbox")).toHaveFocus();
    await userEvent.tab({ shift: true });
    expect(within(dialog).getByRole("button", { name: "Close new Capsule" })).toHaveFocus();
    await userEvent.tab({ shift: true });
    expect(options[1]).toHaveFocus();
    await userEvent.tab();
    expect(within(dialog).getByRole("button", { name: "Close new Capsule" })).toHaveFocus();
    await userEvent.type(within(dialog).getByRole("searchbox"), "old");
    expect(within(dialog).getAllByRole("option")).toHaveLength(1);
    await userEvent.keyboard("{Enter}");
    expect(onProjectChange).toHaveBeenCalledWith("project-old");
  });

  it("starts a Grok Build Thread from a Cursor default when another connection is usable", async () => {
    const grok = { name: "grok", imageReference: "example.test/grok:v1" };
    vi.mocked(api.projects).mockResolvedValue({ items: [{ ...project, harnessImages: [grok] }] });
    vi.mocked(api.capabilities).mockResolvedValue({ ...capabilities, harnessImages: [grok] });
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true,
      items: [
        {
          id: "cursor-account", name: "Cursor", provider: "cursor", credentialKind: "oauth",
          account: "dev@example.com", revoked: false, createdAt: project.createdAt, resourceVersion: 1,
        },
        {
          id: "cursor-key", name: "Cursor key", provider: "cursor",
          account: "dev@example.com", revoked: false, createdAt: project.createdAt, resourceVersion: 1,
        },
      ],
    });
    vi.spyOn(api, "profile").mockResolvedValue({
      gitName: "", gitEmail: "", capsuleGitHubAccess: true, capsuleAutoApproveTools: true,
      defaultConnections: { grok: "cursor-key" }, setups: [], resourceVersion: 1,
    });
    const grant = vi.spyOn(api, "grantConnection").mockResolvedValue({ connectionId: "cursor-key" });
    const spawn = vi.spyOn(api, "createProjectThread").mockResolvedValue({
      id: "intent-1", projectId: project.id, capsuleId: capsule.id, capsuleName: "new-task", threadId: "thread-1",
      runId: "run-1", messageId: "message-1", harness: "grok", state: "provisioning",
      createdAt: project.createdAt, updatedAt: project.updatedAt, resourceVersion: 1,
    });
    renderDialog();

    expect(await screen.findByRole("combobox", { name: "Harness" })).toHaveTextContent("Grok Build");
    const start = await screen.findByRole("button", { name: "Start" });
    await waitFor(() => expect(start).toBeEnabled());
    expect(screen.queryByRole("link", { name: "Connect a provider" })).not.toBeInTheDocument();
    await userEvent.click(start);
    expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
    expect(grant).toHaveBeenCalledWith(project.id, "grok", "cursor-key");
    expect(spawn).toHaveBeenCalledWith(project.id, "grok", "", undefined, undefined);
  });

  it("starts a Grok Build Thread from a Cursor sign-in default ahead of another provider", async () => {
    const grok = { name: "grok", imageReference: "example.test/grok:v1" };
    vi.mocked(api.projects).mockResolvedValue({ items: [{ ...project, harnessImages: [grok] }] });
    vi.mocked(api.capabilities).mockResolvedValue({ ...capabilities, harnessImages: [grok] });
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true,
      items: [
        {
          id: "cursor-account", name: "Cursor", provider: "cursor", credentialKind: "oauth",
          revoked: false, createdAt: project.createdAt, resourceVersion: 1,
        },
        {
          id: "xai-key", name: "xAI", provider: "xai",
          revoked: false, createdAt: project.createdAt, resourceVersion: 1,
        },
      ],
    });
    vi.spyOn(api, "profile").mockResolvedValue({
      gitName: "", gitEmail: "", capsuleGitHubAccess: true, capsuleAutoApproveTools: true,
      defaultConnections: { grok: "cursor-account" }, setups: [], resourceVersion: 1,
    });
    const grant = vi.spyOn(api, "grantConnection").mockResolvedValue({ connectionId: "cursor-account" });
    vi.spyOn(api, "createProjectThread").mockResolvedValue({
      id: "intent-1", projectId: project.id, capsuleId: capsule.id, capsuleName: "new-task", threadId: "thread-1",
      runId: "run-1", messageId: "message-1", harness: "grok", state: "provisioning",
      createdAt: project.createdAt, updatedAt: project.updatedAt, resourceVersion: 1,
    });
    renderDialog();

    await waitFor(() => expect(screen.getByRole("button", { name: "Start" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Start" }));
    expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
    expect(grant).toHaveBeenCalledWith(project.id, "grok", "cursor-account");
  });

  it.each([
    ["cursor-account", "Cursor"],
    ["xai-key", "xAI"],
  ])("authorizes the chosen Grok Build connection %s before starting, keeping launch options", async (id, name) => {
    const grok = { name: "grok", imageReference: "example.test/grok:v1" };
    vi.mocked(api.projects).mockResolvedValue({ items: [{ ...project, harnessImages: [grok] }] });
    vi.mocked(api.capabilities).mockResolvedValue({
      ...capabilities, harnessImages: [grok],
      coordination: { supported: true, maxDepth: 1, maxDescendants: 8 },
    });
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true,
      items: [
        {
          id: "cursor-account", name: "Cursor", provider: "cursor", credentialKind: "oauth",
          account: "work@example.test", revoked: false, createdAt: project.createdAt, resourceVersion: 1,
        },
        {
          id: "xai-key", name: "xAI", provider: "xai",
          revoked: false, createdAt: project.createdAt, resourceVersion: 1,
        },
        {
          id: "revoked", name: "Revoked", provider: "xai",
          revoked: true, createdAt: project.createdAt, resourceVersion: 1,
        },
        {
          id: "unrelated", name: "Unrelated", provider: "openai",
          revoked: false, createdAt: project.createdAt, resourceVersion: 1,
        },
      ],
    });
    vi.spyOn(api, "profile").mockResolvedValue({
      gitName: "", gitEmail: "", capsuleGitHubAccess: true, capsuleAutoApproveTools: true,
      defaultConnections: {}, setups: [], resourceVersion: 0,
    });
    const grant = vi.spyOn(api, "grantConnection").mockResolvedValue({ connectionId: id });
    const spawn = vi.spyOn(api, "createProjectThread").mockResolvedValue({
      id: "intent-1", projectId: project.id, capsuleId: capsule.id, capsuleName: "new-task", threadId: "thread-1",
      runId: "run-1", messageId: "message-1", harness: "grok", state: "provisioning",
      createdAt: project.createdAt, updatedAt: project.updatedAt, resourceVersion: 1,
    });
    renderDialog();

    const picker = await screen.findByRole("combobox", { name: "Provider connection" });
    const start = screen.getByRole("button", { name: "Start" });
    expect(start).toHaveAccessibleDescription(/Choose a connection for testing/);
    expect(start).toBeDisabled();
    expect(screen.queryByRole("link", { name: "Connect a provider" })).toBeNull();
    expect(within(picker).getAllByRole("option")).toHaveLength(3);
    expect(picker).toHaveTextContent("work@example.test");
    await userEvent.click(screen.getByRole("checkbox", { name: "Approve each subagent spawn" }));
    await userEvent.selectOptions(picker, id);
    expect(picker).toHaveAccessibleDescription(`Start will authorize ${name} for Grok Build in testing.`);
    expect(start).toBeEnabled();
    await userEvent.keyboard("{Enter}");
    expect(grant).not.toHaveBeenCalled();
    await userEvent.click(start);
    expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
    expect(grant).toHaveBeenCalledExactlyOnceWith(project.id, "grok", id);
    expect(grant).toHaveBeenCalledBefore(spawn);
    expect(spawn).toHaveBeenCalledWith(project.id, "grok", "", undefined, {
      maxChildren: 16, maxDescendants: 16, spawnApproval: "operator",
    });
  });

  it("distinguishes Claude connections with identical display names", async () => {
    const claude = { name: "claude", imageReference: "example.test/claude:v1" };
    vi.mocked(api.projects).mockResolvedValue({ items: [{ ...project, harnessImages: [claude] }] });
    vi.mocked(api.capabilities).mockResolvedValue({ ...capabilities, harnessImages: [claude] });
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true,
      items: ["first", "second"].map((id) => ({
        id, name: "Claude", provider: "anthropic" as const, credentialKind: "oauth" as const,
        revoked: false, createdAt: project.createdAt, resourceVersion: 1,
      })),
    });
    vi.spyOn(api, "profile").mockResolvedValue({
      gitName: "", gitEmail: "", capsuleGitHubAccess: true, capsuleAutoApproveTools: true,
      defaultConnections: {}, setups: [], resourceVersion: 0,
    });
    renderDialog();
    const picker = await screen.findByRole("combobox", { name: "Provider connection" });
    expect(within(picker).getByRole("option", { name: /Claude account · first/ })).toHaveValue("first");
    expect(within(picker).getByRole("option", { name: /Claude account · second/ })).toHaveValue("second");
  });

  it("requires an explicit replacement for an expired Codex grant, even with only one alternative", async () => {
    const codex = { name: "codex", imageReference: "example.test/codex:v1" };
    vi.mocked(api.projects).mockResolvedValue({ items: [{ ...project, harnessImages: [codex] }] });
    vi.mocked(api.capabilities).mockResolvedValue({ ...capabilities, harnessImages: [codex] });
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true,
      items: [
        { id: "old", name: "My plan", provider: "chatgpt", needsSignIn: true,
          revoked: false, createdAt: project.createdAt, resourceVersion: 1 },
        { id: "new", name: "Work", provider: "openai",
          revoked: false, createdAt: project.createdAt, resourceVersion: 1 },
      ],
    });
    vi.mocked(api.projectConnection).mockResolvedValue({ connectionId: "old" });
    const grant = vi.spyOn(api, "grantConnection").mockRejectedValue(new Error("offline"));
    const spawn = vi.spyOn(api, "createProjectThread");
    renderDialog();

    const picker = await screen.findByRole("combobox", { name: "Provider connection" });
    const start = screen.getByRole("button", { name: "Start" });
    expect(picker).toHaveValue("");
    expect(picker).toHaveAccessibleDescription(/Sign-in expired for My plan/);
    expect(within(picker).queryByRole("option", { name: /My plan/ })).toBeNull();
    expect(screen.getByRole("link", { name: "Sign in again" })).toBeInTheDocument();
    expect(start).toBeDisabled();
    expect(grant).not.toHaveBeenCalled();
    await userEvent.selectOptions(picker, "new");
    expect(picker).toHaveAccessibleDescription(/authorize Work.*replacing My plan/);
    await userEvent.click(start);
    expect(await screen.findByRole("alert")).toBeInTheDocument();
    expect(picker).toHaveValue("new");
    expect(grant).toHaveBeenCalledExactlyOnceWith(project.id, "codex", "new");
    expect(spawn).not.toHaveBeenCalled();
  });

  it("does not replace an unknown Project grant on a lookup error", async () => {
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true, items: [{ id: "one", name: "Work", provider: "openai",
        revoked: false, createdAt: project.createdAt, resourceVersion: 1 }],
    });
    vi.mocked(api.projectConnection).mockRejectedValueOnce(new Error("offline")).mockResolvedValue({ connectionId: "one" });
    const grant = vi.spyOn(api, "grantConnection");
    renderDialog();
    await screen.findByText(/Could not check this Project/);
    const start = screen.getByRole("button", { name: "Start" });
    expect(start).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText(/testing already uses Work/)).toBeInTheDocument();
    expect(start).toBeEnabled();
    expect(api.providerConnections).toHaveBeenCalledTimes(1);
    expect(grant).not.toHaveBeenCalled();
  });

  it("retries both failed provider lookups with one click", async () => {
    vi.mocked(api.providerConnections).mockRejectedValueOnce(new Error("offline")).mockResolvedValue({
      enabled: true, items: [{ id: "one", name: "Work", provider: "openai",
        revoked: false, createdAt: project.createdAt, resourceVersion: 1 }],
    });
    vi.mocked(api.projectConnection).mockRejectedValueOnce(new Error("offline")).mockResolvedValue({ connectionId: "one" });
    const grant = vi.spyOn(api, "grantConnection");
    renderDialog();
    const retry = await screen.findByRole("button", { name: "Try again" });
    const start = screen.getByRole("button", { name: "Start" });
    expect(start).toBeDisabled();
    expect(api.projectConnection).toHaveBeenCalledTimes(1);
    await userEvent.click(retry);
    expect(api.providerConnections).toHaveBeenCalledTimes(2);
    expect(api.projectConnection).toHaveBeenCalledTimes(2);
    expect(await screen.findByText(/testing already uses Work/)).toBeInTheDocument();
    expect(start).toBeEnabled();
    expect(grant).not.toHaveBeenCalled();
  });

  it("does not treat a Cursor connection as a provider for another harness", async () => {
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true,
      items: [
        {
          id: "cursor-account", name: "Cursor", provider: "cursor", credentialKind: "oauth",
          revoked: false, createdAt: project.createdAt, resourceVersion: 1,
        },
        {
          id: "cursor-key", name: "Cursor key", provider: "cursor",
          revoked: false, createdAt: project.createdAt, resourceVersion: 1,
        },
      ],
    });
    vi.spyOn(api, "profile").mockResolvedValue({
      gitName: "", gitEmail: "", capsuleGitHubAccess: true, capsuleAutoApproveTools: true,
      defaultConnections: { opencode: "cursor-account", grok: "cursor-account" }, setups: [], resourceVersion: 1,
    });
    renderDialog();

    const start = await screen.findByRole("button", { name: "Start" });
    await waitFor(() => expect(start).toHaveAccessibleDescription(/Thread mode needs a provider connection/));
    expect(start).toBeDisabled();
    expect(screen.getByRole("combobox", { name: "Harness" })).toHaveTextContent("OpenCode");
  });

  it("keeps a Project grant ahead of the profile default", async () => {
    const grok = { name: "grok", imageReference: "example.test/grok:v1" };
    vi.mocked(api.projects).mockResolvedValue({ items: [{ ...project, harnessImages: [grok] }] });
    vi.mocked(api.capabilities).mockResolvedValue({ ...capabilities, harnessImages: [grok] });
    vi.mocked(api.providerConnections).mockResolvedValue({
      enabled: true,
      items: [
        {
          id: "cursor-account", name: "Cursor", provider: "cursor", credentialKind: "oauth",
          revoked: false, createdAt: project.createdAt, resourceVersion: 1,
        },
        {
          id: "xai-key", name: "xAI", provider: "xai",
          revoked: false, createdAt: project.createdAt, resourceVersion: 1,
        },
      ],
    });
    vi.mocked(api.projectConnection).mockResolvedValue({ connectionId: "xai-key" });
    vi.spyOn(api, "profile").mockResolvedValue({
      gitName: "", gitEmail: "", capsuleGitHubAccess: true, capsuleAutoApproveTools: true,
      defaultConnections: { grok: "cursor-account" }, setups: [], resourceVersion: 1,
    });
    const grant = vi.spyOn(api, "grantConnection");
    const spawn = vi.spyOn(api, "createProjectThread").mockResolvedValue({
      id: "intent-1", projectId: project.id, capsuleId: capsule.id, capsuleName: "new-task", threadId: "thread-1",
      runId: "run-1", messageId: "message-1", harness: "grok", state: "provisioning",
      createdAt: project.createdAt, updatedAt: project.updatedAt, resourceVersion: 1,
    });
    renderDialog();

    await waitFor(() => expect(screen.getByRole("button", { name: "Start" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Start" }));
    expect(await screen.findByText("Capsule opened")).toBeInTheDocument();
    expect(grant).not.toHaveBeenCalled();
    expect(spawn).toHaveBeenCalledWith(project.id, "grok", "", undefined, undefined);
  });

  it("allows a terminal-only harness without a provider even when Thread is the initial preference", async () => {
    vi.mocked(api.capabilities).mockResolvedValue({
      ...capabilities,
      harnessImages: [{ ...project.harnessImages![0]!, interactionModes: ["native"] }],
    });
    renderDialog();

    await waitFor(() => expect(screen.getByRole("tab", { name: "CLI" })).toHaveAttribute("aria-selected", "true"));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start" })).toBeEnabled());
    expect(screen.queryByRole("link", { name: "Connect a provider" })).not.toBeInTheDocument();
  });
});
