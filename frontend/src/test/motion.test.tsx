import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useNavigate } from "react-router-dom";
import { useRef } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { CoordinationRequest, NoteProposalSummary, Project, Thread, ThreadBlock } from "../api/generated/types.gen";
import { ContextMeter } from "../components/ContextMeter";
import { DeliveryDecision } from "../components/DeliveryDecision";
import { NoteProposalReview } from "../components/NoteProposalReview";
import { NotesToReview } from "../components/NotesToReview";
import { ReviewCommentCard } from "../components/ReviewComments";
import { SpawnDecision } from "../components/SpawnApprovals";
import { ThreadConversation } from "../components/ThreadConversation";
import { ThreadPlanCard } from "../components/ThreadPlanCard";
import { CopyButton } from "../components/ui/CopyButton";
import { SmoothDisclosure, useFlipList, usePresence, useSlidingIndicator } from "../components/ui/motion";
import { transcript } from "./threadFixtures";

const originalUserAgent = navigator.userAgent;

function mockBrowserUserAgent() {
  Object.defineProperty(navigator, "userAgent", {
    configurable: true,
    value: "Mozilla/5.0 Chrome/130.0.0.0",
  });
}

function MotionProbe({ signature, order }: { signature: string; order: string[] }) {
  const ref = useRef<HTMLDivElement>(null);
  const slide = useSlidingIndicator(ref, ".is-on", [signature], "y");
  useFlipList(ref, "[data-flip-id]", "data-flip-id", signature);
  return (
    <div ref={ref}>
      <span data-ready={String(slide.ready)} style={slide.style} />
      {order.map((id) => (
        <div key={id} data-flip-id={id} className={id === order[0] ? "is-on" : undefined}>
          {id}
        </div>
      ))}
    </div>
  );
}

function DisclosureProbe({ open }: { open: boolean }) {
  return (
    <SmoothDisclosure open={open}>
      <p>Hidden until opened</p>
    </SmoothDisclosure>
  );
}

