import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { useRef } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { Thread, ThreadBlock } from "../api/generated/types.gen";
import { ContextMeter } from "../components/ContextMeter";
import { DeliveryDecision } from "../components/DeliveryDecision";
import { ThreadConversation } from "../components/ThreadConversation";
import { CopyButton } from "../components/ui/CopyButton";
import { SmoothDisclosure, useFlipList, useSlidingIndicator } from "../components/ui/motion";
import { transcript } from "./threadFixtures";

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
});
