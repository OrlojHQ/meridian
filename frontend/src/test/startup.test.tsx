import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, useNavigate } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { Capsule, CapsuleStartup } from "../api/generated/types.gen";
import { CapsuleStartup as StartupTracker, useCapsuleLaunch } from "../components/CapsuleStartup";
import { formatBytes, pullSummary } from "../components/startup";
import { ActivityDot, ProgressBar, Skeleton } from "../components/ui/loading";

const timestamp = "2026-11-10T12:00:00Z";

const capsule = (startup: CapsuleStartup | undefined, overrides: Partial<Capsule> = {}): Capsule => ({
  id: "capsule-1",
  projectId: "project-1",
  timelineId: "timeline-1",
  name: "codex",
  harness: "codex",
  state: "Creating",
  desiredState: "Ready",
  restoreComplete: false,
  createdAt: timestamp,
  updatedAt: timestamp,
  resourceVersion: 3,
  startup,
  ...overrides,
});

const phases: CapsuleStartup["phases"] = [
  "pulling_image",
  "creating_capsule",
  "starting_harness",
  "connecting",
];

function show(node: React.ReactNode) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return render(<QueryClientProvider client={client}>{node}</QueryClientProvider>);
}

function mockMotion(matches: boolean) {
  Object.defineProperty(window, "matchMedia", {
    writable: true,
    value: (query: string) => ({
      matches: query.includes("reduce") ? matches : false,
      media: query,
      addEventListener: () => undefined,
      removeEventListener: () => undefined,
      dispatchEvent: () => false,
      onchange: null,
      addListener: () => undefined,
      removeListener: () => undefined,
    }),
  });
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("startup progress", () => {
  it("draws only for a new launch, preserves the provider plan, and discards it on retry or navigation", async () => {
    const launch = { id: "capsule-1", harness: "codex" };
    function View({ value }: { value: Capsule }) {
      const presentation = useCapsuleLaunch(value);
      const navigate = useNavigate();
      return <>
        <button onClick={() => navigate("/new", { state: { launch } })}>Start</button>
        {value.state !== "Ready" || presentation.ready
          ? <StartupTracker capsule={value} presentation={presentation} />
          : null}
      </>;
    }
    const client = new QueryClient();
    const renderView = (value: Capsule) => (
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={[{ pathname: "/", state: { launch } }]}>
          <View value={value} />
        </MemoryRouter>
      </QueryClientProvider>
    );
    const creating = capsule({
      phase: "creating_capsule", phases: ["creating_capsule", "connecting"], updatedAt: timestamp,
    });
    const ready = capsule(undefined, { state: "Ready" });
    const { rerender } = render(renderView(ready));
    expect(screen.queryByRole("heading")).toBeNull();
    rerender(renderView({ ...creating, id: "another" }));
    expect(document.querySelector('[data-draw="true"]')).toBeNull();
    await userEvent.click(screen.getByText("Start"));
    rerender(renderView(creating));
    const emblem = document.querySelector('[data-draw="true"]');
    expect(emblem?.querySelectorAll("path[pathLength]")).toHaveLength(2);
    rerender(renderView({ ...creating, resourceVersion: 4 }));
    expect(document.querySelector('[data-draw="true"]')).toBe(emblem);
    rerender(renderView(ready));
    expect(screen.getByRole("heading")).toHaveTextContent("Capsule ready");
    expect(screen.getAllByRole("listitem").map((item) => item.textContent)).toEqual(["✓Creating Capsule", "✓Connecting"]);
    rerender(renderView(capsule(undefined, { state: "Failed", failureCode: "registry_unreachable" })));
    expect(screen.queryByRole("list")).toBeNull();
    rerender(renderView(capsule(undefined)));
    expect(document.querySelector('[data-draw="true"]')).not.toBeNull();
    expect(screen.queryByRole("list")).toBeNull();
    rerender(renderView({ ...ready, id: "another" }));
    expect(screen.queryByRole("heading")).toBeNull();
  });

  it.each([false, true])("dismisses Ready once across refetch, late Thread and retry (reduced motion: %s)", (reduce) => {
    mockMotion(reduce);
    vi.useFakeTimers();
    function View({ value, mount }: { value: Capsule; mount: string }) {
      const launch = useCapsuleLaunch(value);
      return value.state !== "Ready" || launch.ready
        ? <StartupTracker key={mount} capsule={value} presentation={launch} />
        : null;
    }
    const client = new QueryClient();
    const view = (value: Capsule, mount = "workspace") => (
      <QueryClientProvider client={client}>
        <MemoryRouter><View value={value} mount={mount} /></MemoryRouter>
      </QueryClientProvider>
    );
    const failed = capsule(undefined, { state: "Failed", failureCode: "registry_unreachable" });
    const connecting = capsule({ phase: "connecting", phases, updatedAt: timestamp });
    const ready = capsule(undefined, { state: "Ready" });
    const { rerender } = render(view(failed));
    act(() => vi.advanceTimersByTime(5_000));
    expect(screen.getByRole("button", { name: "Retry" })).toBeEnabled();
    rerender(view(connecting));
    act(() => vi.advanceTimersByTime(5_000));
    expect(screen.getByRole("progressbar")).toBeInTheDocument();
    rerender(view(ready));
    expect(screen.queryByRole("progressbar")).toBeNull();
    expect(document.querySelector('[data-draw="true"], .load-dot')).toBeNull();
    act(() => vi.advanceTimersByTime(1_450));
    rerender(view({ ...ready, resourceVersion: 9 }, "thread"));
    const hero = screen.getByRole("region", { name: "Capsule startup" });
    expect(hero).toHaveTextContent("Capsule ready");
    expect(parseFloat(hero.style.getPropertyValue("--ready-delay"))).toBeLessThan(0);
    act(() => vi.advanceTimersByTime(400));
    expect(screen.queryByRole("heading")).toBeNull();
    rerender(view({ ...ready, resourceVersion: 10 }, "reopened"));
    expect(screen.queryByRole("heading")).toBeNull();
    rerender(view(failed));
    rerender(view(connecting));
    rerender(view(ready));
    expect(screen.getByRole("heading")).toHaveTextContent("Capsule ready");
    act(() => vi.advanceTimersByTime(500));
    rerender(view(failed));
    act(() => vi.advanceTimersByTime(2_000));
    expect(screen.getByRole("button", { name: "Retry" })).toBeEnabled();
  });

  it("formats pull totals without inventing precision", () => {
    expect(formatBytes(312_000_000)).toBe("312 MB");
    expect(formatBytes(540_000_000)).toBe("540 MB");
    expect(pullSummary(312_000_000, 540_000_000)).toBe("312 MB / 540 MB · 57%");
    expect(pullSummary(12)).toBe("12 B");
  });

  it("tracks reported phases and a determinate pull", () => {
    show(
      <StartupTracker
        capsule={capsule({
          phase: "pulling_image",
          phases,
          pull: { currentBytes: 312_000_000, totalBytes: 540_000_000 },
          updatedAt: timestamp,
        })}
      />,
    );
    const items = screen.getAllByRole("listitem");
    expect(items.map((item) => item.textContent)).toEqual([
      "Pulling image",
      "Creating Capsule",
      "Starting harness",
      "Connecting",
    ]);
    expect(items[0]).toHaveClass("is-active");
    expect(items[1]).toHaveClass("is-upcoming");
    expect(items[0].querySelector(".load-dot")).toBeTruthy();
    expect(items[1].querySelector(".load-dot-upcoming")).toBeTruthy();
    const bar = screen.getByRole("progressbar", { name: "312 MB / 540 MB · 57%" });
    expect(bar).toHaveAttribute("aria-valuenow", "57");
    expect(bar).toHaveAttribute("aria-valuemax", "100");
    expect(bar).not.toHaveClass("is-indeterminate");
    expect(document.querySelector(".startup-bytes")).toHaveTextContent("312 MB / 540 MB · 57%");
  });

  it("marks startup phases done once preparation is the reported stage", () => {
    show(
      <StartupTracker
        capsule={capsule(
          {
            phase: "connecting",
            phases,
            updatedAt: timestamp,
          },
          {
            state: "Preparing",
            preparation: { stage: "checkout", reused: false, updatedAt: timestamp },
          },
        )}
      />,
    );
    const items = screen.getAllByRole("listitem");
    expect(items[0]).toHaveClass("is-done");
    expect(items[3]).toHaveClass("is-done");
    expect(items[4]).toHaveClass("is-active");
    expect(items[4]).toHaveTextContent("Checking out");
    expect(screen.getByRole("progressbar", { name: "Checking out" })).toHaveClass("is-indeterminate");
  });

  it("uses an indeterminate bar when the registry omits a total", () => {
    show(
      <StartupTracker
        capsule={capsule({
          phase: "pulling_image",
          phases: ["pulling_image"],
          pull: { currentBytes: 20_000_000 },
          updatedAt: timestamp,
        })}
      />,
    );
    const bar = screen.getByRole("progressbar", { name: "20 MB" });
    expect(bar).toHaveClass("is-indeterminate");
    expect(bar).not.toHaveAttribute("aria-valuenow");
    expect(bar.querySelector(".progress-fill")).not.toHaveAttribute("style");
  });

  it("respects reduced motion on the bar, dot, and skeleton", () => {
    mockMotion(true);
    show(
      <>
        <ProgressBar label="Downloading" />
        <ActivityDot />
        <Skeleton />
      </>,
    );
    expect(screen.getByRole("progressbar")).toHaveAttribute("data-reduced-motion", "true");
    expect(screen.getByRole("progressbar")).toHaveClass("is-static");
    expect(screen.getByRole("progressbar")).not.toHaveClass("is-pulsing");
    expect(document.querySelector(".load-dot")).toHaveAttribute("data-reduced-motion", "true");
    expect(document.querySelector(".load-dot")).not.toHaveClass("is-pulsing");
    expect(document.querySelector(".skeleton")).toHaveClass("is-static");
  });

  it("animates when motion is allowed", () => {
    mockMotion(false);
    show(
      <>
        <ProgressBar label="Downloading" />
        <ActivityDot />
      </>,
    );
    expect(screen.getByRole("progressbar")).toHaveAttribute("data-reduced-motion", "false");
    expect(screen.getByRole("progressbar")).toHaveClass("is-indeterminate");
    expect(screen.getByRole("progressbar")).not.toHaveClass("is-static");
    expect(document.querySelector(".load-dot")).toHaveClass("is-pulsing");
  });

  it("shows the failed pull step, the specific reason, and retry", async () => {
    const retry = vi.spyOn(api, "lifecycle").mockResolvedValue(
      capsule(
        {
          phase: "pulling_image",
          phases,
          updatedAt: timestamp,
        },
        { state: "Creating", failure: undefined, failureCode: undefined },
      ),
    );
    show(
      <StartupTracker
        capsule={capsule(
          { phase: "pulling_image", phases, updatedAt: timestamp },
          {
            state: "Failed",
            failureCode: "image_not_found",
            failure: "The Capsule image was not found.",
          },
        )}
      />,
    );
    expect(screen.getAllByRole("listitem")[0]).toHaveClass("is-failed");
    expect(screen.getAllByRole("listitem")[0]).toHaveTextContent("Pulling image");
    expect(screen.getByRole("alert")).toHaveTextContent("The Capsule image was not found.");
    expect(screen.getByRole("alert")).toHaveTextContent("Check the registry and tag");
    expect(screen.getByText(/The Capsule image was not found/)).toBe(screen.getByRole("alert"));
    expect(screen.getByRole("heading", { name: "Image not found" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(retry).toHaveBeenCalledWith("retry", "capsule-1", 3);
  });

  it("explains a missing local image and retries even before the first startup phase", async () => {
    const retry = vi.spyOn(api, "lifecycle").mockResolvedValue(capsule(undefined));
    show(<StartupTracker capsule={capsule(undefined, {
      state: "Failed",
      failureCode: "image_not_found",
      imageReference: "my-codex:dev",
      failure: "The Capsule image was not found.",
    })} />);
    expect(screen.getByRole("alert")).toHaveTextContent("Build or load my-codex:dev on the Station, then retry.");
    expect(screen.getByText(/The Capsule image was not found/)).toBe(screen.getByRole("alert"));
    expect(document.querySelector('[aria-live="polite"]')).toBeNull();
    expect(screen.queryByRole("progressbar")).toBeNull();
    expect(screen.queryByRole("list")).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(retry).toHaveBeenCalledWith("retry", "capsule-1", 3);
  });

  it("shows a private-repository failure without retry or a server error", async () => {
    const user = userEvent.setup();
    vi.spyOn(api, "githubConnection").mockResolvedValue({ connected: false, deviceFlow: true });
    vi.spyOn(api, "hostGitHubLogin").mockResolvedValue({
      available: true,
      state: "signed_in",
      login: "octocat",
      path: "/usr/bin/gh",
      detail: "The GitHub CLI at /usr/bin/gh is signed in as @octocat.",
    });
    show(
      <StartupTracker
        capsule={capsule(
          { phase: "connecting", phases, updatedAt: timestamp },
          {
            state: "Failed",
            failureCode: "repository_access",
            failure: "Meridian couldn't access octocat/hidden. It may be private.",
          },
        )}
      />,
    );
    expect(screen.getByRole("heading", { name: "Couldn't access repository" })).toBeInTheDocument();
    expect(screen.getByText(/Meridian couldn't access octocat\/hidden\. It may be private\./))
      .toBe(screen.getByRole("alert"));
    const connect = await screen.findByRole("button", { name: "Connect GitHub" });
    expect(screen.queryByRole("link", { name: "Connect GitHub" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Retry" })).not.toBeInTheDocument();
    expect(screen.queryByText(/internal server error/i)).not.toBeInTheDocument();
    expect(screen.queryByText(/https?:\/\//)).not.toBeInTheDocument();
    await user.click(connect);
    expect(await screen.findByRole("button", { name: "Use your GitHub CLI login (@octocat)" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Add a token" }));
    expect(screen.getByLabelText("GitHub token")).toBeInTheDocument();
  });

  it("offers retry once GitHub is connected", async () => {
    vi.spyOn(api, "githubConnection").mockResolvedValue({
      connected: true,
      deviceFlow: false,
      login: "octocat",
      status: "active",
      resourceVersion: 2,
    });
    const retry = vi.spyOn(api, "lifecycle").mockResolvedValue(
      capsule(
        { phase: "connecting", phases, updatedAt: timestamp },
        { state: "Creating", failure: undefined, failureCode: undefined },
      ),
    );
    show(
      <StartupTracker
        capsule={capsule(
          { phase: "connecting", phases, updatedAt: timestamp },
          {
            state: "Failed",
            failureCode: "repository_access",
            failure: "Meridian couldn't access octocat/hidden. It may be private.",
          },
        )}
      />,
    );
    expect(await screen.findByText("GitHub is connected. Retry to clone again.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Connect GitHub" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(retry).toHaveBeenCalledWith("retry", "capsule-1", 3);
  });
});