afterEach(() => {
  cleanup();
  Object.defineProperty(navigator, "userAgent", { configurable: true, value: originalUserAgent });
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe("motion primitives", () => {
  it("does not throw for zero-size layout or reduced motion", () => {
    const view = render(<MotionProbe signature="a|b" order={["a", "b"]} />);
    expect(view.container.querySelector("[data-ready='false']")).toBeTruthy();
    view.rerender(<MotionProbe signature="b|a" order={["b", "a"]} />);
    expect(screen.getByText("b")).toBeInTheDocument();

    vi.spyOn(window, "matchMedia").mockImplementation(
      () =>
        ({
          matches: true,
          addEventListener: () => undefined,
          removeEventListener: () => undefined,
        }) as unknown as MediaQueryList,
    );
    view.rerender(<MotionProbe signature="a|b" order={["a", "b"]} />);
    expect(screen.getByText("a")).toBeInTheDocument();
  });

  it("mounts a disclosure only while it is open", () => {
    const view = render(<DisclosureProbe open={false} />);
    expect(screen.queryByText("Hidden until opened")).not.toBeInTheDocument();
    view.rerender(<DisclosureProbe open />);
    expect(screen.getByText("Hidden until opened")).toBeInTheDocument();
    view.rerender(<DisclosureProbe open={false} />);
    expect(screen.queryByText("Hidden until opened")).not.toBeInTheDocument();
  });

  it("finishes disclosure close on grid-template-rows or fallback timeout instead of early opacity end", () => {
    mockBrowserUserAgent();
    vi.useFakeTimers();
    const onCollapsed = vi.fn();
    const view = render(
      <SmoothDisclosure open onCollapsed={onCollapsed}>
        <p>Panel body</p>
      </SmoothDisclosure>,
    );
    view.rerender(
      <SmoothDisclosure open={false} onCollapsed={onCollapsed}>
        <p>Panel body</p>
      </SmoothDisclosure>,
    );
    const collapse = view.container.querySelector(".ui-collapse") as HTMLElement;
    expect(collapse).toBeTruthy();

    const opacityEnd = new Event("transitionend", { bubbles: true });
    Object.defineProperty(opacityEnd, "propertyName", { value: "opacity" });
    fireEvent(collapse, opacityEnd);
    expect(screen.getByText("Panel body")).toBeInTheDocument();
    expect(onCollapsed).not.toHaveBeenCalled();

    act(() => {
      vi.advanceTimersByTime(260);
    });
    expect(screen.queryByText("Panel body")).not.toBeInTheDocument();
    expect(onCollapsed).toHaveBeenCalledTimes(1);
  });

  it("drops usePresence via fallback timeout when transitionend never fires", () => {
    mockBrowserUserAgent();
    vi.useFakeTimers();
    function PresenceProbe({ open }: { open: boolean }) {
      const presence = usePresence(open);
      return <div data-present={String(presence.present)} data-shown={String(presence.shown)} />;
    }
    const view = render(<PresenceProbe open />);
    expect(view.container.querySelector("[data-present='true'][data-shown='true']")).toBeTruthy();
    view.rerender(<PresenceProbe open={false} />);
    expect(view.container.querySelector("[data-present='true'][data-shown='false']")).toBeTruthy();
    act(() => {
      vi.advanceTimersByTime(260);
    });
    expect(view.container.querySelector("[data-present='false'][data-shown='false']")).toBeTruthy();
  });
});

describe("copy, delivery, meter, and jump motion", () => {
  it("returns Copy after the copied confirmation and keeps a clipboard failure", async () => {
    vi.useFakeTimers();
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
    render(<CopyButton text="abc" label="Path" />);
    fireEvent.click(screen.getByRole("button", { name: "Path: abc" }));
    await act(async () => {
      await Promise.resolve();
    });
    expect(screen.getByRole("button", { name: "Path: abc" })).toHaveTextContent("Copied");
    expect(screen.getByRole("status")).toHaveTextContent("Copied");
    act(() => {
      vi.advanceTimersByTime(1600);
    });
    expect(screen.getByRole("button", { name: "Path: abc" })).toHaveTextContent("Copy");

    writeText.mockRejectedValueOnce(new Error("denied"));
    fireEvent.click(screen.getByRole("button", { name: "Path: abc" }));
    await act(async () => {
      await Promise.resolve();
    });
    expect(screen.getByRole("status")).toHaveTextContent("did not allow clipboard access");
  });

  it("unlocks delivery only after approve is typed and inspection has loaded", async () => {
    vi.spyOn(api, "delivery").mockResolvedValue({
      id: "delivery-1",
      capsuleId: "capsule-1",
      projectId: "project-1",
      state: "proposed",
      action: "open_pull_request",
      proposedBy: "agent",
      approved: false,
      remoteBranch: "feature",
      destinationRef: "refs/heads/feature",
      createdAt: "2026-11-01T00:00:00Z",
      updatedAt: "2026-11-01T00:00:00Z",
      resourceVersion: 1,
    });
    vi.spyOn(api, "capsule").mockResolvedValue({
      id: "capsule-1",
      projectId: "project-1",
      name: "capsule",
      state: "Ready",
      role: "primary",
      createdAt: "2026-11-01T00:00:00Z",
      updatedAt: "2026-11-01T00:00:00Z",
      resourceVersion: 1,
    } as never);
    vi.spyOn(api, "deliveryInspection").mockResolvedValue({
      capsuleResourceVersion: 1,
      head: "a".repeat(40),
      tree: "b".repeat(40),
      branch: "feature",
      defaultBranch: "main",
      dirty: false,
      aheadCount: 1,
      unpushedCount: 1,
      hasDeliverableChanges: true,
    });
    vi.spyOn(api, "capsuleMedia").mockResolvedValue({ items: [] });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <DeliveryDecision capsuleId="capsule-1" deliveryId="delivery-1" />
      </QueryClientProvider>,
    );
    const button = await screen.findByRole("button", { name: "Approve Delivery" });
    expect(button).toBeDisabled();
    expect(button).not.toHaveClass("is-unlocked");
    fireEvent.change(screen.getByLabelText("Approve confirmation"), { target: { value: "approve" } });
    expect(button).toBeEnabled();
    expect(button).toHaveClass("is-unlocked");
    fireEvent.change(screen.getByLabelText("Approve confirmation"), { target: { value: "nope" } });
    expect(button).not.toHaveClass("is-unlocked");
  });

  it("sweeps the context meter when usage drops sharply", () => {
    const view = render(<ContextMeter usage={{ tokens: 90, window: 100 }} harness="codex" />);
    expect(document.querySelector(".context-meter-sweep")).toBeNull();
    view.rerender(<ContextMeter usage={{ tokens: 70, window: 100 }} harness="codex" />);
    expect(document.querySelector(".context-meter-sweep")).toBeTruthy();
    view.rerender(<ContextMeter usage={{ tokens: 68, window: 100 }} harness="codex" />);
    expect(document.querySelectorAll(".context-meter-sweep")).toHaveLength(1);
  });

  it("shows the jump live dot only while scrolled away during active work", async () => {
    vi.spyOn(api, "harnessProfiles").mockResolvedValue({ items: [] });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const thread = {
      id: "thread-motion",
      capsuleId: "capsule-motion",
      harness: "codex",
      state: "active",
      encryptedAtRest: true,
      messageCount: 1,
      encryptedBytes: 0,
      createdAt: "2026-11-28T00:00:00Z",
      updatedAt: "2026-11-28T00:00:00Z",
      resourceVersion: 1,
    } satisfies Thread;
    const running = transcript();
    running.user("Keep going");
    running.status("running");
    const idle = transcript();
    idle.user("Done");
    idle.final("a1", "Finished.");
    idle.status("idle");

    function mount(blocks: ThreadBlock[], run: Thread["currentRunState"]) {
      return render(
        <QueryClientProvider client={client}>
          <MemoryRouter>
            <ThreadConversation
              thread={{ ...thread, currentRunState: run }}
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

    const away = () => {
      const scroller = document.querySelector(".thread-scroll") as HTMLElement;
      Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 800 });
      Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 100 });
      Object.defineProperty(scroller, "scrollTop", { configurable: true, value: 0 });
      fireEvent.scroll(scroller);
    };

    const working = mount(running.blocks, "Running");
    expect(document.querySelector(".chat-jump-live")).toBeNull();
    away();
    expect(document.querySelector(".chat-jump.is-visible")).toBeTruthy();
    expect(document.querySelector(".chat-jump-live")).toBeTruthy();
    working.unmount();

    mount(idle.blocks, "Succeeded");
    away();
    expect(document.querySelector(".chat-jump.is-visible")).toBeTruthy();
    expect(document.querySelector(".chat-jump-live")).toBeNull();
  });

  it("clears leaving rows in NotesToReview under browser motion", async () => {
    mockBrowserUserAgent();
    vi.useFakeTimers();
    const proposal: NoteProposalSummary = {
      id: "prop-1",
      projectId: "proj-1",
      name: "conventions",
      state: "pending",
      origin: "agent",
      delete: false,
      digest: "sha256:abc",
      baseRevision: 1,
      currentRevision: 1,
      size: 42,
      createdAt: "2026-11-01T00:00:00Z",
      expiresAt: "2026-11-08T00:00:00Z",
    };
    const project = { id: "proj-1", name: "Meridian" } as Project;
    vi.spyOn(api, "pendingNoteProposals").mockResolvedValue({ items: [proposal] });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    client.setQueryData(["note-proposals", "pending"], { items: [proposal] });

    render(
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <NotesToReview projects={[project]} />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    expect(screen.getByText("conventions.md")).toBeInTheDocument();

    act(() => {
      client.setQueryData(["note-proposals", "pending"], { items: [] });
      vi.advanceTimersByTime(0);
    });
    expect(document.querySelector(".notes-to-review li.is-leaving")).toBeTruthy();

    act(() => {
      vi.advanceTimersByTime(220);
    });
    expect(screen.queryByLabelText("Notes to review")).not.toBeInTheDocument();
  });

  it("removes a review comment even when transitionend never fires", () => {
    mockBrowserUserAgent();
    vi.useFakeTimers();
    const remove = vi.fn();
    render(
      <ReviewCommentCard
        comment={{
          id: "c-1",
          path: "src/app.ts",
          side: "new",
          startLine: 10,
          endLine: 10,
          excerpt: [],
          omitted: 0,
          body: "Check null",
        }}
        review={{ comments: [], add: vi.fn(), update: vi.fn(), remove, clear: vi.fn(), clearSubmitted: vi.fn() }}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: /Remove comment/ }));
    expect(remove).not.toHaveBeenCalled();
    act(() => {
      vi.advanceTimersByTime(260);
    });
    expect(remove).toHaveBeenCalledWith("c-1");
    expect(remove).toHaveBeenCalledTimes(1);
  });

  it("does not leave SpawnDecision dimmed when approval fails", async () => {
    vi.spyOn(api, "approveCoordinationRequest").mockRejectedValue(new Error("conflict"));
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    const request: CoordinationRequest = {
      id: "req-1",
      grantId: "grant-1",
      capsuleId: "cap-1",
      key: "spawn-1",
      kind: "spawn",
      linkId: "link-1",
      state: "pending_approval",
      createdAt: "2026-11-01T00:00:00Z",
      updatedAt: "2026-11-01T00:00:00Z",
      resourceVersion: 1,
    };
    const view = render(
      <QueryClientProvider client={client}>
        <SpawnDecision request={request} />
      </QueryClientProvider>,
    );
    fireEvent.click(screen.getByRole("button", { name: "Approve spawn" }));
    expect(await screen.findByRole("alert")).toBeInTheDocument();
    expect(view.container.querySelector(".spawn-decision")).not.toHaveClass("is-leaving");
  });

  it("resets NoteProposalReview resolved styling when navigating to another proposal", async () => {
    const proposal = (id: string) => ({
      proposal: {
        id,
        projectId: "proj-1",
        name: `${id}-note`,
        state: "pending" as const,
        origin: "agent" as const,
        delete: false,
        digest: "sha256:abc",
        baseRevision: 1,
        currentRevision: 1,
        size: 12,
        createdAt: "2026-11-01T00:00:00Z",
        expiresAt: "2026-11-08T00:00:00Z",
      } satisfies NoteProposalSummary,
      content: "hello",
      currentContent: "",
      currentLive: false,
      credentialShaped: false,
    });
    vi.spyOn(api, "projects").mockResolvedValue({ items: [] });
    vi.spyOn(api, "noteProposal").mockImplementation(async (id) => proposal(id));
    vi.spyOn(api, "approveNoteProposal").mockResolvedValue(proposal("p1").proposal);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });

    function NavButton() {
      const navigate = useNavigate();
      return <button type="button" onClick={() => navigate("/proposals/p2")}>Next proposal</button>;
    }
    const view = render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={["/proposals/p1"]}>
          <NavButton />
          <Routes>
            <Route path="/proposals/:proposalId" element={<NoteProposalReview />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );
    fireEvent.click(await screen.findByRole("button", { name: "Approve" }));
    await act(async () => {
      await Promise.resolve();
    });
    expect(view.container.querySelector(".note-review")).toHaveClass("is-resolved", "is-approve");

    fireEvent.click(screen.getByRole("button", { name: "Next proposal" }));
    await screen.findByText("p2-note.md");
    expect(view.container.querySelector(".note-review")).not.toHaveClass("is-resolved");
  });

  it("keeps just-completed plan step flash across rapid streaming re-renders", () => {
    vi.useFakeTimers();
    const initial = {
      steps: [
        { title: "Inspect", status: "in_progress" as const },
        { title: "Ship", status: "pending" as const },
      ],
      more: 0,
    };
    const done = {
      steps: [
        { title: "Inspect", status: "completed" as const },
        { title: "Ship", status: "in_progress" as const },
      ],
      more: 0,
    };
    const view = render(<ThreadPlanCard plan={initial} active />);
    view.rerender(<ThreadPlanCard plan={done} active />);
    expect(document.querySelector(".plan-step.is-just-completed")).toHaveTextContent("Inspect");

    // A streaming re-render 20ms later must not strip the flash early.
    act(() => {
      vi.advanceTimersByTime(20);
    });
    view.rerender(<ThreadPlanCard plan={{ ...done, steps: [...done.steps] }} active />);
    expect(document.querySelector(".plan-step.is-just-completed")).toHaveTextContent("Inspect");

    act(() => {
      vi.advanceTimersByTime(360);
    });
    expect(document.querySelector(".plan-step.is-just-completed")).toBeNull();
  });

  it("keeps Stop available in ThreadComposer when retry is active during a running turn", async () => {
    vi.spyOn(api, "harnessProfiles").mockResolvedValue({ items: [] });
    vi.spyOn(api, "sendThreadMessage").mockRejectedValue(new Error("network down"));
    const onStop = vi.fn();
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const baseThread = {
      id: "thread-stop-retry",
      capsuleId: "capsule-stop-retry",
      harness: "codex",
      state: "active",
      encryptedAtRest: true,
      messageCount: 1,
      encryptedBytes: 0,
      createdAt: "2026-11-28T00:00:00Z",
      updatedAt: "2026-11-28T00:00:00Z",
      resourceVersion: 1,
    } satisfies Thread;
    const running = transcript();
    running.user("Work");
    running.status("running");

    const viewFor = (runState: Thread["currentRunState"], blocks: ThreadBlock[]) => (
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <ThreadConversation
            thread={{ ...baseThread, currentRunState: runState }}
            blocks={blocks}
            raw={false}
            canCompose
            stopPending={false}
            onStop={onStop}
            onRefresh={async () => undefined}
          />
        </MemoryRouter>
      </QueryClientProvider>
    );

    const view = render(viewFor("Succeeded", []));
    const input = screen.getByLabelText("Message");
    fireEvent.change(input, { target: { value: "Follow up" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    expect(await screen.findByRole("button", { name: "Retry" })).toBeInTheDocument();

    view.rerender(viewFor("Running", running.blocks));
    expect(screen.getByRole("button", { name: "Retry" })).toBeInTheDocument();
    const stop = screen.getByRole("button", { name: "Stop" });
    expect(stop).toBeEnabled();
    fireEvent.click(stop);
    expect(onStop).toHaveBeenCalledTimes(1);
  });
});
