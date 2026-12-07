import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router-dom";

import { api } from "../api/client";
import type { Capsule, RemoteCiSummary } from "../api/generated/types.gen";
import { CapsuleChecks } from "../components/CapsuleChecks";

const capsule = (remoteCI: RemoteCiSummary): Capsule => ({
  id: "cap-1",
  projectId: "project-1",
  timelineId: "timeline-1",
  name: "notes",
  state: "Ready",
  desiredState: "Ready",
  restoreComplete: true,
  createdAt: "2026-11-16T00:00:00Z",
  updatedAt: "2026-11-16T00:00:00Z",
  resourceVersion: 1,
  checks: {
    configured: true,
    autoRework: true,
    phase: "passed",
    attempt: 1,
    maxAttempts: 3,
    remoteCI,
  },
});

function show(remoteCI: RemoteCiSummary) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <CapsuleChecks capsule={capsule(remoteCI)} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("remote CI on the Capsule", () => {
  it("renders as a compact pill and reveals waiting, failure, pass, and connect details in its popover", async () => {
    const user = userEvent.setup();
    vi.spyOn(api, "checkRuns").mockResolvedValue({ items: [] });
    vi.spyOn(api, "remoteCI").mockResolvedValue({
      state: "waiting",
      label: "Waiting on CI",
      checks: [{ name: "build", source: "check_run", conclusion: "pending" }],
    });
    show({ state: "waiting", label: "Waiting on CI", passed: 1, pending: 1 });
    const waitingTrigger = screen.getByRole("button", { name: /Waiting on CI/ });
    expect(waitingTrigger).toHaveTextContent("1/2");
    expect(screen.queryByRole("dialog", { name: "Checks" })).not.toBeInTheDocument();
    await user.click(waitingTrigger);
    const waitingDialog = await screen.findByRole("dialog", { name: "Checks" });
    expect(await within(waitingDialog).findByText("build")).toBeTruthy();
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("dialog", { name: "Checks" })).not.toBeInTheDocument();
    cleanup();

    vi.spyOn(api, "remoteCI").mockResolvedValue({
      state: "failing",
      label: "CI failing (2/3). Review the fix before it can be pushed.",
      checks: [
        { name: "lint", source: "check_run", conclusion: "success" },
        { name: "build", source: "check_run", conclusion: "failure", output: "FAIL: expected greeting" },
      ],
    });
    show({
      state: "failing",
      label: "CI failing (2/3). Review the fix before it can be pushed.",
      attempt: 2,
      maxAttempts: 3,
      failed: 1,
      passed: 1,
      pushReview: true,
    });
    await user.click(screen.getByRole("button", { name: /CI failing/ }));
    const failingDialog = await screen.findByRole("dialog", { name: "Checks" });
    expect(within(failingDialog).getByText(/Review the fix before it can be pushed/)).toBeTruthy();
    const rows = await within(failingDialog).findAllByRole("listitem");
    expect(rows[0]).toHaveTextContent("build");
    expect(rows[1]).toHaveTextContent("lint");
    expect(within(failingDialog).getByText("FAIL: expected greeting")).toBeTruthy();
    cleanup();

    vi.spyOn(api, "remoteCI").mockResolvedValue({
      state: "passed",
      label: "CI passed",
      checks: [{ name: "build", source: "check_run", conclusion: "success", url: "https://github.com/OrlojHQ/meridian/runs/1" }],
    });
    show({ state: "passed", label: "CI passed", passed: 10 });
    const passedTrigger = screen.getByRole("button", { name: /CI passed/ });
    expect(passedTrigger).toHaveTextContent("10/10");
    await user.click(passedTrigger);
    const passedDialog = await screen.findByRole("dialog", { name: "Checks" });
    expect(await within(passedDialog).findByRole("link", { name: "Open build" })).toHaveAttribute(
      "href",
      "https://github.com/OrlojHQ/meridian/runs/1",
    );
    cleanup();

    vi.spyOn(api, "remoteCI").mockResolvedValue({ state: "connect", label: "Connect GitHub to read CI", checks: [] });
    show({ state: "connect", label: "Connect GitHub to read CI" });
    await user.click(screen.getByRole("button", { name: /Connect GitHub/ }));
    const connectDialog = await screen.findByRole("dialog", { name: "Checks" });
    expect(await within(connectDialog).findByRole("link", { name: "Connect GitHub" })).toHaveAttribute(
      "href",
      "/ui/settings/account#github",
    );
    expect(within(connectDialog).getByText(/Local checks still run/)).toBeTruthy();
  });
});
