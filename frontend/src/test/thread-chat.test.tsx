import { readFileSync } from "node:fs";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// Vitest's transform does not give this file a file-URL import.meta.url.
// Node still sets import.meta.dirname beside the test.
const styleDirectory = (import.meta as ImportMeta & { dirname: string }).dirname;
const composerCss = readFileSync(`${styleDirectory}/../styles/features.css`, "utf8");

import { api } from "../api/client";
import type { Thread, ThreadBlock } from "../api/generated/types.gen";
import * as threadEvents from "../api/threadEvents";
import {
  filterSlashEntries,
  latestThreadCommands,
  slashQuery,
} from "../components/slashCommands";
import { ThreadConversation } from "../components/ThreadConversation";
import {
  adapterCanSteer,
  composerBusyHint,
  profileAdapterKind,
} from "../components/composerDelivery";
import { buildThreadChat } from "../components/threadChat";
import { latestThreadModels, threadModelSwitches } from "../components/threadModels";
import { safeLinkTarget, safeWorkspaceFileTarget, ThreadMarkdown } from "../components/ThreadMarkdown";
import { ThreadDetail } from "../components/Threads";
import { CapsuleToolsContext, type CapsuleToolsActions } from "../shell/capsuleToolsContext";
import { reportedScreenshotTranscript, transcript } from "./threadFixtures";

const thread: Thread = {
  id: "thread-1",
  capsuleId: "capsule-1",
  state: "active",
  harness: "mock",
  currentRunId: "run-1",
  currentRunState: "Running",
  protocol: "meridian.adapter.v1",
  structuredSupported: true,
  encryptedAtRest: true,
  messageCount: 4,
  encryptedBytes: 120,
  createdAt: "2026-11-07T00:00:00Z",
  updatedAt: "2026-11-07T00:01:00Z",
  resourceVersion: 5,
};

let pushBlock: (block: ThreadBlock) => void = () => undefined;

function installComposerCss() {
  if (document.getElementById("composer-css-under-test")) return;
  const style = document.createElement("style");
  style.id = "composer-css-under-test";
  style.textContent = composerCss;
  document.head.append(style);
}

