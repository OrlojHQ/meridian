import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";

import { EventActivity, RunDetail } from "../App";
import { api } from "../api/client";
import { followRunEvents, runEventLimit } from "../api/events";
import type { RunEvent } from "../api/generated/types.gen";

const event = (sequence: number, type = "run.runtime_event", metadata?: RunEvent["metadata"]): RunEvent =>
  ({ sequence, type, metadata, timestamp: "2026-08-23T00:00:01Z" });

const page = (items: RunEvent[], more = false) =>
  ({ items, nextCursor: items.at(-1)?.sequence ?? 0, more });

function stream(items: RunEvent[], close = false) {
  const frames = items.map((item) => `id: ${item.sequence}\ndata: ${JSON.stringify(item)}\n\n`).join("");
  return new Response(new ReadableStream({
    start(controller) {
      controller.enqueue(new TextEncoder().encode(frames));
      if (close) controller.close();
    },
  }), { headers: { "Content-Type": "text/event-stream" } });
}

function inspector() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return (runId: string, terminal = false) => (
    <QueryClientProvider client={client}>
      <EventActivity runId={runId} terminal={terminal} />
    </QueryClientProvider>
  );
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

it("starts at the newest tail cursor and does not mistake global sequence jumps for loss", async () => {
  const request = vi.spyOn(globalThis, "fetch")
    .mockResolvedValueOnce(Response.json(page([event(14), event(38)], true)))
    .mockResolvedValueOnce(stream([
      event(38), event(119), event(119),
      event(127, "run.runtime_gap", { missingAfter: "1", availableFrom: 9 }),
      event(133, "run.runtime_gap", { missingAfter: 4, availableFrom: 5 }),
      event(202, "run.started", { missingAfter: 1, availableFrom: 7 }),
    ]));
  render(inspector()("run-1"));
  expect(await screen.findByText(/live · cursor 202/)).toBeInTheDocument();
  const tail = new URL((request.mock.calls[0][0] as Request).url);
  expect(tail.searchParams.get("tail")).toBe("true");
  expect(tail.searchParams.get("limit")).toBe(String(runEventLimit));
  expect(request.mock.calls[1][0]).toContain("/runs/run-1/events/stream?after=38");
  expect(screen.getByText(/Older events are hidden/)).toBeInTheDocument();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  expect(screen.getAllByRole("listitem").map((li) => li.firstChild?.textContent))
    .toEqual(["#14", "#38", "#119", "#127", "#133", "#202"]);
});

it("reports the runtime's own missing range from replay or live events, scoped to the Run", async () => {
  vi.spyOn(api, "events")
    .mockResolvedValueOnce(page([event(41, "run.runtime_gap", { missingAfter: 0, availableFrom: 12 })]))
    .mockResolvedValueOnce(page([]))
    .mockResolvedValueOnce(page([event(3)]));
  const request = vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(
    stream([event(91, "run.runtime_gap", { missingAfter: 17, availableFrom: 23 })]),
  );
  const view = inspector();
  const { rerender } = render(view("run-1", true));
  expect(await screen.findByRole("alert")).toHaveTextContent("missing after 0, available from 12");
  rerender(view("run-2"));
  expect(await screen.findByText(/missing after 17, available from 23/)).toBeInTheDocument();
  rerender(view("run-3", true));
  expect(await screen.findByText("#3")).toBeInTheDocument();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  expect(screen.queryByText("#91")).not.toBeInTheDocument();
  expect(request.mock.calls[0][1]?.signal?.aborted).toBe(true);
});

it("flushes a burst in bounded batches and limits the rendered window", async () => {
  const burst = Array.from({ length: runEventLimit + 5 }, (_, i) => event(i + 2));
  const request = vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(stream(burst));
  const controller = new AbortController();
  const batches: number[] = [];
  const follow = followRunEvents("run-1", 1, controller.signal, (batch) => {
    batches.push(batch.length);
    if (batches.length === 2) controller.abort();
  }, () => {}, false);
  await follow;
  expect(batches).toEqual([runEventLimit, 5]);

  vi.spyOn(api, "events").mockResolvedValue(page([event(1)]));
  request.mockResolvedValueOnce(stream(burst));
  render(inspector()("run-1"));
  expect(await screen.findByText(`#${runEventLimit + 6}`)).toBeInTheDocument();
  const rows = screen.getAllByRole("listitem");
  expect(rows).toHaveLength(runEventLimit);
  expect(rows[0].firstChild).toHaveTextContent("#7");
  expect(screen.queryByText("#1")).not.toBeInTheDocument();
});

