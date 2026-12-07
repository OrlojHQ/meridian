import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { Capsule, ThreadLink } from "../api/generated/types.gen";
import { PullRequestsPane, PullRequestsRailButton } from "../components/PullRequestsPane";

const leadCapsule: Capsule = {
  id: "cap-lead",
  projectId: "proj-1",
  timelineId: "tl-lead",
  name: "lead",
  state: "Ready",
  desiredState: "Ready",
  restoreComplete: true,
  createdAt: "2026-12-06T00:00:00Z",
  updatedAt: "2026-12-06T00:00:00Z",
  resourceVersion: 1,
};

function makeLink(id: string, name: string, pullRequest: ThreadLink["pullRequest"]): ThreadLink {
  return {
    id,
    grantId: "grant-1",
    parentThreadId: "thread-lead",
    parentCapsuleId: "cap-lead",
    childThreadId: `thread-${id}`,
    childCapsuleId: `cap-${id}`,
    childIntentId: `intent-${id}`,
    depth: 1,
    name,
    harness: "claude",
    state: "active",
    phase: "idle",
    reportSeq: 1,
    reportDeliveredSeq: 1,
    messagesForwarded: 1,
    operatorMessages: 0,
    filesChanged: 2,
    insertions: 20,
    deletions: 4,
    createdAt: "2026-12-06T00:00:00Z",
    updatedAt: "2026-12-06T01:00:00Z",
    resourceVersion: 1,
    pullRequest,
  };
}

function renderWithQuery(ui: React.ReactElement) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/ui/capsules/cap-lead?session=thread-lead"]}>
        {ui}
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("PullRequestsPane", () => {
  it("groups open and merged PRs, sorts failing CI first, and expands check details on demand", async () => {
    const user = userEvent.setup();
    vi.spyOn(api, "deliveries").mockResolvedValue({ items: [] });
    vi.spyOn(api, "threadLinks").mockResolvedValue({
      items: [
        makeLink("pass", "sandbox-idle-ttl", {
          number: 358,
          url: "https://github.com/OrlojHQ/meridian/pull/358",
          state: "open",
          ciState: "passed",
          ciLabel: "CI passed",
        }),
        makeLink("fail", "api-reference", {
          number: 357,
          url: "https://github.com/OrlojHQ/meridian/pull/357",
          state: "open",
          ciState: "failing",
          ciLabel: "CI failing (2/3)",
        }),
        makeLink("merged", "old-cleanup", {
          number: 350,
          url: "https://github.com/OrlojHQ/meridian/pull/350",
          state: "merged",
          ciState: "passed",
          ciLabel: "CI passed",
        }),
      ],
    });
    const remoteSpy = vi.spyOn(api, "remoteCI").mockResolvedValue({
      state: "failing",
      label: "CI failing (2/3)",
      checks: [
        { name: "lint", source: "check_run", conclusion: "success" },
        {
          name: "docs-check",
          source: "check_run",
          conclusion: "failure",
          url: "https://github.com/OrlojHQ/meridian/runs/9",
          output: "ERROR broken link",
        },
      ],
    });

    renderWithQuery(<PullRequestsPane leadThreadId="thread-lead" leadCapsule={leadCapsule} />);

    const openRegion = await screen.findByRole("region", { name: "Open pull requests" });
    const cards = within(openRegion).getAllByRole("listitem");
    expect(cards).toHaveLength(2);
    // Failing PR sorts above passing PR.
    expect(cards[0]).toHaveTextContent("#357");
    expect(cards[0]).toHaveTextContent("api-reference");
    expect(cards[1]).toHaveTextContent("#358");
    expect(cards[1]).toHaveTextContent("sandbox-idle-ttl");

    // Subagent link opens as a tab on the lead Capsule page.
    expect(within(cards[1]).getByRole("link", { name: "sandbox-idle-ttl" })).toHaveAttribute(
      "href",
      "/ui/capsules/cap-lead?session=thread-pass&open=thread-pass",
    );

    // Checks aren't fetched until expanded.
    expect(remoteSpy).not.toHaveBeenCalled();
    await user.click(within(cards[0]).getByRole("button", { name: /CI failing/ }));
    expect(remoteSpy).toHaveBeenCalledWith("cap-fail", expect.anything());
    expect(await within(cards[0]).findByText("docs-check")).toBeInTheDocument();
    expect(within(cards[0]).getByText("ERROR broken link")).toBeInTheDocument();

    // Merged section is collapsed when open PRs exist and expands on click.
    const mergedRegion = screen.getByRole("region", { name: "Merged and closed pull requests" });
    expect(within(mergedRegion).queryByText("#350")).not.toBeInTheDocument();
    await user.click(within(mergedRegion).getByRole("button", { name: /Merged & closed/ }));
    expect(within(mergedRegion).getByText("#350")).toBeInTheDocument();
  });

  it("shows empty state when no pull requests exist", async () => {
    vi.spyOn(api, "deliveries").mockResolvedValue({ items: [] });
    vi.spyOn(api, "threadLinks").mockResolvedValue({ items: [] });
    renderWithQuery(<PullRequestsPane leadThreadId="thread-lead" leadCapsule={leadCapsule} />);
    expect(await screen.findByText("No pull requests yet")).toBeInTheDocument();
  });

  it("shows open PR count badge and alert style on the rail button", async () => {
    const onOpen = vi.fn();
    vi.spyOn(api, "threadLinks").mockResolvedValue({
      items: [
        makeLink("fail", "api-reference", {
          number: 357,
          url: "https://github.com/OrlojHQ/meridian/pull/357",
          state: "open",
          ciState: "failing",
        }),
        makeLink("pass", "sandbox-idle-ttl", {
          number: 358,
          url: "https://github.com/OrlojHQ/meridian/pull/358",
          state: "open",
          ciState: "passed",
        }),
      ],
    });
    renderWithQuery(
      <PullRequestsRailButton leadThreadId="thread-lead" leadCapsule={leadCapsule} onOpen={onOpen} />,
    );
    const button = await screen.findByRole("button", {
      name: "Pull requests (2 open, 1 failing)",
    });
    expect(button).toHaveTextContent("2");
    await userEvent.click(button);
    expect(onOpen).toHaveBeenCalledOnce();
  });
});