function renderThread(
  blocks: ThreadBlock[],
  value: Thread = thread,
  capsuleTools?: CapsuleToolsActions,
) {
  vi.spyOn(api, "thread").mockResolvedValue(value);
  // A Thread Capsule: no launcher harness, so Start fresh is offered.
  vi.spyOn(api, "capsule").mockResolvedValue({
    id: value.capsuleId,
    projectId: "project-1",
    timelineId: "timeline-1",
    name: "Workspace",
    state: "Ready",
    desiredState: "Ready",
    restoreComplete: true,
    createdAt: "2026-08-23T00:00:00Z",
    updatedAt: "2026-08-23T00:00:00Z",
    resourceVersion: 1,
  });
  vi.spyOn(api, "threadBlocks").mockResolvedValue({
    items: blocks,
    nextCursor: blocks.at(-1)?.messageSequence ?? 0,
    more: false,
  });
  vi.spyOn(threadEvents, "followThreadBlocks").mockImplementation(
    async (_id, _cursor, signal, onBlock, onStatus) => {
      pushBlock = onBlock;
      onStatus("live");
      await new Promise<void>((resolve) =>
        signal.addEventListener("abort", () => resolve(), { once: true }),
      );
    },
  );
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/ui/threads/thread-1"]}>
        <CapsuleToolsContext.Provider value={capsuleTools}>
          <Routes>
            <Route path="/ui/threads/:threadId" element={<ThreadDetail />} />
          </Routes>
        </CapsuleToolsContext.Provider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  vi.spyOn(api, "harnessProfiles").mockResolvedValue({
    items: [{ name: "mock", structured: true, adapterKind: "mock", protocol: "meridian.adapter.v1", pty: false }],
  });
  vi.spyOn(api, "capsule").mockImplementation(() => new Promise(() => {}));
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("Thread chat model", () => {
  it("turns the reported transcript into plain chat with a working state", () => {
    const chat = buildThreadChat(reportedScreenshotTranscript(), "Running");
    expect(chat.items.map((item) => item.kind)).toEqual(["assistant", "user"]);
    expect(chat.items[0]).toMatchObject({ text: "Hello World!", streaming: false });
    expect(chat.activity).toBe("working");
    expect(buildThreadChat(reportedScreenshotTranscript().slice(0, 4), "Running").activity).toBe(
      "idle",
    );
  });

  it("derives activity from the session and the latest adapter status", () => {
    const t = transcript();
    t.status("running");
    t.status("idle");
    expect(buildThreadChat(t.blocks, "Starting").activity).toBe("starting");
    expect(buildThreadChat(t.blocks, "Running").activity).toBe("idle");
    t.user("go");
    expect(buildThreadChat(t.blocks, "Running").activity).toBe("working");
    expect(buildThreadChat(t.blocks, "Cancelling").activity).toBe("stopping");
    expect(buildThreadChat(t.blocks, "Succeeded").activity).toBe("idle");
    t.permission("perm-1", "Allow?");
    expect(buildThreadChat(t.blocks, "Running").activity).toBe("waiting");
  });

  it("marks unfinished tools of an ended turn as stopped", () => {
    const t = transcript();
    t.user("go");
    t.status("running");
    t.tool("tool-1", "shell", "sleep 100");
    expect(buildThreadChat(t.blocks, "Running").items[1]).toMatchObject({
      calls: [{ state: "running" }],
    });
    t.status("cancelled");
    const ended = buildThreadChat(t.blocks, "Running");
    expect(ended.items[1]).toMatchObject({ calls: [{ state: "interrupted" }] });
    expect(ended.items.at(-1)).toMatchObject({ kind: "notice", text: "Stopped" });
  });

  it("keeps a restarted session's reply apart when the adapter reuses message IDs", () => {
    const t = transcript();
    t.user("fix the test");
    t.delta("mock-message-1", "fix");
    t.final("mock-message-1", "mock:fix the test");
    t.status("failed");
    t.user("run it again");
    t.status("running");
    t.delta("mock-message-1", "run");
    const streaming = buildThreadChat(t.blocks, "Running").items;
    expect(streaming.filter((item) => item.kind === "assistant")).toMatchObject([
      { text: "mock:fix the test", streaming: false },
      { text: "run", streaming: true },
    ]);
    t.final("mock-message-1", "mock:run it again");
    const items = buildThreadChat(t.blocks, "Running").items;
    expect(items.map((item) => item.kind)).toEqual(["user", "assistant", "error", "user", "assistant"]);
    expect(items[1]).toMatchObject({ text: "mock:fix the test" });
    expect(items[4]).toMatchObject({ text: "mock:run it again", streaming: false });
    expect(new Set(items.map((item) => item.key)).size).toBe(items.length);
  });

  it("shows a harness's request retries as one notice that keeps the turn working", () => {
    const t = transcript();
    t.user("tell me a joke");
    t.status("running");
    t.sessionError("provider_retry", "Model request failed: the model provider could not be reached. Retrying, attempt 1 of 10.");
    t.sessionError("provider_retry", "Model request failed: the model provider could not be reached. Retrying, attempt 2 of 10.");
    const retrying = buildThreadChat(t.blocks, "Running");
    expect(retrying.activity).toBe("working");
    expect(retrying.items).toMatchObject([
      { kind: "user" },
      { kind: "notice", text: "Model request failed: the model provider could not be reached. Retrying, attempt 2 of 10." },
    ]);
    t.final("assistant-1", "A joke.");
    t.sessionError("provider_retry", "Model request failed: the provider is overloaded (HTTP 529). Retrying, attempt 1 of 10.");
    expect(buildThreadChat(t.blocks, "Running").items.map((item) => item.kind)).toEqual([
      "user",
      "notice",
      "assistant",
      "notice",
    ]);
  });

  it("matches responses to requests by responseTo, not by order", () => {
    const t = transcript();
    t.permission("perm-1", "First?");
    t.permission("perm-2", "Second?");
    t.permissionResponse("perm-1", "deny");
    const requests = buildThreadChat(t.blocks, "Running").items;
    expect(requests).toMatchObject([
      { kind: "request", actionable: false, request: { id: "perm-1", answer: "deny" } },
      { kind: "request", actionable: true, request: { id: "perm-2" } },
    ]);
  });
});

describe("Thread chat view", () => {
  it("renders the reported transcript without cards, numbers, roles, or statuses", async () => {
    const view = renderThread(reportedScreenshotTranscript());
    const list = await screen.findByRole("list", { name: "Thread transcript" });
    expect(within(list).getByText("Hello World!")).toBeInTheDocument();
    expect(within(list).getByText("prompt").closest(".chat-user")).not.toBeNull();
    expect(list.textContent).not.toMatch(/#\d+\.\d+|Session status|Assistant|idle|running|user ·/);
    expect(within(list).getByText("Working…")).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent("Agent is working.");
    expect(view.container.querySelectorAll(".chat-assistant")).toHaveLength(1);
  });

  it("announces work once, without streaming thought headings or elapsed time", async () => {
    const t = transcript();
    t.status("idle");
    const view = renderThread([...t.blocks]);
    await screen.findByText("No messages yet.");
    const status = screen.getByRole("status");
    expect(status).toBeEmptyDOMElement();
    const changed = vi.fn();
    const observer = new MutationObserver(changed);
    observer.observe(status, { subtree: true, characterData: true, childList: true });
    vi.useFakeTimers();
    const emit = (block: ThreadBlock) => act(async () => {
      pushBlock(block);
      vi.advanceTimersToNextFrame();
    });
    const prompt = t.user("Investigate");
    prompt.createdAt = new Date(Date.now() - 5_000).toISOString();
    await emit(prompt);
    expect(status).toHaveTextContent("Agent is working.");
    const timer = view.container.querySelector(".chat-elapsed");
    expect(timer).toHaveAttribute("aria-hidden", "true");
    expect(timer).toHaveTextContent("5s");
    await act(() => vi.advanceTimersByTimeAsync(5_000));
    expect(timer).toHaveTextContent("10s");
    await emit(t.thoughtDelta("th", "# Inspecting"));
    await emit(t.thoughtDelta("th", " the project"));
    expect(screen.getByRole("button", { name: /Inspecting the project/ })).toBeInTheDocument();
    expect(screen.getByRole("status")).toBe(status);
    expect(status).toHaveTextContent(/^Agent is working\.$/);
    expect(changed).toHaveBeenCalledTimes(1);
    observer.disconnect();
  });

  it("signals only new final replies, once per block, not replay, deltas or idle", async () => {
    const t = transcript();
    t.final("answer", "Earlier reply");
    t.status("idle");
    const view = renderThread([...t.blocks]);
    await screen.findByText("Earlier reply");
    const live = view.container.querySelector('[aria-live="polite"]');
    expect(live).toBeEmptyDOMElement();
    act(() => pushBlock(t.user("Continue")));
    act(() => pushBlock(t.delta("answer", "Partial")));
    await screen.findByText("Partial");
    expect(live).toBeEmptyDOMElement();
    act(() => pushBlock(t.final("answer", "Complete")));
    const signal = await screen.findByText("New reply from the agent.");
    expect(live).toContainElement(signal);
    act(() => pushBlock(t.status("idle")));
    await waitFor(() => expect(screen.getByRole("status")).toBeEmptyDOMElement());
    expect(screen.getByText("New reply from the agent.")).toBe(signal);
    act(() => pushBlock(t.final("answer", "Another reply")));
    await screen.findByText("Another reply");
    expect(screen.getByText("New reply from the agent.")).not.toBe(signal);
  });

  it("streams assistant deltas into one growing message", async () => {
    const t = transcript();
    t.user("hi");
    t.status("running");
    const view = renderThread([...t.blocks]);
    await screen.findByText("hi");
    act(() => pushBlock(t.delta("assistant-1", "Hel")));
    expect(await screen.findByText("Hel")).toBeInTheDocument();
    act(() => pushBlock(t.delta("assistant-1", "lo **there**")));
    await waitFor(() =>
      expect(view.container.querySelector(".chat-assistant")).toHaveTextContent("Hello there"),
    );
    expect(view.container.querySelector(".chat-assistant strong")).toHaveTextContent("there");
    expect(view.container.querySelectorAll(".chat-assistant")).toHaveLength(1);
    act(() => pushBlock(t.final("assistant-1", "Hello there, done.")));
    act(() => pushBlock(t.status("idle")));
    await waitFor(() =>
      expect(view.container.querySelector(".chat-assistant")).toHaveTextContent("Hello there, done."),
    );
    expect(view.container.querySelectorAll(".chat-assistant")).toHaveLength(1);
    expect(screen.queryByText("Working…")).not.toBeInTheDocument();
  });

  it("groups consecutive tool calls into compact rows that expand to output", async () => {
    const t = transcript();
    t.user("look around");
    t.status("running");
    t.tool("t1", "shell", "ls -la");
    t.result("t1", "README.md");
    t.tool("t2", "read_file", "README.md");
    t.result("t2", "# Demo");
    t.tool("t3", "grep", "TODO");
    t.result("t3", "none");
    t.final("a1", "Done.");
    t.status("idle");
    const user = userEvent.setup();
    renderThread(t.blocks);
    const group = await screen.findByRole("button", { name: /Ran 3 tools/ });
    expect(group).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText("ls -la")).not.toBeInTheDocument();
    await user.click(group);
    const row = screen.getByRole("button", { name: /shell\s*ls -la/ });
    expect(screen.queryByText("README.md", { selector: "pre" })).not.toBeInTheDocument();
    await user.click(row);
    expect(row).toHaveAttribute("aria-expanded", "true");
    expect(screen.getByText("README.md", { selector: "pre" })).toBeInTheDocument();
  });

  it("keeps tool bursts collapsed from the first call in a single live row without duplicating status", async () => {
    const t = transcript();
    t.user("investigate issue");
    t.status("running");
    const user = userEvent.setup();
    const view = renderThread([...t.blocks]);
    await screen.findByText("investigate issue");

    act(() => pushBlock(t.tool("t1", "read_file", JSON.stringify({ file_path: "frontend/src/App.tsx" }))));
    const toggle = await screen.findByRole("button", { name: /Reading App\.tsx.*1 tool/ });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(screen.getByRole("status")).toHaveTextContent("Agent is working.");
    expect(view.container.querySelector(".chat-working")).toBeNull();

    // When a tool finishes while the turn is still working, the single live row
    // transitions cleanly to Thinking… · 1 tool without duplicating status rows
    // or popping open on the next tool_start.
    act(() => pushBlock(t.result("t1", "export function App() {}")));
    await waitFor(() => expect(toggle).toHaveTextContent("Thinking…"));
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(toggle).toHaveTextContent("1 tool");
    expect(view.container.querySelector(".chat-working")).toBeNull();

    act(() =>
      pushBlock(
        t.tool("t2", "grep", `Run grep\n${JSON.stringify({ pattern: "tool-group" })}`),
      ),
    );
    await waitFor(() => expect(toggle).toHaveTextContent("2 tools"));
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(toggle).toHaveTextContent("Searching tool-group");
    expect(screen.getByRole("status")).toHaveTextContent("Agent is working.");

    act(() => pushBlock(t.result("t2", "features.css:833")));
    act(() => pushBlock(t.final("a1", "Found the root cause.")));
    act(() => pushBlock(t.status("idle")));
    await waitFor(() => expect(screen.getByRole("button", { name: /Ran 2 tools/ })).toBeInTheDocument());
    const settled = screen.getByRole("button", { name: /Ran 2 tools/ });
    expect(settled).toHaveAttribute("aria-expanded", "false");

    await user.click(settled);
    expect(settled).toHaveAttribute("aria-expanded", "true");
    expect(screen.getByText("read_file")).toBeInTheDocument();
    expect(screen.getByText("grep")).toBeInTheDocument();
  });

  it("unifies interleaved thoughts and tool calls into one collapsible group", async () => {
    const t = transcript();
    t.user("check css");
    t.status("running");
    const user = userEvent.setup();
    const view = renderThread([...t.blocks]);
    await screen.findByText("check css");

    act(() => pushBlock(t.thoughtDelta("th-1", "**Inspecting tool CSS**\nChecking specificity.")));
    const toggle = await screen.findByRole("button", { name: /Inspecting tool CSS/ });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(screen.getByRole("status")).toHaveTextContent("Agent is working.");
    expect(view.container.querySelector(".chat-working")).toBeNull();

    act(() => pushBlock(t.thought("th-1", "**Inspecting tool CSS**\nChecking specificity.")));
    act(() => pushBlock(t.tool("t1", "read_file", JSON.stringify({ file_path: "styles/features.css" }))));
    act(() => pushBlock(t.result("t1", ".tool-line {}")));
    act(() => pushBlock(t.thought("th-2", "**Comparing components.css**\nFound box-shadow.")));
    act(() => pushBlock(t.tool("t2", "read_file", JSON.stringify({ file_path: "styles/components.css" }))));
    act(() => pushBlock(t.result("t2", "button {}")));
    act(() => pushBlock(t.final("a1", "Fixed the button reset.")));
    act(() => pushBlock(t.status("idle")));

    await waitFor(() => expect(screen.getByRole("button", { name: /Ran 2 tools/ })).toBeInTheDocument());
    // Thoughts and tools stayed inside one unified group rather than splitting.
    expect(view.container.querySelectorAll(".chat-tools")).toHaveLength(1);

    await user.click(screen.getByRole("button", { name: /Ran 2 tools/ }));
    const firstThought = screen.getByRole("button", { name: /Thought\s*Inspecting tool CSS/ });
    expect(firstThought).toHaveAttribute("aria-expanded", "false");
    await user.click(firstThought);
    expect(firstThought).toHaveAttribute("aria-expanded", "true");
    expect(screen.getByText(/Checking specificity\./)).toBeInTheDocument();
  });

  it("expands a single thought-only group directly to its body in one click", async () => {
    const t = transcript();
    t.user("explain");
    t.status("running");
    t.thought("th-1", "Considering the simplest answer.");
    t.final("a1", "Here it is.");
    t.status("idle");
    const user = userEvent.setup();
    renderThread(t.blocks);

    const toggle = await screen.findByRole("button", { name: /^Thought/ });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText("Considering the simplest answer.")).not.toBeInTheDocument();
    await user.click(toggle);
    expect(toggle).toHaveAttribute("aria-expanded", "true");
    const thoughtText = await screen.findByText("Considering the simplest answer.");
    expect(thoughtText.closest(".thought-body")).not.toBeNull();
  });

  it("shows a subagent's report as text without an after-report warning label", async () => {
    const t = transcript();
    t.user("Tell a joke.");
    t.status("running");
    t.tool(
      "r1",
      "mcp_meridian-coord_meridian_report",
      `Run mcp_meridian-coord_meridian_report\n${JSON.stringify({ status: "done", summary: "Five beers, please." })}`,
    );
    t.result("r1", '{"ok": true}');
    t.final("a1", "Five beers, please.");
    t.status("idle");
    const user = userEvent.setup();
    const view = renderThread(t.blocks);
    const row = await screen.findByRole("button", { name: /Reported to lead\s*done/ });
    expect(screen.queryByText(/mcp_meridian-coord_meridian_report/)).not.toBeInTheDocument();
    expect(view.container.querySelector(".lead-report-summary")).toHaveTextContent("Five beers, please.");
    expect(screen.queryByText(/After the report/i)).not.toBeInTheDocument();
    await user.click(row);
    expect(screen.getByText('{"ok": true}', { selector: "pre" })).toBeInTheDocument();
  });

  it("collapses a permission card once it is answered", async () => {
    const t = transcript();
    t.user("clean up");
    t.status("running");
    t.permission("perm-1", "Run rm -rf .cache?");
    const respond = vi.spyOn(api, "respondThread").mockResolvedValue({ thread });
    const user = userEvent.setup();
    const view = renderThread(t.blocks);
    const card = await screen.findByRole("region", { name: "Permission required" });
    expect(within(card).getByText("Run rm -rf .cache?")).toBeInTheDocument();
    expect(screen.queryByText("Working…")).not.toBeInTheDocument();
    await user.click(within(card).getByRole("button", { name: "Deny" }));
    await waitFor(() =>
      expect(respond).toHaveBeenCalledWith(
        thread.id,
        expect.objectContaining({ responseTo: "perm-1", choice: "deny" }),
      ),
    );
    await waitFor(() =>
      expect(screen.queryByRole("region", { name: "Permission required" })).not.toBeInTheDocument(),
    );
    expect(view.container.querySelector(".chat-request-summary")).toHaveTextContent(
      "DeniedRun rm -rf .cache?",
    );
  });

  it("asks an agent's question with its choices and records the choice", async () => {
    const t = transcript();
    t.user("deploy");
    t.status("running");
    t.permission("q-1", "Deploy settings\n\n(1 of 2) Environment", ["Staging", "Production", "Decline"], "question");
    const respond = vi.spyOn(api, "respondThread").mockResolvedValue({ thread });
    const user = userEvent.setup();
    const view = renderThread(t.blocks);
    const card = await screen.findByRole("region", { name: "Question" });
    expect(within(card).queryByText("question")).not.toBeInTheDocument();
    expect(within(card).getByRole("button", { name: "Decline" })).toHaveClass("secondary");
    expect(within(card).getByRole("button", { name: "Production" })).not.toHaveClass("secondary");
    await user.click(within(card).getByRole("button", { name: "Production" }));
    await waitFor(() =>
      expect(respond).toHaveBeenCalledWith(
        thread.id,
        expect.objectContaining({ responseTo: "q-1", choice: "Production" }),
      ),
    );
    await waitFor(() => expect(screen.queryByRole("region", { name: "Question" })).not.toBeInTheDocument());
    expect(view.container.querySelector(".chat-request-summary")).toHaveTextContent("Chose Production");
  });

  it("shows a declined question as declined", async () => {
    const t = transcript();
    t.permission("q-1", "Deploy settings", ["Accept", "Decline", "Cancel"], "question");
    t.permissionResponse("q-1", "Decline");
    const view = renderThread(t.blocks);
    await waitFor(() =>
      expect(view.container.querySelector(".chat-request-summary")).toHaveTextContent("DeclinedDeploy settings"),
    );
  });

  it("shows adapter errors as one inline line", async () => {
    const t = transcript();
    t.user("go");
    t.error("adapter_failed", "The adapter\nexited.");
    renderThread(t.blocks);
    const error = await screen.findByRole("alert");
    expect(error).toHaveTextContent("The adapter exited.adapter_failed");
    expect(error.tagName).toBe("LI");
  });

  it("sends on Enter while idle, adds newlines on Shift+Enter, and stops a running turn", async () => {
    const t = transcript();
    t.user("hi");
    t.final("a1", "hello");
    t.status("idle");
    const send = vi.spyOn(api, "sendThreadMessage").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(t.blocks);
    const composer = await screen.findByLabelText("Message");
    await user.type(composer, "one{Shift>}{Enter}{/Shift}two");
    expect(composer).toHaveValue("one\ntwo");
    expect(send).not.toHaveBeenCalled();
    await user.type(composer, "{Enter}");
    await waitFor(() =>
      expect(send).toHaveBeenCalledWith(thread.id, thread.resourceVersion, "one\ntwo"),
    );
    await waitFor(() => expect(composer).toHaveValue(""));
    expect(screen.queryByRole("button", { name: "Queue" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Steer" })).not.toBeInTheDocument();
  });

  it("queues on Enter while a turn is running and can stop that turn", async () => {
    const t = transcript();
    t.user("long task");
    t.status("running");
    const send = vi.spyOn(api, "sendThreadMessage").mockResolvedValue({ thread });
    const session = vi.spyOn(api, "threadSession").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(t.blocks);
    const composer = await screen.findByLabelText("Message");
    await user.type(composer, "one{Shift>}{Enter}{/Shift}two{Enter}");
    expect(send).not.toHaveBeenCalled();
    expect(screen.getByRole("list", { name: "Queued follow-ups" })).toHaveTextContent("one two");
    await user.click(screen.getByRole("button", { name: "Stop" }));
    await waitFor(() =>
      expect(session).toHaveBeenCalledWith("cancel", thread.id, thread.resourceVersion),
    );
  });

  it("hides Stop while the agent is idle", async () => {
    const t = transcript();
    t.user("hi");
    t.final("a1", "hello");
    t.status("idle");
    renderThread(t.blocks);
    await screen.findByText("hello");
    expect(screen.queryByRole("button", { name: "Stop" })).not.toBeInTheDocument();
    expect(screen.queryByText("Working…")).not.toBeInTheDocument();
  });

  it("keeps raw events behind a toggle that is off by default", async () => {
    const user = userEvent.setup();
    renderThread(reportedScreenshotTranscript());
    const toggle = await screen.findByRole("checkbox", { name: "Raw events" });
    expect(toggle).not.toBeChecked();
    expect(screen.queryByText("#12.1")).not.toBeInTheDocument();
    await user.click(toggle);
    const raw = screen.getByRole("list", { name: "Raw Thread events" });
    expect(within(raw).getByText("#12.1")).toBeInTheDocument();
    expect(within(raw).getAllByText("status").length).toBeGreaterThan(0);
  });
});

describe("Thread transcript scroll", () => {
  const shellCss = readFileSync(`${styleDirectory}/../styles/shell.css`, "utf8");

  function declarations(css: string, selector: string) {
    const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    const re = new RegExp(
      `(?:^|[\\s,{])${escaped}(?![\\w-])\\s*(?:,[^{]*)?\\{([^}]*)\\}`,
      "gm",
    );
    const bodies = [...css.matchAll(re)].map((match) => match[1]);
    expect(bodies.length, selector).toBeGreaterThan(0);
    return bodies.join("\n");
  }

  it("scrolls only the transcript and keeps a long tool line inside the column", async () => {
    const code = `const s = await tools.lookup(${"x".repeat(240)})`;
    const summary = `{"code":"${code}"}`;
    const t = transcript();
    t.user("run it");
    t.final("a1", "Shown in a block.\n\n```\n" + code + "\n```");
    t.tool("call-1", "execute", summary);
    t.result("call-1", "ok");
    t.status("idle");
    const user = userEvent.setup();
    renderThread(t.blocks);
    installComposerCss();

    const group = await screen.findByRole("button", { name: /Ran 1 tool/ });
    expect(group).toHaveAttribute("aria-expanded", "false");
    await user.click(group);
    const line = await screen.findByText(summary);
    expect(line).toHaveClass("tool-summary");
    const summaryStyle = getComputedStyle(line);
    expect(summaryStyle.overflow).toBe("hidden");
    expect(summaryStyle.textOverflow).toBe("ellipsis");
    expect(summaryStyle.whiteSpace).toBe("nowrap");
    expect(summaryStyle.minWidth).toBe("0px");

    const scroll = line.closest(".thread-scroll");
    expect(scroll).not.toBeNull();
    const scrollStyle = getComputedStyle(scroll!);
    expect(scrollStyle.overflowX).toBe("hidden");
    expect(scrollStyle.overflowY).toBe("auto");
    const frame = line.closest(".thread-scroll-frame");
    expect(getComputedStyle(frame!).overflow).toBe("hidden");
    const column = line.closest(".thread-workspace");
    expect(getComputedStyle(column!).overflow).toBe("hidden");
    expect(getComputedStyle(column!).overflowY).not.toBe("auto");

    const pre = await waitFor(() => {
      const block = document.querySelector(".markdown pre");
      expect(block).not.toBeNull();
      return block!;
    });
    const preStyle = getComputedStyle(pre);
    expect(preStyle.overflowX).toBe("auto");
    expect(preStyle.maxWidth).toBe("100%");

    const transcriptRule = declarations(composerCss, ".thread-scroll");
    expect(transcriptRule).toMatch(/overflow-x:\s*hidden/);
    expect(transcriptRule).toMatch(/overflow-y:\s*auto/);
    expect(transcriptRule).not.toMatch(/overflow:\s*auto/);
    expect(declarations(composerCss, ".thread-scroll-frame")).toMatch(/overflow:\s*hidden/);
    // The transcript keeps a floor on a short window, and a tall draft
    // scrolls inside the message box rather than pushing it out of view.
    expect(declarations(composerCss, ".thread-scroll-frame")).toMatch(/min-height:\s*min\(8rem,\s*18dvh\)/);
    expect(declarations(composerCss, ".composer-box textarea")).toMatch(/max-height:\s*min\(12rem,\s*20dvh\)/);
    expect(declarations(composerCss, ".thread-scroll-frame")).toMatch(/min-width:\s*0/);
    expect(declarations(composerCss, ".thread-workspace.thread-chat")).toMatch(/overflow:\s*hidden/);
    expect(declarations(composerCss, ".thread-workspace.thread-chat")).toMatch(/min-width:\s*0/);
    expect(declarations(composerCss, ".thread-workspace.thread-chat")).toMatch(/min-height:\s*0/);
    expect(declarations(composerCss, ".capsule-workspace.chat-session")).toMatch(/overflow:\s*hidden/);
    expect(declarations(composerCss, ".capsule-workspace.cli-session")).toMatch(/overflow:\s*hidden/);
    expect(declarations(composerCss, ".session-panel")).toMatch(/overflow:\s*hidden/);
    expect(declarations(composerCss, ".session-panel")).not.toMatch(/overflow:\s*auto/);
    expect(declarations(composerCss, ".tool-line")).toMatch(/min-width:\s*0/);
    expect(declarations(composerCss, ".tool-line")).toMatch(/overflow:\s*hidden/);
    expect(declarations(composerCss, ".tool-line")).toMatch(/justify-content:\s*flex-start/);
    expect(declarations(composerCss, ".tool-line")).toMatch(/box-shadow:\s*none/);
    expect(declarations(composerCss, ".markdown pre")).toMatch(/overflow-x:\s*auto/);
    expect(declarations(composerCss, ".markdown pre")).toMatch(/max-width:\s*100%/);

    const outer = declarations(shellCss, ".workspace-main:has(> .capsule-workspace.chat-session)");
    expect(outer).toMatch(/overflow:\s*hidden/);
    expect(outer).not.toMatch(/overflow:\s*auto/);
    expect(declarations(shellCss, ".workspace-main:has(> .capsule-workspace.cli-session)")).toMatch(
      /overflow:\s*hidden/,
    );
    expect(declarations(shellCss, ".workspace-main:has(> .thread-workspace.thread-chat)")).toMatch(
      /overflow:\s*hidden/,
    );
    // Document pages keep the page scroller.
    expect(declarations(shellCss, ".workspace-main")).toMatch(/overflow:\s*auto/);
  });

  it("keeps the session tab row from sliding under Thread details", () => {
    // The row scrolls sideways, which would otherwise let a short window
    // shrink it to nothing under the details bar. Its height comes from
    // layout, not a sticky top that assumes the row is shown.
    const tabs = declarations(composerCss, ".session-tabs");
    expect(tabs).toMatch(/flex:\s*none/);
    expect(tabs).not.toMatch(/position:\s*sticky/);
    expect(tabs).not.toMatch(/top:\s*/);
    const bar = declarations(composerCss, ".capsule-bar");
    expect(bar).toMatch(/flex:\s*none/);
    expect(bar).not.toMatch(/top:\s*(?!0)\d/);
    expect(declarations(composerCss, ".thread-toolbar")).toMatch(/flex:\s*none/);
    expect(declarations(composerCss, ".thread-toolbar")).not.toMatch(/position:\s*sticky/);
    expect(declarations(composerCss, ".thread-scroll")).toMatch(/overflow-y:\s*auto/);
    expect(declarations(composerCss, ".capsule-workspace.chat-session")).toMatch(/overflow:\s*hidden/);
  });
});

const reportedCommands = [
  { name: "compact", description: "Summarize the conversation", argumentHint: "<instructions>", kind: "prompt" as const },
  { name: "review", description: "Review a pull request", kind: "prompt" as const },
  { name: "usage", description: "Show plan usage", kind: "prompt" as const, aliases: ["cost", "stats"] },
  { name: "ship", description: "Ship the current branch (project)", argumentHint: "target", kind: "prompt" as const },
];

describe("Slash command model", () => {
  it("uses the latest report and drops entries the daemon would reject", () => {
    const t = transcript();
    expect(latestThreadCommands(t.blocks)).toBeUndefined();
    t.commands([{ name: "old", kind: "prompt" }]);
    t.commands([
      ...reportedCommands,
      { name: "bad name", kind: "prompt" },
      { name: "compact", kind: "action" },
      { name: "-flag", kind: "prompt" },
      { name: "tricky", description: "line\u0007one\ntwo", kind: "action" },
    ]);
    const commands = latestThreadCommands(t.blocks) ?? [];
    expect(commands.map((command) => command.name)).toEqual([
      "compact",
      "review",
      "usage",
      "ship",
      "tricky",
    ]);
    expect(commands.at(-1)).toMatchObject({ description: "lineone two", kind: "action" });
    expect(buildThreadChat(t.blocks, "Running").items).toEqual([]);
  });

  it("filters by name and alias and keeps argument text out of the menu", () => {
    const t = transcript();
    t.commands(reportedCommands);
    const commands = latestThreadCommands(t.blocks);
    expect(commands).toHaveLength(4);
    expect(slashQuery("/")).toBe("");
    expect(slashQuery("/rev")).toBe("rev");
    expect(slashQuery("/review now")).toBeUndefined();
    expect(slashQuery("hello /review")).toBeUndefined();
    const names = (query: string) =>
      filterSlashEntries(query, commands ?? [], [
        { id: "new-session", label: "New session", description: "" },
      ]).map((entry) => (entry.type === "command" ? entry.command.name : entry.control.id));
    expect(names("")).toEqual(["compact", "review", "usage", "ship", "new-session"]);
    expect(names("cost")).toEqual(["usage"]);
    expect(names("s")).toEqual(["usage", "ship", "new-session"]);
    expect(names("session")).toEqual(["new-session"]);
    expect(names("hello")).toEqual([]);
  });
});

describe("Model picker", () => {
  const reported = {
    current: "default",
    options: [
      { id: "default", label: "Default (recommended)", description: "Opus 5.5" },
      { id: "sonnet", label: "Sonnet" },
      { id: "haiku", label: "Haiku" },
    ],
  };

  it("reads the latest report and repeats the daemon's bounds", () => {
    const t = transcript();
    expect(latestThreadModels(t.blocks)).toBeUndefined();
    t.models({ current: "old", options: [{ id: "old", label: "Old" }] });
    t.models({
      current: "claude-opus-5-5",
      options: [
        { id: "sonnet", label: "Son\u0007net" },
        { id: "sonnet", label: "Duplicate" },
        { id: "", label: "Empty" },
        { id: "haiku", label: "" },
      ],
    });
    expect(latestThreadModels(t.blocks)).toEqual({
      current: "claude-opus-5-5",
      currentLabel: "claude-opus-5-5",
      images: false,
      resolved: "",
      options: [
        { id: "sonnet", label: "Sonnet", description: "" },
        { id: "haiku", label: "haiku", description: "" },
      ],
    });
  });

  it("names the model and effort that run rather than the alias", async () => {
    const t = transcript();
    t.models({
      ...reported,
      resolved: "Opus\u0007 5.5",
      effort: { current: "high", options: [{ id: "low", label: "Low" }, { id: "high", label: "High" }] },
    });
    expect(latestThreadModels(t.blocks)?.resolved).toBe("Opus 5.5");
    renderThread(t.blocks);
    expect(await screen.findByRole("button", { name: "Model: Opus 5.5" })).toHaveTextContent("Opus 5.5");
    expect(screen.getByRole("button", { name: "Reasoning effort: High" })).toHaveTextContent("High");
  });

  it("groups models under the provider name and hides a gateway group", async () => {
    const t = transcript();
    t.models({
      current: "alpha",
      options: [
        { id: "alpha", label: "Work proxy · Alpha" },
        { id: "beta", label: "Work proxy · Beta" },
        { id: "raw", label: "meridian · raw-id" },
      ],
    });
    const user = userEvent.setup();
    renderThread(t.blocks);
    await user.click(await screen.findByRole("button", { name: "Model: Work proxy · Alpha" }));
    const menu = screen.getByRole("menu", { name: "Models" });
    expect(within(menu).getByRole("group", { name: "Work proxy" })).toBeInTheDocument();
    expect(within(menu).queryByRole("group", { name: "meridian" })).not.toBeInTheDocument();
    expect(within(menu).getAllByRole("menuitemradio").map((item) => item.textContent)).toEqual([
      "Alpha",
      "Beta",
      "raw-id",
    ]);
  });

  it("hides a meridian provider prefix in both label forms and keeps other providers", async () => {
    const t = transcript();
    const options = [
      { id: "fast-us", label: "meridian/Fast 4.5 (US)", description: "Quick" },
      { id: "strong-eu", label: "MERIDIAN/Strong 4.8 (EU)" },
      { id: "raw", label: "meridian · raw-id" },
      { id: "work/alpha", label: "Work proxy/Alpha", description: "Routed" },
      { id: "work/beta", label: "Work proxy · Beta" },
      ...Array.from({ length: 4 }, (_, index) => ({ id: `extra-${index}`, label: `Extra ${index}` })),
    ];
    t.models({ current: "fast-us", options });
    const user = userEvent.setup();
    renderThread(t.blocks);
    await user.click(await screen.findByRole("button", { name: "Model: Fast 4.5 (US)" }));
    const menu = screen.getByRole("menu", { name: "Models" });
    expect(within(menu).queryByRole("group", { name: /meridian/i })).not.toBeInTheDocument();
    expect(within(menu).getByRole("group", { name: "Work proxy" })).toBeInTheDocument();
    expect(within(menu).getAllByRole("menuitemradio").map((item) => item.textContent)).toEqual([
      "Fast 4.5 (US)Quick",
      "Strong 4.8 (EU)",
      "raw-id",
      "AlphaRouted",
      "Beta",
      "Extra 0",
      "Extra 1",
      "Extra 2",
      "Extra 3",
    ]);
    // The menu hides the prefix, but search still sees the reported label and id.
    const search = screen.getByRole("searchbox", { name: "Search models" });
    await user.type(search, "meridian/strong");
    expect(within(menu).getAllByRole("menuitemradio").map((item) => item.textContent)).toEqual([
      "Strong 4.8 (EU)",
    ]);
    await user.clear(search);
    await user.type(search, "work proxy/alpha");
    expect(within(menu).getAllByRole("menuitemradio").map((item) => item.textContent)).toEqual([
      "AlphaRouted",
    ]);
    await user.clear(search);
    await user.type(search, "fast-us");
    expect(within(menu).getAllByRole("menuitemradio").map((item) => item.textContent)).toEqual([
      "Fast 4.5 (US)Quick",
    ]);
  });

  it("keeps a slash that belongs to the model's own name", async () => {
    const t = transcript();
    t.models({
      current: "quant",
      options: [
        { id: "quant", label: "Model X (4bit/8bit)" },
        { id: "spaced", label: "Fast / cheap" },
        { id: "lone", label: "Acme/Solo 1" },
        { id: "fast-us", label: "meridian/Fast 4.5 (US)" },
        { id: "work/alpha", label: "Work proxy/Alpha" },
        { id: "work/beta", label: "Work proxy/Beta" },
      ],
    });
    const user = userEvent.setup();
    renderThread(t.blocks);
    await user.click(await screen.findByRole("button", { name: "Model: Model X (4bit/8bit)" }));
    const menu = screen.getByRole("menu", { name: "Models" });
    // No group is made from text before a slash inside the name, beside a
    // space, or from a provider only one option names.
    expect(within(menu).queryByRole("group", { name: /Model X|Fast|Acme/ })).not.toBeInTheDocument();
    expect(within(menu).getByRole("group", { name: "Work proxy" })).toBeInTheDocument();
    expect(within(menu).getAllByRole("menuitemradio").map((item) => item.textContent)).toEqual([
      "Model X (4bit/8bit)",
      "Fast / cheap",
      "Acme/Solo 1",
      "Fast 4.5 (US)",
      "Alpha",
      "Beta",
    ]);
  });

  it("keeps another provider's prefix on the selected model", async () => {
    const t = transcript();
    t.models({
      current: "work/alpha",
      options: [
        { id: "fast-us", label: "meridian/Fast 4.5 (US)" },
        { id: "work/alpha", label: "Work proxy/Alpha" },
        { id: "work/beta", label: "Work proxy/Beta" },
      ],
    });
    const user = userEvent.setup();
    renderThread(t.blocks);
    const button = await screen.findByRole("button", { name: "Model: Work proxy/Alpha" });
    expect(button).toHaveTextContent("Work proxy/Alpha");
    await user.click(button);
    const menu = screen.getByRole("menu", { name: "Models" });
    expect(within(menu).getByRole("group", { name: "Work proxy" })).toBeInTheDocument();
    expect(within(menu).queryByRole("group", { name: /meridian/i })).not.toBeInTheDocument();
    expect(within(menu).getAllByRole("menuitemradio").map((item) => item.textContent)).toEqual([
      "Fast 4.5 (US)",
      "Alpha",
      "Beta",
    ]);
  });

  it("shows the harness session error, not only its code", () => {
    const t = transcript();
    t.sessionError("acp_session_failed", "Internal error: No models are available");
    t.status("failed");
    expect(buildThreadChat(t.blocks, "Failed").items).toEqual([
      {
        kind: "error",
        key: "block-1",
        text: "Internal error: No models are available",
        code: "acp_session_failed",
      },
      { kind: "error", key: "block-2", text: "The session failed." },
    ]);
  });

  it("says which provider has no key, without the error code", () => {
    const t = transcript();
    t.error(
      "provider_unauthenticated",
      "Work proxy has no key in this Capsule. Connect it in Settings.",
    );
    expect(buildThreadChat(t.blocks, "Running").items).toEqual([
      {
        kind: "error",
        key: "block-1",
        text: "Work proxy has no key in this Capsule. Connect it in Settings.",
      },
    ]);
  });

  it("keeps model switches out of the transcript while showing refusals", () => {
    const t = transcript();
    t.models(reported);
    t.setModel("sonnet");
    t.modelError("Model not available");
    expect(buildThreadChat(t.blocks, "Running").items).toEqual([
      { kind: "error", key: "block-3", text: "Model not switched: Model not available" },
    ]);
    expect(threadModelSwitches(t.blocks)).toEqual([
      {
        id: "block-2",
        kind: "model",
        label: "Sonnet",
        createdAt: t.blocks[1].createdAt,
        refused: true,
      },
    ]);
  });

  it("shows the current model inside the box and switches from its menu", async () => {
    const t = transcript();
    t.models(reported);
    const switched = vi.spyOn(api, "setThreadModel").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(t.blocks);
    const button = await screen.findByRole("button", { name: "Model: Default (recommended)" });
    expect(button.closest(".composer-box")).not.toBeNull();
    expect(screen.queryByRole("button", { name: /^Reasoning effort/ })).not.toBeInTheDocument();
    await user.click(button);
    const menu = screen.getByRole("menu", { name: "Models" });
    const items = within(menu).getAllByRole("menuitemradio");
    expect(items.map((item) => item.textContent)).toEqual([
      "Default (recommended)Opus 5.5",
      "Sonnet",
      "Haiku",
    ]);
    expect(items[0]).toHaveAttribute("aria-checked", "true");
    await user.click(items[1]);
    expect(switched).toHaveBeenCalledWith(thread.id, thread.resourceVersion, "sonnet");
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();
    expect(await screen.findByRole("button", { name: "Model: Sonnet, switching" })).toBeInTheDocument();
    act(() => {
      pushBlock(t.models({ ...reported, current: "sonnet" }));
    });
    expect(await screen.findByRole("button", { name: "Model: Sonnet" })).toBeInTheDocument();
  });

  const withEffort = {
    ...reported,
    effort: {
      current: "high",
      options: [
        { id: "low", label: "Low", description: "Fastest" },
        { id: "high", label: "High" },
        { id: "max", label: "Max" },
      ],
    },
  };

  it("reads the current model's effort levels and ignores a single level", () => {
    const t = transcript();
    t.models({ ...reported, effort: { current: "off", options: [{ id: "off", label: "Off" }] } });
    expect(latestThreadModels(t.blocks)?.effort).toBeUndefined();
    t.models({ ...reported, effort: { options: [{ id: "low", label: "Low" }, { id: "high", label: "Hi\u0007gh" }] } });
    expect(latestThreadModels(t.blocks)?.effort).toEqual({
      current: "",
      currentLabel: "",
      options: [
        { id: "low", label: "Low", description: "" },
        { id: "high", label: "High", description: "" },
      ],
    });
  });

  it("keeps effort switches out of the transcript while showing refusals", () => {
    const t = transcript();
    t.models(withEffort);
    t.setEffort("max");
    t.effortError("high effort is disabled");
    expect(buildThreadChat(t.blocks, "Running").items).toEqual([
      { kind: "error", key: "block-3", text: "Effort not changed: high effort is disabled" },
    ]);
    expect(threadModelSwitches(t.blocks)).toEqual([
      {
        id: "block-2",
        kind: "effort",
        label: "Max",
        createdAt: t.blocks[1].createdAt,
        refused: true,
      },
    ]);
  });

  it("shows current model, effort, and switch history in Thread details instead of chat", async () => {
    const t = transcript();
    t.models(withEffort);
    t.setEffort("low");
    t.models({ ...withEffort, effort: { ...withEffort.effort, current: "low" } });
    t.setModel("haiku");
    t.models({
      ...withEffort,
      current: "haiku",
      resolved: "Haiku 5.5",
      effort: { ...withEffort.effort, current: "low" },
    });
    const user = userEvent.setup();
    renderThread(t.blocks);
    await screen.findByRole("button", { name: "Model: Haiku 5.5" });
    expect(screen.queryByText(/Model →/)).not.toBeInTheDocument();
    expect(screen.queryByText(/Effort →/)).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Thread details" }));
    expect(screen.getByText("Model").nextElementSibling).toHaveTextContent("Haiku 5.5");
    expect(screen.getByText("Effort").nextElementSibling).toHaveTextContent("Low");
    const switches = screen.getByRole("region", { name: "Model and effort switches" });
    const rows = within(switches).getAllByRole("listitem");
    expect(rows).toHaveLength(2);
    expect(rows[0]).toHaveTextContent("Effort → Low");
    expect(rows[1]).toHaveTextContent("Model → Haiku");

    await user.click(screen.getByLabelText("Raw events"));
    const rawList = screen.getByRole("list", { name: "Raw Thread events" });
    expect(within(rawList).getByText("set_effort")).toBeInTheDocument();
    expect(within(rawList).getByText("set_model")).toBeInTheDocument();
  });

  it("omits the switches section in Thread details when no switches happened", async () => {
    const t = transcript();
    t.models(withEffort);
    const user = userEvent.setup();
    renderThread(t.blocks);
    await user.click(await screen.findByRole("button", { name: "Thread details" }));
    expect(screen.getByText("Model").nextElementSibling).toHaveTextContent("Default (recommended)");
    expect(screen.getByText("Effort").nextElementSibling).toHaveTextContent("High");
    expect(
      screen.queryByRole("region", { name: "Model and effort switches" }),
    ).not.toBeInTheDocument();
  });

  it("shows effort on its own button and changes it from its own menu", async () => {
    const t = transcript();
    t.models(withEffort);
    const changed = vi.spyOn(api, "setThreadEffort").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(t.blocks);
    const modelButton = await screen.findByRole("button", { name: "Model: Default (recommended)" });
    const effortButton = screen.getByRole("button", { name: "Reasoning effort: High" });
    expect(modelButton.closest(".composer-box")).toBe(effortButton.closest(".composer-box"));
    await user.click(effortButton);
    expect(screen.queryByRole("menu", { name: "Models" })).not.toBeInTheDocument();
    const effort = screen.getByRole("menu", { name: "Reasoning effort" });
    installComposerCss();
    expect(effort.querySelector(".composer-model-scroll")).toBeNull();
    expect(getComputedStyle(effort).overflow).toBe("visible");
    expect(within(effort).queryByRole("searchbox")).not.toBeInTheDocument();
    const levels = within(effort).getAllByRole("menuitemradio");
    expect(levels.map((level) => level.textContent)).toEqual(["LowFastest", "High", "Max"]);
    expect(levels[1]).toHaveAttribute("aria-checked", "true");
    expect(within(effort).getByRole("group", { name: "Reasoning effort · applies from the next turn" })).toBe(
      within(effort).getByRole("group"),
    );
    await user.click(levels[0]);
    expect(changed).toHaveBeenCalledWith(thread.id, thread.resourceVersion, "low");
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();
    expect(await screen.findByRole("button", { name: "Reasoning effort: Low, switching" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Model: Default (recommended)" })).toBeInTheDocument();
    act(() => {
      pushBlock(t.models({ ...withEffort, effort: { ...withEffort.effort, current: "low" } }));
    });
    expect(await screen.findByRole("button", { name: "Reasoning effort: Low" })).toBeInTheDocument();
  });

  it("clears the pending effort shimmer when the harness refuses an effort change", async () => {
    const t = transcript();
    t.models(withEffort);
    vi.spyOn(api, "setThreadEffort").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(t.blocks);
    await user.click(await screen.findByRole("button", { name: "Reasoning effort: High" }));
    const levels = within(screen.getByRole("menu", { name: "Reasoning effort" })).getAllByRole("menuitemradio");
    await user.click(levels[0]);
    expect(await screen.findByRole("button", { name: "Reasoning effort: Low, switching" })).toBeInTheDocument();
    act(() => {
      pushBlock(t.effortError("The agent has not reported a reasoning effort option"));
    });
    expect(await screen.findByRole("button", { name: "Reasoning effort: High" })).toBeInTheDocument();
  });

  it("hides the effort button when the harness offers no choice", async () => {
    const t = transcript();
    t.models({ ...reported, effort: { current: "off", options: [{ id: "off", label: "Off" }] } });
    renderThread(t.blocks);
    await screen.findByRole("button", { name: "Model: Default (recommended)" });
    expect(screen.queryByRole("button", { name: /^Reasoning effort/ })).not.toBeInTheDocument();
    cleanup();

    const unset = transcript();
    unset.models({
      ...reported,
      effort: {
        options: [
          { id: "low", label: "Low" },
          { id: "high", label: "High" },
        ],
      },
    });
    renderThread(unset.blocks);
    expect(await screen.findByRole("button", { name: "Reasoning effort: Default" })).toHaveTextContent(
      "Default",
    );
  });

  it("keeps the effort the thread started with when a later report omits current", async () => {
    const t = transcript();
    t.models(withEffort);
    t.user("Check the auth middleware.");
    t.setModel("haiku");
    t.models({
      current: "haiku",
      resolved: "Haiku 5.5",
      options: reported.options,
      effort: {
        options: [
          { id: "low", label: "Low" },
          { id: "high", label: "High" },
          { id: "max", label: "Max" },
        ],
      },
    });
    renderThread(t.blocks);
    expect(await screen.findByRole("button", { name: "Model: Haiku 5.5" })).toHaveTextContent("Haiku 5.5");
    expect(screen.getByRole("button", { name: "Reasoning effort: High" })).toHaveTextContent("High");
    expect(latestThreadModels(t.blocks)?.effort?.current).toBe("high");
  });

  it("uses the last chosen effort and clamps it when the new model does not offer it", async () => {
    const t = transcript();
    t.models(withEffort);
    t.setEffort("max");
    t.models({
      current: "haiku",
      resolved: "Haiku 5.5",
      options: reported.options,
      effort: {
        options: [
          { id: "low", label: "Low" },
          { id: "medium", label: "Medium" },
        ],
      },
    });
    renderThread(t.blocks);
    expect(await screen.findByRole("button", { name: "Reasoning effort: Medium" })).toHaveTextContent("Medium");
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Reasoning effort: Medium" }));
    const effort = screen.getByRole("menu", { name: "Reasoning effort" });
    expect(within(effort).getByRole("menuitemradio", { name: "Medium" })).toHaveAttribute(
      "aria-checked",
      "true",
    );
  });

  it("ignores a refused effort and keeps the level still in effect", () => {
    const t = transcript();
    t.models(withEffort);
    t.setEffort("max");
    t.effortError("high effort is disabled");
    t.models({
      ...reported,
      effort: {
        options: [
          { id: "low", label: "Low" },
          { id: "high", label: "High" },
        ],
      },
    });
    expect(latestThreadModels(t.blocks)?.effort).toMatchObject({ current: "high", currentLabel: "High" });
  });

  it("searches a long model list and picks the first match with Enter", async () => {
    const t = transcript();
    const options = [
      { id: "meridian/glm", label: "GLM-5.3-Flash", description: "meridian" },
      { id: "opencode/big-pickle", label: "Big Pickle", description: "opencode" },
      ...Array.from({ length: 8 }, (_, index) => ({ id: `opencode/free-${index}`, label: `Free ${index}` })),
      { id: "spark/glm", label: "glm-5.3-flash", description: "spark-home" },
    ];
    t.models({ current: "meridian/glm", options });
    const switched = vi.spyOn(api, "setThreadModel").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(t.blocks);
    await user.click(await screen.findByRole("button", { name: "Model: GLM-5.3-Flash" }));
    const search = screen.getByRole("searchbox", { name: "Search models" });
    expect(search).toHaveFocus();
    await user.type(search, "glm spark");
    const menu = screen.getByRole("menu", { name: "Models" });
    const scroll = menu.querySelector(".composer-model-scroll");
    expect(scroll).not.toBeNull();
    expect(menu.querySelectorAll(".composer-model-scroll")).toHaveLength(1);
    installComposerCss();
    expect(scroll!.contains(search)).toBe(false);
    expect(scroll!.querySelector("ul")).not.toBeNull();
    expect(getComputedStyle(menu).overflow).toBe("hidden");
    expect(getComputedStyle(scroll as Element).overflowY).toBe("auto");
    expect(getComputedStyle(scroll!.querySelector("ul") as Element).overflowY).toBe("visible");
    expect(within(menu).getAllByRole("menuitemradio").map((item) => item.textContent)).toEqual([
      "glm-5.3-flashspark-home",
    ]);
    await user.clear(search);
    await user.type(search, "nothing here");
    expect(within(menu).queryAllByRole("menuitemradio")).toHaveLength(0);
    expect(within(menu).getByText("No models match “nothing here”")).toBeInTheDocument();
    await user.clear(search);
    await user.type(search, "pickle{Enter}");
    expect(switched).toHaveBeenCalledWith(thread.id, thread.resourceVersion, "opencode/big-pickle");
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();
  });

  it("shows no search for a short model list", async () => {
    const t = transcript();
    t.models(reported);
    const user = userEvent.setup();
    renderThread(t.blocks);
    await user.click(await screen.findByRole("button", { name: "Model: Default (recommended)" }));
    expect(screen.queryByRole("searchbox")).not.toBeInTheDocument();
  });

  it("moves through each menu with the arrow keys", async () => {
    const t = transcript();
    t.models(withEffort);
    const switched = vi.spyOn(api, "setThreadModel").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(t.blocks);
    await user.click(await screen.findByRole("button", { name: "Model: Default (recommended)" }));
    const menu = screen.getByRole("menu", { name: "Models" });
    expect(within(menu).queryByRole("group", { name: /Reasoning effort/ })).not.toBeInTheDocument();
    await user.keyboard("{ArrowDown}");
    const items = within(menu).getAllByRole("menuitemradio");
    expect(items[0]).toHaveFocus();
    await user.keyboard("{ArrowUp}");
    expect(items.at(-1)).toHaveFocus();
    await user.keyboard("{Enter}");
    expect(switched).toHaveBeenCalledWith(thread.id, thread.resourceVersion, "haiku");
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Reasoning effort: High" }));
    expect(screen.queryByRole("menu", { name: "Models" })).not.toBeInTheDocument();
    const effort = screen.getByRole("menu", { name: "Reasoning effort" });
    await user.keyboard("{ArrowDown}");
    expect(within(effort).getAllByRole("menuitemradio")[0]).toHaveFocus();
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();
  });

  it("closes on Escape and shows no picker when the harness reports nothing", async () => {
    const t = transcript();
    t.models(reported);
    const user = userEvent.setup();
    const { unmount } = renderThread(t.blocks);
    await user.click(await screen.findByRole("button", { name: "Model: Default (recommended)" }));
    expect(screen.getByRole("menu", { name: "Models" })).toBeInTheDocument();
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();
    unmount();
    renderThread(transcript().blocks);
    await screen.findByRole("combobox", { name: "Message" });
    expect(screen.queryByRole("button", { name: /^Model:/ })).not.toBeInTheDocument();
  });

  it("scrolls only the model list and lets the buttons shrink inside the composer", () => {
    const css = composerCss;
    const rule = (selector: string) => {
      const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
      const match = css.match(new RegExp(`${escaped}\\s*\\{([^}]*)\\}`));
      expect(match, selector).not.toBeNull();
      return match![1];
    };
    expect(rule(".composer-model-menu")).toMatch(/overflow:\s*hidden/);
    expect(rule(".composer-model-menu")).not.toMatch(/overflow-y:\s*auto/);
    expect(rule(".composer-model-menu")).not.toMatch(/max-height/);
    expect(rule(".composer-model-scroll")).toMatch(/overflow-y:\s*auto/);
    expect(rule(".composer-model-menu ul")).not.toMatch(/overflow/);
    expect(rule(".composer-model-menu ul")).not.toMatch(/max-height/);
    expect(rule(".composer-model-menu-effort")).toMatch(/overflow:\s*visible/);
    expect(rule(".composer-model-menu-effort")).not.toMatch(/overflow-y/);
    expect(rule(".composer-model")).toMatch(/min-width:\s*0/);
    expect(rule(".composer-model-button")).toMatch(/min-width:\s*0/);
    expect(rule(".composer-actions")).toMatch(/min-width:\s*0/);
    // The composer's own width, not the window's, decides when it wraps.
    expect(rule(".composer-frame")).toMatch(/container:\s*composer \/ inline-size/);
    expect(css).toMatch(/@container composer \(max-width: 32rem\) \{\s*\.composer-box \{\s*flex-wrap:\s*wrap;/);
  });
});

describe("Slash command menu", () => {
  const running = () => {
    const t = transcript();
    t.commands(reportedCommands);
    t.user("long task");
    t.status("running");
    return t;
  };

  it("opens on / with the harness-reported commands and inserts the picked one", async () => {
    const send = vi.spyOn(api, "sendThreadMessage").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(running().blocks);
    const composer = await screen.findByRole("combobox", { name: "Message" });
    await user.type(composer, "/");
    const menu = screen.getByRole("listbox", { name: "Commands" });
    expect(composer).toHaveAttribute("aria-expanded", "true");
    expect(within(menu).getAllByRole("option").map((option) => option.textContent)).toEqual([
      "/compact <instructions>Summarize the conversationPrompt",
      "/reviewReview a pull requestPrompt",
      "/usageShow plan usagePrompt",
      "/ship targetShip the current branch (project)Prompt",
      "StopStop the current turn",
      "Start freshEnd this session and start a new one here. The agent won't see the conversation so far",
    ]);
    await user.type(composer, "sh");
    expect(within(menu).getAllByRole("option")[0]).toHaveAttribute("aria-selected", "true");
    await user.keyboard("{Enter}");
    expect(composer).toHaveValue("/ship ");
    expect(screen.queryByRole("listbox")).not.toBeInTheDocument();
    expect(send).not.toHaveBeenCalled();
    await user.type(composer, "staging");
    await user.click(screen.getByRole("button", { name: "Steer" }));
    await waitFor(() =>
      expect(send).toHaveBeenCalledWith(thread.id, thread.resourceVersion, "/ship staging", "steer"),
    );
  });

  it("navigates with arrows, matches aliases, and closes on Escape", async () => {
    const user = userEvent.setup();
    renderThread(running().blocks);
    const composer = await screen.findByRole("combobox", { name: "Message" });
    await user.type(composer, "/");
    await user.keyboard("{ArrowDown}{ArrowDown}");
    const options = screen.getAllByRole("option");
    expect(options[2]).toHaveAttribute("aria-selected", "true");
    expect(composer).toHaveAttribute("aria-activedescendant", options[2].id);
    await user.keyboard("{ArrowUp}{ArrowUp}{ArrowUp}");
    expect(screen.getAllByRole("option").at(-1)).toHaveAttribute("aria-selected", "true");
    await user.type(composer, "cos");
    expect(screen.getByRole("option")).toHaveTextContent("/usage · /costShow plan usage");
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("listbox")).not.toBeInTheDocument();
    await user.type(composer, "t");
    expect(screen.getByRole("listbox")).toBeInTheDocument();
  });

  it("sends unknown /text as an ordinary prompt", async () => {
    const send = vi.spyOn(api, "sendThreadMessage").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(running().blocks);
    const composer = await screen.findByRole("combobox", { name: "Message" });
    await user.type(composer, "/deploy-now");
    expect(screen.getByRole("listbox")).toHaveTextContent(
      "No matching commands. Enter sends the text as a message.",
    );
    await user.keyboard("{Enter}");
    expect(send).not.toHaveBeenCalled();
    expect(screen.getByRole("list", { name: "Queued follow-ups" })).toHaveTextContent("/deploy-now");
  });

  it("runs Meridian controls instead of sending them", async () => {
    const send = vi.spyOn(api, "sendThreadMessage").mockResolvedValue({ thread });
    const session = vi.spyOn(api, "threadSession").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(running().blocks);
    const composer = await screen.findByRole("combobox", { name: "Message" });
    await user.type(composer, "/stop{Enter}");
    await waitFor(() =>
      expect(session).toHaveBeenCalledWith("cancel", thread.id, thread.resourceVersion),
    );
    expect(composer).toHaveValue("");
    expect(send).not.toHaveBeenCalled();
  });

  it("offers no Stop while idle and explains a harness that reported nothing", async () => {
    const t = transcript();
    t.user("hi");
    t.final("a1", "hello");
    t.status("idle");
    const user = userEvent.setup();
    renderThread(t.blocks);
    const composer = await screen.findByRole("combobox", { name: "Message" });
    await user.type(composer, "/");
    const menu = screen.getByRole("listbox");
    expect(menu).toHaveTextContent("mock has not reported commands for this session.");
    expect(within(menu).getAllByRole("option").map((option) => option.textContent)).toEqual([
      "Start freshEnd this session and start a new one here. The agent won't see the conversation so far",
    ]);
  });
});

describe("Steer and queue composer", () => {
  const running = () => {
    const t = transcript();
    t.user("long task");
    t.status("running");
    return t;
  };

  // Exercise the real message client: the replay contract is on the wire,
  // including keys generated for calls with no attachments or options.
  function messageRequests(respond: (attempt: number) => Response | Promise<Response>) {
    const requests: { key: string | null; body: unknown }[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (request) => {
      if (!(request instanceof Request) || !request.url.endsWith(`/threads/${thread.id}/messages`)) {
        return new Response(null, { status: 204 });
      }
      requests.push({ key: request.headers.get("Idempotency-Key"), body: await request.json() });
      return respond(requests.length);
    });
    return requests;
  }

  it.each([
    [400, "invalid", "Not sent"],
    [403, "forbidden", "Not sent"],
    [413, null, "Not sent"],
    [429, "rate_limited", "Not sent"],
    [503, "unavailable", "Delivery unconfirmed"],
  ] as const)("labels HTTP %i using the actual response status", async (status, code, label) => {
    const t = running();
    const requests = messageRequests(() => code === null
      ? new Response("Proxy rejected the upload", { status })
      : Response.json({ error: { code, message: "Request rejected" } }, { status }),
    );
    renderThread([...t.blocks]);
    await userEvent.type(await screen.findByLabelText("Message"), "follow up{Enter}");
    act(() => pushBlock(t.status("idle")));
    const queue = within(screen.getByRole("list", { name: "Queued follow-ups" }));
    expect(await queue.findByRole("alert")).toHaveTextContent(
      code === null ? "The request could not be completed" : "Request rejected",
    );
    expect(queue.getByText(/Not sent|Delivery unconfirmed/)).toHaveTextContent(label);
    expect(requests).toHaveLength(1);
  });

  it("offers steer and an editable queue while a turn is running", async () => {
    const t = running();
    const send = vi.spyOn(api, "sendThreadMessage").mockResolvedValue({ thread });
    const stored = vi.spyOn(Storage.prototype, "setItem");
    const user = userEvent.setup();
    renderThread(t.blocks);
    const composer = await screen.findByLabelText("Message");
    expect(screen.getByRole("button", { name: "Steer" })).toBeInTheDocument();
    expect(screen.getByText(/Steer delivers now/)).toBeInTheDocument();
    await user.type(composer, "look at tests{Enter}");
    expect(send).not.toHaveBeenCalled();
    const queue = screen.getByRole("list", { name: "Queued follow-ups" });
    expect(queue).toHaveTextContent("After this turn");
    expect(queue).toHaveTextContent("look at tests");
    expect(stored.mock.calls.some((call) => String(call[1]).includes("look at tests"))).toBe(
      false,
    );
    await user.click(screen.getByRole("button", { name: "Edit" }));
    expect(composer).toHaveValue("look at tests");
    expect(screen.queryByRole("list", { name: "Queued follow-ups" })).not.toBeInTheDocument();
    await user.type(composer, "{Enter}");
    await user.click(screen.getByRole("button", { name: "Remove queued follow-up" }));
    expect(screen.queryByRole("list", { name: "Queued follow-ups" })).not.toBeInTheDocument();
    await user.type(composer, "<img src=x onerror=alert(1)>");
    await user.click(screen.getByRole("button", { name: "Steer" }));
    await waitFor(() =>
      expect(send).toHaveBeenCalledWith(
        thread.id,
        thread.resourceVersion,
        "<img src=x onerror=alert(1)>",
        "steer",
      ),
    );
  });

  it("sends the queued follow-up once the turn is idle", async () => {
    const t = running();
    const send = vi.spyOn(api, "sendThreadMessage").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(t.blocks);
    const composer = await screen.findByLabelText("Message");
    await user.type(composer, "after the tools{Enter}");
    expect(send).not.toHaveBeenCalled();
    act(() => {
      pushBlock({
        id: "block-idle",
        messageId: "message-idle",
        messageSequence: 99,
        sequence: 1,
        role: "system",
        messageKind: "status",
        kind: "json",
        event: { type: "status", status: "idle" },
        createdAt: "2026-11-07T00:02:00Z",
      });
    });
    await waitFor(() =>
      expect(send).toHaveBeenCalledWith(thread.id, thread.resourceVersion, "after the tools"),
    );
  });

  it("does not spend an idle signal received during Steer on the next queued message", async () => {
    const t = running();
    let finishSteer!: (response: Response) => void;
    const requests = messageRequests((attempt) => attempt === 1
      ? new Promise((resolve) => { finishSteer = resolve; })
      : Response.json({ thread }));
    const user = userEvent.setup();
    renderThread([...t.blocks]);
    const composer = await screen.findByLabelText("Message");
    await user.type(composer, "later{Enter}adjust");
    await user.click(screen.getByRole("button", { name: "Steer" }));
    await waitFor(() => expect(requests).toHaveLength(1));
    expect(requests[0].body).toMatchObject({ content: "adjust", delivery: "steer" });
    act(() => pushBlock(t.status("idle")));
    const send = await screen.findByRole("button", { name: "Send" });
    await user.type(composer, "still drafting");
    expect(send).toBeDisabled();
    finishSteer(Response.json({ thread }));
    await waitFor(() => expect(send).toBeEnabled());
    expect(requests).toHaveLength(1);
    expect(screen.getByRole("button", { name: "Send now" })).toBeEnabled();
    act(() => pushBlock(t.status("running")));
    await screen.findByRole("button", { name: "Queue" });
    act(() => pushBlock(t.status("idle")));
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(requests[1].body).toMatchObject({ content: "later" });
    expect(composer).toHaveValue("still drafting");
  });

  it("keeps both same-tick file additions in order", async () => {
    const t = running();
    t.status("idle");
    const requests = messageRequests(() => Response.json({ thread }));
    renderThread(t.blocks);
    const composer = await screen.findByLabelText("Message");
    act(() => {
      fireEvent.paste(composer, { clipboardData: { files: [new File(["A"], "one.txt")] } });
      fireEvent.paste(composer, { clipboardData: { files: [new File(["B"], "two.txt")] } });
    });
    await screen.findByRole("button", { name: "Remove two.txt" });
    await userEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(requests).toHaveLength(1));
    expect(requests[0].body).toMatchObject({
      attachments: [{ name: "one.txt", data: "QQ==" }, { name: "two.txt", data: "Qg==" }],
    });
  });

  it("blocks same-tick submit until a pasted file belongs to the draft", async () => {
    const t = running();
    t.status("idle");
    const requests = messageRequests(() => Response.json({ thread }));
    const user = userEvent.setup();
    renderThread(t.blocks);
    const composer = await screen.findByLabelText("Message");
    await user.type(composer, "with file");
    act(() => {
      fireEvent.paste(composer, { clipboardData: { files: [new File(["A"], "one.txt")] } });
      fireEvent.keyDown(composer, { key: "Enter" });
    });
    await screen.findByRole("button", { name: "Remove one.txt" });
    expect(requests).toHaveLength(0);
    expect(composer).toHaveValue("with file");
    await user.keyboard("{Enter}");
    await waitFor(() => expect(requests).toHaveLength(1));
    expect(requests[0].body).toMatchObject({
      content: "with file", attachments: [{ name: "one.txt", data: "QQ==" }],
    });
  });

  it("reserves a same-tick paste before Edit can replace the draft", async () => {
    const user = userEvent.setup();
    renderThread(running().blocks);
    const composer = await screen.findByLabelText("Message");
    await user.type(composer, "queued{Enter}");
    const edit = screen.getByRole("button", { name: "Edit" });
    act(() => {
      fireEvent.paste(composer, { clipboardData: { files: [new File(["A"], "one.txt")] } });
      fireEvent.click(edit);
    });
    await screen.findByRole("button", { name: "Remove one.txt" });
    expect(composer).toHaveValue("");
    expect(screen.getByRole("list", { name: "Queued follow-ups" })).toHaveTextContent("queued");
  });

  it("keeps the new file when a same-tick removal drops an old one", async () => {
    const user = userEvent.setup();
    renderThread(running().blocks);
    const composer = await screen.findByLabelText("Message");
    await user.upload(screen.getByLabelText("Choose files"), new File(["A"], "one.txt"));
    const remove = await screen.findByRole("button", { name: "Remove one.txt" });
    act(() => {
      fireEvent.paste(composer, { clipboardData: { files: [new File(["B"], "two.txt")] } });
      fireEvent.click(remove);
    });
    await screen.findByRole("button", { name: "Remove two.txt" });
    await user.click(screen.getByRole("button", { name: "Queue" }));
    const queue = screen.getByRole("list", { name: "Queued follow-ups" });
    expect(queue).toHaveTextContent("two.txt");
    expect(queue).not.toHaveTextContent("one.txt");
  });

  it("does not restore submitted files into a same-tick paste for the next draft", async () => {
    const t = running();
    t.status("idle");
    const requests = messageRequests(() => Response.json({ thread }));
    const user = userEvent.setup();
    renderThread(t.blocks);
    const composer = await screen.findByLabelText("Message");
    await user.upload(screen.getByLabelText("Choose files"), new File(["A"], "one.txt"));
    await screen.findByRole("button", { name: "Remove one.txt" });
    await user.type(composer, "first");
    act(() => {
      fireEvent.keyDown(composer, { key: "Enter" });
      fireEvent.paste(composer, { clipboardData: { files: [new File(["B"], "two.txt")] } });
    });
    await screen.findByRole("button", { name: "Remove two.txt" });
    expect(screen.queryByRole("button", { name: "Remove one.txt" })).not.toBeInTheDocument();
    await user.type(composer, "second{Enter}");
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(requests[0].body).toMatchObject({ content: "first", attachments: [{ name: "one.txt" }] });
    expect(requests[1].body).toMatchObject({ content: "second", attachments: [{ name: "two.txt" }] });
  });

  it("locks a flushing follow-up and explicitly replays uncertain delivery only once", async () => {
    const t = running();
    let fail!: (reason: Error) => void;
    let finish!: (response: Response) => void;
    const requests = messageRequests((attempt) => attempt === 1
      ? new Promise((_, reject) => { fail = reject; })
      : new Promise((resolve) => { finish = resolve; }));
    const user = userEvent.setup();
    renderThread([...t.blocks]);
    const composer = await screen.findByLabelText("Message");
    await user.upload(screen.getByLabelText("Choose files"), new File(["one"], "notes.txt"));
    await screen.findByRole("button", { name: "Remove notes.txt" });
    await user.type(composer, "follow up{Enter}");
    act(() => pushBlock(t.status("idle")));
    await waitFor(() => expect(requests).toHaveLength(1));
    const queue = screen.getByRole("list", { name: "Queued follow-ups" });
    expect(queue).toHaveTextContent("Sending…");
    expect(within(queue).getByRole("button", { name: "Edit" })).toBeDisabled();
    expect(within(queue).getByRole("button", { name: "Remove queued follow-up" })).toBeDisabled();

    fail(new TypeError("response lost"));
    await within(queue).findByText("Delivery unconfirmed");
    expect(queue).toHaveTextContent("follow up (notes.txt)");
    expect(queue).not.toHaveTextContent("After this turn");
    // The POST may already have committed. Even a full later turn must
    // neither silently resend nor mistake transcript presence for delivery.
    vi.mocked(api.thread).mockResolvedValue({ ...thread, resourceVersion: 7 });
    act(() => pushBlock(t.user("follow up")));
    act(() => pushBlock(t.status("running")));
    await screen.findByRole("button", { name: "Queue" });
    act(() => pushBlock(t.status("idle")));
    const retry = within(queue).getByRole("button", { name: "Retry" });
    await waitFor(() => expect(retry).toBeEnabled());
    expect(requests).toHaveLength(1);
    await user.dblClick(retry);
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(retry).toBeDisabled();
    expect(requests[0].key).toBeTruthy();
    expect(requests[0].body).toMatchObject({
      content: "follow up", attachments: [{ name: "notes.txt", data: "b25l" }],
    });
    expect(requests[1]).toEqual(requests[0]);
    finish(Response.json({ thread }));
    await waitFor(() => expect(queue).not.toBeInTheDocument());
    expect(screen.getAllByText("follow up")).toHaveLength(1);
    expect(requests).toHaveLength(2);
  });

  it("refreshes a queued conflict and retries at the new version without waiting for another turn", async () => {
    const t = running();
    const updated = { ...thread, resourceVersion: 8 };
    const requests = messageRequests((attempt) => {
      if (attempt > 1) return Response.json({ thread: updated });
      // Only the conflict refresh (not the preceding idle event) sees v8.
      vi.mocked(api.thread).mockResolvedValue(updated);
      return Response.json({ error: { code: "conflict", message: "stale Thread" } }, { status: 409 });
    });
    const user = userEvent.setup();
    renderThread([...t.blocks]);
    await user.type(await screen.findByLabelText("Message"), "later{Enter}");
    act(() => pushBlock(t.status("idle")));
    const queue = screen.getByRole("list", { name: "Queued follow-ups" });
    await within(queue).findByText("Not sent");
    expect(within(queue).getByRole("alert")).toHaveTextContent("stale Thread");
    expect(requests).toHaveLength(1);
    await user.click(within(queue).getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(queue).not.toBeInTheDocument());
    expect(requests[0].key).toBeTruthy();
    expect(requests).toEqual([
      { key: requests[0].key, body: { expectedResourceVersion: 5, content: "later" } },
      { key: requests[0].key, body: { expectedResourceVersion: 8, content: "later" } },
    ]);
  });

  it("keeps a failed optimistic send separate from the next draft even at the file limit", async () => {
    const t = running();
    t.status("idle");
    let fail!: (reason: Error) => void;
    const requests = messageRequests((attempt) => attempt === 1
      ? new Promise((_, reject) => { fail = reject; })
      : Response.json({ thread }));
    const user = userEvent.setup();
    renderThread(t.blocks);
    const composer = await screen.findByLabelText("Message");
    const input = screen.getByLabelText("Choose files");
    await user.upload(input, new File(["A"], "same.txt"));
    await screen.findByRole("button", { name: "Remove same.txt" });
    await user.type(composer, "draft A{Enter}");
    const transcript = screen.getByRole("list", { name: "Thread transcript" });
    await within(transcript).findByText("draft A");
    await user.type(composer, "draft B");
    const files = Array.from({ length: 8 }, (_, i) => new File(["B"], i ? `b${i}.txt` : "same.txt"));
    await user.upload(input, files);
    await screen.findByRole("button", { name: "Remove b7.txt" });
    fail(new TypeError("response lost"));

    const queue = await screen.findByRole("list", { name: "Queued follow-ups" });
    expect(queue).toHaveTextContent("draft A (same.txt)");
    expect(within(transcript).queryByText("draft A")).not.toBeInTheDocument();
    expect(composer).toHaveValue("draft B");
    expect(within(queue).getByRole("button", { name: "Edit" })).toBeDisabled();
    await user.click(within(queue).getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(queue).not.toBeInTheDocument());
    expect(requests[0].key).toBeTruthy();
    expect(requests[0].body).toMatchObject({
      content: "draft A", attachments: [{ name: "same.txt", data: "QQ==" }],
    });
    expect(requests[1]).toEqual(requests[0]);
    expect(composer).toHaveValue("draft B");
    await user.type(composer, "{Enter}");
    await waitFor(() => expect(requests).toHaveLength(3));
    expect(requests[2].key).not.toBe(requests[0].key);
    expect(requests[2].body).toMatchObject({
      content: "draft B", attachments: files.map(({ name }) => ({ name, data: "Qg==" })),
    });
  });

  it("keeps a deleted newer draft empty and uses a fresh key for an edited failed message", async () => {
    const t = running();
    t.status("idle");
    let fail!: (reason: Error) => void;
    const requests = messageRequests((attempt) => attempt === 1
      ? new Promise((_, reject) => { fail = reject; })
      : Response.json({ thread }));
    const user = userEvent.setup();
    renderThread(t.blocks);
    const composer = await screen.findByLabelText("Message");
    await user.type(composer, "original{Enter}temporary");
    await user.clear(composer);
    fail(new TypeError("response lost"));
    await screen.findByText("Delivery unconfirmed");
    expect(composer).toHaveValue("");
    await user.click(screen.getByRole("button", { name: "Edit" }));
    expect(composer).toHaveValue("original");
    await user.type(composer, " edited{Enter}");
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(requests[1].key).not.toBe(requests[0].key);
    expect(requests[1].body).toMatchObject({ content: "original edited" });
  });

  it("replays an unchanged inline recovery on Enter, but a later identical message is new", async () => {
    const t = running();
    t.status("idle");
    const requests = messageRequests((attempt) => attempt === 1
      ? Response.json({ error: { code: "internal_error", message: "unknown" } }, { status: 500 })
      : Response.json({ thread }));
    const user = userEvent.setup();
    renderThread(t.blocks);
    const composer = await screen.findByLabelText("Message");
    await user.type(composer, "same{Enter}");
    await screen.findByRole("button", { name: "Retry" });
    expect(composer).toHaveValue("same");
    await user.type(composer, "{Enter}");
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(requests[0].key).toBeTruthy();
    expect(requests[1]).toEqual(requests[0]);
    expect(composer).toHaveValue("");
    await user.type(composer, "same{Enter}");
    await waitFor(() => expect(requests).toHaveLength(3));
    expect(requests[2].key).not.toBe(requests[0].key);
  });

  it("retains steer and the original key when editing a failed steer without changing it", async () => {
    const requests = messageRequests((attempt) => {
      if (attempt === 1) throw new TypeError("response lost");
      return Response.json({ thread });
    });
    const user = userEvent.setup();
    renderThread(running().blocks);
    const composer = await screen.findByLabelText("Message");
    await user.type(composer, "change course");
    await user.click(screen.getByRole("button", { name: "Steer" }));
    await user.click(await screen.findByRole("button", { name: "Edit" }));
    expect(composer).toHaveValue("change course");
    await user.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(requests[0].body).toMatchObject({ content: "change course", delivery: "steer" });
    expect(requests[1]).toEqual(requests[0]);
  });

  it("transfers a failed attachment to Edit and treats a same-name replacement as new", async () => {
    const t = running();
    t.models({ current: "vision", options: [{ id: "vision", label: "Vision" }], images: true });
    const create = vi.spyOn(URL, "createObjectURL").mockReturnValueOnce("blob:first").mockReturnValueOnce("blob:second");
    const revoke = vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
    const requests = messageRequests(() => { throw new TypeError("response lost"); });
    const image = (byte: number) => new File(
      [Uint8Array.of(0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, byte)],
      "same.png", { type: "image/png" },
    );
    const user = userEvent.setup();
    renderThread([...t.blocks]);
    const input = await screen.findByLabelText("Choose files");
    await user.upload(input, image(1));
    await screen.findByRole("button", { name: "Remove same.png" });
    await user.click(screen.getByRole("button", { name: "Queue" }));
    act(() => pushBlock(t.status("idle")));
    await screen.findByText("Delivery unconfirmed");
    await user.click(screen.getByRole("button", { name: "Edit" }));
    expect(revoke).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "Remove same.png" }));
    expect(revoke).toHaveBeenCalledWith("blob:first");
    await user.upload(input, image(2));
    await screen.findByRole("button", { name: "Remove same.png" });
    await user.click(screen.getByRole("button", { name: "Send" }));
    await screen.findByText("Delivery unconfirmed");
    expect(create).toHaveBeenCalledTimes(2);
    expect(requests).toHaveLength(2);
    expect(requests[1].body).not.toEqual(requests[0].body);
    expect(requests[1].key).not.toBe(requests[0].key);
    await user.click(screen.getByRole("button", { name: "Remove queued follow-up" }));
    expect(revoke.mock.calls).toEqual([["blob:first"], ["blob:second"]]);
    expect(screen.queryByRole("button", { name: "Retry" })).not.toBeInTheDocument();
  });

  it("hides steer when the adapter cannot inject at a tool boundary", async () => {
    vi.spyOn(api, "harnessProfiles").mockResolvedValue({
      items: [{
        name: "opencode",
        structured: true,
        adapterKind: "acp",
        protocol: "meridian.adapter.v1",
        pty: false,
      }],
    });
    const t = running();
    const send = vi.spyOn(api, "sendThreadMessage").mockResolvedValue({
      thread: { ...thread, harness: "opencode" },
    });
    const user = userEvent.setup();
    renderThread(t.blocks, { ...thread, harness: "opencode" });
    const composer = await screen.findByLabelText("Message");
    expect(screen.queryByRole("button", { name: "Steer" })).not.toBeInTheDocument();
    expect(screen.getByText(/cannot steer/i)).toBeInTheDocument();
    await user.type(composer, "later{Enter}");
    expect(send).not.toHaveBeenCalled();
    expect(screen.getByRole("list", { name: "Queued follow-ups" })).toHaveTextContent("later");
  });
});

describe("Composer delivery helpers", () => {
  it("steers only where the adapter has a mid-turn inject", () => {
    expect(adapterCanSteer("pi")).toBe(true);
    expect(adapterCanSteer("codex")).toBe(true);
    expect(adapterCanSteer("mock")).toBe(true);
    expect(adapterCanSteer("acp")).toBe(false);
    expect(adapterCanSteer("claude")).toBe(false);
    expect(profileAdapterKind([{ name: "pi", structured: true, adapterKind: "pi", pty: false }], "pi")).toBe(
      "pi",
    );
    expect(composerBusyHint("acp", false)).toMatch(/cannot steer/i);
  });
});

describe("Thread markdown", () => {
  it("renders no raw HTML, no remote images, and only safe links", () => {
    const view = render(
      <ThreadMarkdown
        text={[
          "<img src=x onerror=alert(1)> <script>alert(1)</script>",
          "[web](https://example.com/a) [js](javascript:alert(1)) [data](data:text/html,x)",
          "[local](/threads/thread-1/delete) ![pixel](https://evil.example/leak?secret=1)",
          "",
          "```sh",
          "make test",
          "```",
        ].join("\n")}
      />,
    );
    expect(view.container.querySelector("script, img, iframe")).toBeNull();
    expect(view.container.textContent).toContain("<script>alert(1)</script>");
    const links = Array.from(view.container.querySelectorAll("a"));
    expect(links.map((link) => link.getAttribute("href"))).toEqual([
      "https://example.com/a",
      "https://evil.example/leak?secret=1",
    ]);
    for (const link of links) {
      expect(link).toHaveAttribute("target", "_blank");
      expect(link.getAttribute("rel")).toContain("noopener");
      expect(link.getAttribute("rel")).toContain("noreferrer");
    }
    expect(screen.getByText("Image: pixel").tagName).toBe("A");
    expect(screen.getByText("js").tagName).toBe("SPAN");
    expect(screen.getByText("local").tagName).toBe("SPAN");
    expect(view.container.querySelector("pre code")).toHaveTextContent("make test");
  });

  it("opens the picker by keyboard and tabs straight from Attach files to Message", async () => {
    const user = userEvent.setup();
    renderThread([]);
    const attach = await screen.findByRole("button", { name: "Attach files" });
    const picker = vi.spyOn(screen.getByLabelText("Choose files"), "click");
    attach.focus();
    await user.keyboard("{Enter}");
    expect(picker).toHaveBeenCalledTimes(1);
    await user.tab();
    expect(screen.getByLabelText("Message")).toHaveFocus();
  });

  it("attaches a file from the picker, removes the chip, and sends it", async () => {
    const t = transcript();
    t.user("hi");
    t.status("idle");
    const send = vi.spyOn(api, "sendThreadMessage").mockResolvedValue({ thread });
    const user = userEvent.setup();
    renderThread(t.blocks);
    const input = await screen.findByLabelText("Choose files");
    const file = new File(["hello notes"], "notes.txt", { type: "text/plain" });
    await user.upload(input, file);
    expect(await screen.findByRole("button", { name: "Remove notes.txt" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Remove notes.txt" }));
    expect(screen.queryByRole("button", { name: "Remove notes.txt" })).not.toBeInTheDocument();
    await user.upload(input, file);
    await user.type(await screen.findByLabelText("Message"), "see this{Enter}");
    await waitFor(() =>
      expect(send).toHaveBeenCalledWith(
        thread.id,
        thread.resourceVersion,
        "see this",
        expect.objectContaining({
          attachments: [expect.objectContaining({ name: "notes.txt", mediaType: "text/plain" })],
        }),
      ),
    );
  });

  it("adds an image thumbnail from the clipboard and a file from a drop", async () => {
    const t = transcript();
    t.user("hi");
    t.status("idle");
    t.models({
      current: "vision",
      options: [{ id: "vision", label: "Vision" }],
      images: true,
    });
    renderThread(t.blocks);
    const png = new File(
      [Uint8Array.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0])],
      "shot.png",
      { type: "image/png" },
    );
    const composer = await screen.findByLabelText("Message");
    fireEvent.paste(composer, { clipboardData: { files: [png], items: [] } });
    const chip = await screen.findByRole("button", { name: "Remove shot.png" });
    expect(chip.closest("li")?.querySelector("img")).not.toBeNull();
    const notes = new File(["notes"], "notes.txt", { type: "text/plain" });
    const column = document.querySelector(".thread-conversation");
    if (!column) throw new Error("missing thread");
    fireEvent.drop(column, { dataTransfer: { files: [notes], types: ["Files"] } });
    expect(await screen.findByRole("button", { name: "Remove notes.txt" })).toBeInTheDocument();
  });

  it("explains an oversized file and refuses an image the model cannot take", async () => {
    const t = transcript();
    t.user("hi");
    t.status("idle");
    const user = userEvent.setup();
    renderThread(t.blocks);
    const input = await screen.findByLabelText("Choose files");
    await user.upload(input, new File([new Uint8Array(4 * 1024 * 1024 + 1)], "notes.txt", { type: "text/plain" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("This file is larger than 4 MB.");
    const png = new File(
      [Uint8Array.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a])],
      "shot.png",
      { type: "image/png" },
    );
    fireEvent.paste(await screen.findByLabelText("Message"), {
      clipboardData: { files: [png], items: [] },
    });
    expect(await screen.findByRole("alert")).toHaveTextContent("This model can't take images.");
    expect(screen.queryByRole("button", { name: "Remove shot.png" })).not.toBeInTheDocument();
  });

  it("shows an attachment chip on a sent message", async () => {
    const t = transcript();
    t.user("look");
    const block = t.blocks.at(-1);
    if (!block) throw new Error("missing message");
    block.attachments = [
      {
        name: "shot.png",
        mediaType: "image/png",
        size: 12,
        path: ".meridian/attachments/0123456789abcdef/1-shot.png",
        kind: "image",
      },
      {
        name: "notes.txt",
        mediaType: "text/plain",
        size: 5,
        path: ".meridian/attachments/0123456789abcdef/2-notes.txt",
        kind: "file",
      },
    ];
    renderThread(t.blocks);
    expect(await screen.findByText("shot.png")).toBeInTheDocument();
    expect(screen.getByText("notes.txt")).toBeInTheDocument();
    expect(screen.getByText("look")).toBeInTheDocument();
  });

  it("allows only absolute http, https, and mailto targets", () => {
    expect(safeLinkTarget("https://example.com")).toBe("https://example.com/");
    expect(safeLinkTarget("mailto:a@example.com")).toBe("mailto:a@example.com");
    expect(safeLinkTarget(" JAVASCRIPT:alert(1)")).toBeUndefined();
    expect(safeLinkTarget("vbscript:x")).toBeUndefined();
    expect(safeLinkTarget("/ui/threads")).toBeUndefined();
    expect(safeLinkTarget("#fn-1")).toBeUndefined();
    expect(safeLinkTarget(undefined)).toBeUndefined();
  });

  it("parses safe workspace file targets and rejects traversal or app routes", () => {
    expect(safeWorkspaceFileTarget("frontend/src/App.tsx:42")).toEqual({
      path: "frontend/src/App.tsx",
      line: 42,
    });
    expect(safeWorkspaceFileTarget("file:///workspace/internal/app/threads.go#L10-L20")).toEqual({
      path: "internal/app/threads.go",
      line: 10,
    });
    expect(safeWorkspaceFileTarget("README.md")).toEqual({
      path: "README.md",
      line: undefined,
    });
    expect(safeWorkspaceFileTarget("../etc/passwd")).toBeUndefined();
    expect(safeWorkspaceFileTarget("file:///etc/passwd")).toBeUndefined();
    expect(safeWorkspaceFileTarget("/ui/threads")).toBeUndefined();
    expect(safeWorkspaceFileTarget("/api/v1/threads")).toBeUndefined();
    expect(safeWorkspaceFileTarget("javascript:alert(1)")).toBeUndefined();
    expect(safeWorkspaceFileTarget("#fn-1")).toBeUndefined();
    expect(safeWorkspaceFileTarget("notes")).toBeUndefined();
  });

  it("opens clickable workspace file links in the Capsule Files pane", async () => {
    const openFile = vi.fn();
    const user = userEvent.setup();
    render(
      <CapsuleToolsContext.Provider value={{ openChanges: vi.fn(), openFile }}>
        <ThreadMarkdown text="Check [App.tsx](frontend/src/App.tsx:42) and [threads.go](file:///workspace/internal/app/threads.go#L18)." />
      </CapsuleToolsContext.Provider>,
    );

    const appLink = await screen.findByRole("button", { name: "App.tsx" });
    await user.click(appLink);
    expect(openFile).toHaveBeenCalledWith("frontend/src/App.tsx", 42);

    const goLink = screen.getByRole("button", { name: "threads.go" });
    await user.click(goLink);
    expect(openFile).toHaveBeenCalledWith("internal/app/threads.go", 18);
  });

  it("shows a one-click copy button and timestamp on messages", async () => {
    const t = transcript();
    t.user("ping");
    t.status("running");
    t.final("a1", "Use `make test` to verify.");
    t.status("idle");
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue(undefined);
    renderThread(t.blocks);

    await screen.findByText("make test");
    const copyButtons = screen.getAllByRole("button", { name: "Copy message" });
    expect(copyButtons.length).toBeGreaterThanOrEqual(2);
    expect(document.querySelectorAll(".chat-message-time").length).toBeGreaterThanOrEqual(2);

    await user.click(copyButtons[1]);
    expect(writeText).toHaveBeenCalledWith("Use `make test` to verify.");
    expect(await screen.findByRole("button", { name: "Copied message" })).toBeInTheDocument();
  });

  it("renders markdown inside expanded thought blocks", async () => {
    const t = transcript();
    t.user("explain");
    t.status("running");
    t.thought("th-1", "Check **ThreadMarkdown** and `safeLinkTarget`.");
    t.final("a1", "Done.");
    t.status("idle");
    const user = userEvent.setup();
    renderThread(t.blocks);

    const toggle = await screen.findByRole("button", { name: /^Thought/ });
    await user.click(toggle);
    const strong = await screen.findByText("ThreadMarkdown");
    expect(strong.tagName).toBe("STRONG");
    expect(strong.closest(".thought-body")).not.toBeNull();
    expect(screen.getByText("safeLinkTarget").tagName).toBe("CODE");
  });

  it("humanizes tool rows, shows mini-diffs and input/output drawers, and offers a turn file-change chip", async () => {
    const t = transcript();
    t.user("fix greeting");
    t.status("running");
    t.tool(
      "t1",
      "edit_file",
      JSON.stringify({
        file_path: "frontend/src/App.tsx",
        old_string: "const title = 'old';",
        new_string: "const title = 'new';\nconst subtitle = 'ready';",
      }),
    );
    t.result("t1", "Updated frontend/src/App.tsx");
    t.tool("t2", "bash", JSON.stringify({ command: "go test ./internal/webui" }));
    t.result("t2", "ok  github.com/OrlojHQ/meridian/internal/webui");
    t.final("a1", "Updated the greeting.");
    t.status("idle");

    const openChanges = vi.fn();
    const user = userEvent.setup();
    renderThread(t.blocks, thread, { openChanges, openFile: vi.fn() });

    const changesChip = await screen.findByRole("button", { name: /1 file changed/ });
    expect(changesChip).toHaveTextContent("+2");
    expect(changesChip).toHaveTextContent("−1");
    await user.click(changesChip);
    expect(openChanges).toHaveBeenCalledTimes(1);

    await user.click(screen.getByRole("button", { name: /Ran 2 tools/ }));
    const editRow = screen.getByRole("button", { name: /edit_file.*frontend\/src\/App\.tsx/ });
    await user.click(editRow);
    const diff = screen.getByLabelText("Diff for frontend/src/App.tsx");
    expect(diff).toHaveTextContent("- const title = 'old';");
    expect(diff).toHaveTextContent("+ const title = 'new';");
    expect(diff).toHaveTextContent("+ const subtitle = 'ready';");
    expect(screen.getByText("Updated frontend/src/App.tsx")).toBeInTheDocument();

    const bashRow = screen.getByRole("button", { name: /bash.*go test \.\/internal\/webui/ });
    await user.click(bashRow);
    expect(screen.getByText("Input")).toBeInTheDocument();
    expect(screen.getByText(/ok\s+github\.com\/OrlojHQ\/meridian\/internal\/webui/)).toBeInTheDocument();
  });

  it("ignores file drops cleanly after the composer unmounts", () => {
    const t = transcript();
    t.user("hello");
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const renderConv = (canCompose: boolean) => (
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <ThreadConversation
            thread={thread}
            blocks={t.blocks}
            raw={false}
            canCompose={canCompose}
            stopPending={false}
            onRefresh={async () => undefined}
          />
        </MemoryRouter>
      </QueryClientProvider>
    );

    const { container, rerender } = render(renderConv(true));
    rerender(renderConv(false));
    const root = container.querySelector(".thread-conversation")!;
    const file = new File(["hi"], "note.txt", { type: "text/plain" });
    expect(() =>
      fireEvent.drop(root, {
        dataTransfer: { types: ["Files"], files: [file] },
      }),
    ).not.toThrow();
  });
});