it("merges forward pages on EOF and failed connections, then resumes live from the new cursor", async () => {
  vi.useFakeTimers();
  const pages = vi.spyOn(api, "events")
    .mockResolvedValueOnce(page([event(3)]))
    .mockResolvedValueOnce(page([event(5), event(11)], true))
    .mockResolvedValueOnce(page([event(15)]))
    .mockResolvedValueOnce(page([event(21)]));
  const request = vi.spyOn(globalThis, "fetch")
    .mockResolvedValueOnce(stream([event(5)], true))
    .mockResolvedValueOnce(new Response(null, { status: 503 }))
    .mockResolvedValueOnce(stream([event(21), event(25)]));
  render(inspector()("run-1"));
  await act(() => vi.advanceTimersByTimeAsync(100));
  expect(screen.getByRole("status")).toHaveTextContent("reconnecting · cursor 5");
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(screen.getByRole("status")).toHaveTextContent("reconnecting · cursor 15");
  await act(() => vi.advanceTimersByTimeAsync(1_100));
  expect(screen.getByRole("status")).toHaveTextContent("live · cursor 25");
  expect(pages.mock.calls.map(([, after]) => after)).toEqual([0, 5, 11, 15]);
  expect(request.mock.calls.map(([url]) => new URL(String(url)).searchParams.get("after")))
    .toEqual(["3", "15", "21"]);
  expect(screen.getAllByRole("listitem").map((li) => li.firstChild?.textContent))
    .toEqual(["#3", "#5", "#11", "#15", "#21", "#25"]);
});

it("drains all remaining pages on completion, including the unflushed batch, then stops", async () => {
  vi.useFakeTimers();
  const pages = vi.spyOn(api, "events")
    .mockResolvedValueOnce(page([event(7)]))
    .mockResolvedValueOnce(page([event(10)], true))
    .mockResolvedValueOnce(page([event(15, "run.succeeded")]));
  const request = vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(stream([event(10)]));
  const view = inspector();
  const { rerender } = render(view("run-1"));
  await act(() => vi.advanceTimersByTimeAsync(10));
  expect(screen.getByRole("status")).toHaveTextContent("live · cursor 7");
  rerender(view("run-1", true));
  await act(() => vi.advanceTimersByTimeAsync(30_000));
  expect(request.mock.calls[0][1]?.signal?.aborted).toBe(true);
  expect(request).toHaveBeenCalledTimes(1);
  expect(pages.mock.calls.map(([, after]) => after)).toEqual([0, 7, 10]);
  expect(screen.getByRole("status")).toHaveTextContent("closed · cursor 15");
  expect(screen.getAllByRole("listitem")).toHaveLength(3);
});

it("returns from a Run inspector to its Capsule workspace", async () => {
  vi.spyOn(api, "run").mockResolvedValue({
    id: "run-1",
    capsuleId: "capsule-1",
    harness: "opencode",
    state: "Failed",
    exitStatus: -1,
    failure: "run timed out",
    createdAt: "2026-08-23T00:00:00Z",
    startedAt: "2026-08-23T00:00:01Z",
    finishedAt: "2026-08-23T02:00:01Z",
    updatedAt: "2026-08-23T02:00:01Z",
    resourceVersion: 5,
  });
  vi.spyOn(api, "capabilities").mockResolvedValue({
    providerVersion: "docker/v1", isolation: "container" as const,
    attach: true,
    run: true,
    structured: false,
    git: false,
    pause: false,
    snapshot: false,
    clone: false,
    preview: false,
    browse: false,
    delivery: false,
    resourceMetrics: false,
  });
  const pages = vi.spyOn(api, "events").mockResolvedValue(page([event(42)], true));
  const request = vi.spyOn(globalThis, "fetch");
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/ui/runs/run-1"]}>
        <Routes>
          <Route path="/ui/runs/:runId" element={<RunDetail />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );

  expect(
    await screen.findByRole("link", { name: "Back to workspace" }),
  ).toHaveAttribute("href", "/ui/capsules/capsule-1");
  expect(await screen.findByText(/closed · cursor 42/)).toBeInTheDocument();
  expect(pages).toHaveBeenCalledTimes(1);
  expect(request).not.toHaveBeenCalled();
});
