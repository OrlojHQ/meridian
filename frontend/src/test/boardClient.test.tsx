import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { api } from "../api/client";
import { nestSubagents, useWorkingSet } from "../shell/useWorkingSet";

const { getBoard } = vi.hoisted(() => ({ getBoard: vi.fn() }));
vi.mock("../api/generated/client.gen", () => ({ client: { setConfig: vi.fn() } }));
vi.mock("../api/generated/sdk.gen", () => ({ getBoard }));

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  getBoard.mockReset();
});

it("assembles the working set across folded pages without per-Capsule polls", async () => {
  vi.spyOn(api, "projects").mockResolvedValue({ items: [] });
  const capsules = vi.spyOn(api, "capsules");
  const runs = vi.spyOn(api, "runs");
  const threads = vi.spyOn(api, "threads");
  const lead = {
    capsule: { id: "lead", state: "Ready", role: "main" },
    status: "working",
    thread: { id: "parent", state: "active" },
    childRollup: { total: 2, needsYou: 1 },
  };
  const child = {
    capsule: { id: "child", state: "Ready", role: "sub", leadThreadId: "parent" },
    status: "needs_you",
    surfaced: true,
  };
  getBoard
    .mockResolvedValueOnce({ data: { items: [lead], truncated: true, nextCursor: "two" } })
    .mockResolvedValueOnce({ data: { items: [], truncated: true, nextCursor: "three" } })
    .mockResolvedValueOnce({ data: { items: [child], truncated: false } });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const { result } = renderHook(useWorkingSet, {
    wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
  });
  await waitFor(() => expect(result.current.ready).toBe(true));
  const items = result.current.items;
  expect(items.map((item) => item.capsule.id)).toEqual(["child", "lead"]);
  expect(nestSubagents(items)).toEqual([{ item: items[1], subagents: [items[0]] }]);
  expect(items[1]?.rollup).toEqual(lead.childRollup);
  expect(getBoard.mock.calls.map(([args]) => args.query)).toEqual([
    { expand: "attention", cursor: undefined },
    { expand: "attention", cursor: "two" },
    { expand: "attention", cursor: "three" },
  ]);
  expect(getBoard.mock.calls[2]?.[0].signal).toBe(getBoard.mock.calls[0]?.[0].signal);
  expect(capsules).not.toHaveBeenCalled();
  expect(runs).not.toHaveBeenCalled();
  expect(threads).not.toHaveBeenCalled();
});

it("rejects a repeated board cursor", async () => {
  getBoard.mockResolvedValue({ data: { items: [], truncated: true, nextCursor: "again" } });
  await expect(api.board("all")).rejects.toMatchObject({ code: "invalid_cursor" });
  expect(getBoard).toHaveBeenCalledTimes(2);
});
