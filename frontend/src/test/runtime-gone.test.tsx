import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { Capsule } from "../api/generated/types.gen";
import { RuntimeGoneNotice } from "../components/RuntimeGoneNotice";
import { canRetryStartup, isRuntimeGoneFailure } from "../components/startup";
import { describeCapsule, formatExpiry } from "../shell/capsuleActivity";

const expiredCapsule: Capsule = {
  id: "cap-expired",
  projectId: "proj-1",
  timelineId: "tl-1",
  name: "Sleeping Capsule",
  state: "Failed",
  desiredState: "Ready",
  restoreComplete: true,
  failureCode: "runtime_gone",
  failure: "Capsule runtime expired after 24 idle hours; workspace was removed.",
  createdAt: "2026-12-06T11:20:20Z",
  updatedAt: "2026-12-07T11:20:20Z",
  resourceVersion: 5,
};

afterEach(() => {
  vi.restoreAllMocks();
});

describe("runtime gone recovery and expiry display", () => {
  it("classifies runtime_gone failures without conflating them with startup retry", () => {
    // Only the stored code counts: matching text without it is an ordinary failure.
    expect(isRuntimeGoneFailure({ ...expiredCapsule, failureCode: undefined })).toBe(false);
    expect(isRuntimeGoneFailure({ ...expiredCapsule, state: "Ready" })).toBe(false);
    expect(isRuntimeGoneFailure(expiredCapsule)).toBe(true);
    expect(canRetryStartup(expiredCapsule)).toBe(false);
    expect(describeCapsule(expiredCapsule)).toMatchObject({
      group: "attention",
      label: "Runtime gone",
      detail: expiredCapsule.failure,
    });
  });

  it("renders the clear expiry message and triggers one-click Start fresh", async () => {
    const lifecycle = vi.spyOn(api, "lifecycle").mockResolvedValue({
      ...expiredCapsule,
      state: "Creating",
      failure: undefined,
      failureCode: undefined,
      resourceVersion: 6,
    });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <RuntimeGoneNotice capsule={expiredCapsule} />
      </QueryClientProvider>,
    );

    expect(screen.getByRole("heading", { name: "Runtime gone" })).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Capsule runtime expired after 24 idle hours; workspace was removed.",
    );
    expect(screen.getByText(/previous workspace/i)).toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Start fresh" }));
    expect(lifecycle).toHaveBeenCalledWith("retry", "cap-expired", 5);
  });

  it("formats remaining idle lifetime and highlights near-expiry and expired states", () => {
    const now = Date.parse("2026-12-07T10:00:00Z");
    expect(formatExpiry("2026-12-08T10:00:00Z", now)).toMatchObject({
      label: "Expires in 1d",
      tone: "normal",
    });
    expect(formatExpiry("2026-12-07T16:00:00Z", now)).toMatchObject({
      label: "Expires in 6h",
      tone: "normal",
    });
    expect(formatExpiry("2026-12-07T11:30:00Z", now)).toMatchObject({
      label: "Expires in 1h 30m",
      tone: "warning",
    });
    expect(formatExpiry("2026-12-07T10:20:00Z", now)).toMatchObject({
      label: "Expires in 20m",
      tone: "warning",
    });
    expect(formatExpiry("2026-12-07T09:59:00Z", now)).toMatchObject({
      label: "Expired",
      tone: "expired",
    });
    expect(formatExpiry(undefined, now)).toBeUndefined();
  });
});
