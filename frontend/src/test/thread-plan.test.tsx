import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { Thread, ThreadBlock } from "../api/generated/types.gen";
import { ThreadConversation } from "../components/ThreadConversation";
import { ThreadPlanCard } from "../components/ThreadPlanCard";
import { buildThreadChat } from "../components/threadChat";
import {
  formatElapsed,
  parsePlanFromChecklist,
  parsePlanFromToolInput,
} from "../components/threadPlan";
import { transcript } from "./threadFixtures";

const thread: Thread = {
  id: "thread-plan-1",
  capsuleId: "capsule-plan-1",
  harness: "agy",
  state: "active",
  currentRunId: "run-1",
  currentRunState: "Running",
  encryptedAtRest: true,
  messageCount: 0,
  encryptedBytes: 0,
  createdAt: "2026-11-28T00:00:00Z",
  updatedAt: "2026-11-28T00:00:00Z",
  resourceVersion: 1,
};

function renderConversation(blocks: ThreadBlock[], overrides: Partial<Thread> = {}) {
  vi.spyOn(api, "harnessProfiles").mockResolvedValue({ items: [] });
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <ThreadConversation
          thread={{ ...thread, ...overrides }}
          blocks={blocks}
          raw={false}
          canCompose
          stopPending={false}
          onRefresh={async () => undefined}
        />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("threadPlan parsing and formatting", () => {
  it("parses ACP/Codex checklists with all statuses and truncation footer", () => {
    const plan = parsePlanFromChecklist(
      "[x] Inspect branch\n[~] Create commit\n[ ] Open PR\n[-] Skip lint\n[!] Broken step\n… 2 more\n",
    );
    expect(plan).toEqual({
      steps: [
        { title: "Inspect branch", status: "completed" },
        { title: "Create commit", status: "in_progress" },
        { title: "Open PR", status: "pending" },
        { title: "Skip lint", status: "skipped" },
        { title: "Broken step", status: "failed" },
      ],
      more: 2,
    });
  });

  it("parses Claude TodoWrite JSON including activeForm", () => {
    const plan = parsePlanFromToolInput(
      "TodoWrite",
      JSON.stringify({
        todos: [
          { content: "Read files", status: "completed" },
          { content: "Edit handler", status: "in_progress", activeForm: "Editing handler" },
          { content: "Run tests", status: "pending" },
        ],
      }),
    );
    expect(plan).toEqual({
      steps: [
        { title: "Read files", status: "completed" },
        { title: "Edit handler", activeTitle: "Editing handler", status: "in_progress" },
        { title: "Run tests", status: "pending" },
      ],
      more: 0,
    });
  });

  it("formats bounded elapsed durations and omits sub-second or stale durations", () => {
    expect(formatElapsed(0)).toBe("");
    expect(formatElapsed(-5)).toBe("");
    expect(formatElapsed(27)).toBe("27s");
    expect(formatElapsed(60)).toBe("1m");
    expect(formatElapsed(72)).toBe("1m 12s");
    expect(formatElapsed(3660)).toBe("1h 1m");
    expect(formatElapsed(90_000)).toBe("");
  });
});

describe("live plan checklist and activity focus in ThreadConversation", () => {
  it("coalesces ACP/Codex plan updates into one live card while running and collapses once idle", async () => {
    const started = new Date(Date.now() - 27_000).toISOString();
    const t = transcript();
    const userBlock = t.user("Ship the PR");
    userBlock.createdAt = started;
    t.status("running");
    t.tool("acp-plan-1", "plan", "0 of 3 done");
    t.result("acp-plan-1", "[~] Inspect branch\n[ ] Commit changes\n[ ] Open PR\n");
    t.tool("acp-plan-2", "plan", "1 of 3 done");
    t.result("acp-plan-2", "[x] Inspect branch\n[~] Commit changes\n[ ] Open PR\n");

    const live = buildThreadChat(t.blocks, "Running");
    expect(live.items.filter((item) => item.kind === "tools")).toHaveLength(0);
    expect(live.livePlan?.steps).toHaveLength(3);
    expect(live.activeFocus).toBe("Commit changes");

    renderConversation(t.blocks);
    const card = await screen.findByRole("region", { name: "Agent steps" });
    expect(within(card).getByText("Inspect branch")).toBeInTheDocument();
    expect(within(card).getByText("Commit changes")).toBeInTheDocument();
    expect(within(card).getByText("Open PR")).toBeInTheDocument();
    const status = screen.getByRole("status");
    expect(status).toHaveTextContent(/^Agent is working\.$/);
    const working = document.querySelector(".chat-working");
    expect(working).toHaveTextContent("Commit changes");
    expect(working).toHaveTextContent(/\d+s/);

    cleanup();

    // Once the turn finishes, the checklist collapses cleanly to a toggle row.
    t.tool("acp-plan-3", "plan", "3 of 3 done");
    t.result("acp-plan-3", "[x] Inspect branch\n[x] Commit changes\n[x] Open PR\n");
    t.final("a1", "Opened the PR.");
    t.status("idle");

    const user = userEvent.setup();
    renderConversation(t.blocks);
    const toggle = await screen.findByRole("button", { name: /3 steps completed/ });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByRole("region", { name: "Agent steps" })).not.toBeInTheDocument();
    await user.click(toggle);
    expect(toggle).toHaveAttribute("aria-expanded", "true");
    const region = screen.getByRole("region", { name: "Agent steps" });
    expect(within(region).getByText("Open PR")).toBeInTheDocument();
    expect(region.closest(".ui-collapse")).toBeTruthy();
  });

  it("draws a step that just completed and keeps an active rail on the in-progress step", () => {
    const plan = {
      steps: [
        { title: "Inspect branch", status: "completed" as const },
        { title: "Commit changes", status: "in_progress" as const },
        { title: "Open PR", status: "pending" as const },
      ],
      more: 0,
    };
    const view = render(<ThreadPlanCard plan={plan} active />);
    expect(document.querySelector(".plan-step.is-just-completed")).toBeNull();
    expect(document.querySelector(".plan-active-rail")).toBeTruthy();
    expect(document.querySelector(".plan-step.is-in-progress")).toHaveTextContent("Commit changes");

    view.rerender(
      <ThreadPlanCard
        plan={{
          steps: [
            { title: "Inspect branch", status: "completed" },
            { title: "Commit changes", status: "completed" },
            { title: "Open PR", status: "in_progress" },
          ],
          more: 0,
        }}
        active
      />,
    );
    expect(document.querySelector(".plan-step.is-just-completed")).toHaveTextContent("Commit changes");
    expect(document.querySelector(".plan-step.is-in-progress")).toHaveTextContent("Open PR");
    expect(document.querySelector(".plan-active-rail")).toBeTruthy();
  });

  it("uses Claude TodoWrite activeForm as the live focus line without showing raw TodoWrite rows", async () => {
    const t = transcript();
    t.user("Fix tests");
    t.status("running");
    t.tool(
      "todo-1",
      "TodoWrite",
      JSON.stringify({
        todos: [
          { content: "Reproduce bug", status: "completed" },
          { content: "Patch parser", status: "in_progress", activeForm: "Patching parser" },
        ],
      }),
    );
    t.result("todo-1", "Todos updated");

    renderConversation(t.blocks);
    expect(await screen.findByRole("region", { name: "Agent steps" })).toBeInTheDocument();
    expect(document.querySelector(".chat-working")).toHaveTextContent("Patching parser");
    expect(screen.queryByText(/TodoWrite/)).not.toBeInTheDocument();
  });

  it("shows the active tool summary when no plan is present and falls back to Working otherwise", () => {
    const t = transcript();
    t.user("Check repo");
    t.status("running");
    t.tool("c1", "bash", "git status --short");

    const withTool = buildThreadChat(t.blocks, "Running");
    expect(withTool.activeFocus).toBe("bash: git status --short");

    t.result("c1", "clean");
    const withoutTool = buildThreadChat(t.blocks, "Running");
    expect(withoutTool.activeFocus).toBeUndefined();
  });
});
