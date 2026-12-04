import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";

import { App } from "../App";
import { api, MeridianAPIError } from "../api/client";
import { ErrorBoundary } from "../components/ui/ErrorBoundary";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

function Bomb({ boom }: { boom: boolean }) {
  if (boom) throw new Error("boom in render");
  return <p>Recovered view</p>;
}

describe("ErrorBoundary", () => {
  it("catches render errors, shows details, and recovers via Try again", async () => {
    const consoleError = vi.spyOn(console, "error").mockImplementation(() => undefined);
    let shouldThrow = true;
    function Flaky() {
      if (shouldThrow) throw new Error("unexpected null");
      return <p>Healthy again</p>;
    }
    render(
      <ErrorBoundary>
        <Flaky />
      </ErrorBoundary>,
    );
    expect(screen.getByRole("alert")).toHaveTextContent("Something went wrong");
    expect(screen.getByText(/Error: unexpected null/)).toBeInTheDocument();

    shouldThrow = false;
    await userEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(screen.getByText("Healthy again")).toBeInTheDocument();
    expect(consoleError).toHaveBeenCalled();
  });

  it("resets automatically when resetKey changes", () => {
    vi.spyOn(console, "error").mockImplementation(() => undefined);
    const { rerender } = render(
      <ErrorBoundary resetKey="/ui/capsules/a">
        <Bomb boom={true} />
      </ErrorBoundary>,
    );
    expect(screen.getByRole("alert")).toHaveTextContent("boom in render");

    rerender(
      <ErrorBoundary resetKey="/ui/capsules/b">
        <Bomb boom={false} />
      </ErrorBoundary>,
    );
    expect(screen.getByText("Recovered view")).toBeInTheDocument();
  });

  it("supports custom fallback for lazy markdown degradation", () => {
    vi.spyOn(console, "error").mockImplementation(() => undefined);
    render(
      <ErrorBoundary fallback={<div className="markdown plain">Plain fallback text</div>}>
        <Bomb boom={true} />
      </ErrorBoundary>,
    );
    expect(screen.getByText("Plain fallback text")).toBeInTheDocument();
  });

  it("renders a compact inline recovery panel when compact is set", () => {
    vi.spyOn(console, "error").mockImplementation(() => undefined);
    render(
      <ErrorBoundary compact>
        <Bomb boom={true} />
      </ErrorBoundary>,
    );
    expect(screen.getByRole("alert")).toHaveTextContent("This panel could not be displayed.");
  });
});

describe("App route fallback", () => {
  it("redirects paths outside /ui instead of rendering a blank screen", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    vi.spyOn(api, "capabilities").mockResolvedValue({
      build: { version: "0.25.0", commit: "abc", date: "2026-12-04" },
      providerVersion: "test",
      attach: true,
      run: true,
      structured: true,
      ptyFallback: true,
      git: true,
      pause: true,
      snapshot: true,
      clone: true,
      preview: false,
      browse: true,
      delivery: false,
      upgradeImage: false,
      resourceMetrics: false,
      isolation: "container",
      harnessImages: [],
    });
    vi.spyOn(api, "projects").mockResolvedValue({ items: [] });
    vi.spyOn(api, "board").mockResolvedValue({ items: [], truncated: false });
    vi.spyOn(api, "authenticationMode").mockResolvedValue({
      mode: "single_user",
      signIn: false,
      claimable: false,
    });
    vi.spyOn(api, "githubConnection").mockResolvedValue({ connected: false, deviceFlow: false });
    vi.spyOn(api, "pendingNoteProposals").mockResolvedValue({ items: [] });

    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={["/unexpected-path"]}>
          <App />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    expect(await screen.findByRole("navigation", { name: "Capsule activity" })).toBeInTheDocument();
  });
});

describe("API client response hardening", () => {
  it("rejects non-JSON 200 HTML responses instead of passing strings to render", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response("<!doctype html><html><body>Proxy sign-in</body></html>", {
        status: 200,
        headers: { "Content-Type": "text/html; charset=utf-8" },
      }),
    );
    await expect(api.capabilities()).rejects.toMatchObject({
      name: "MeridianAPIError",
      code: "invalid_response",
      status: 200,
    } satisfies Partial<MeridianAPIError>);
  });

  it("handles a null items array from threadBlocks without throwing", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(JSON.stringify({ items: null, nextCursor: 0, more: false }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
    await expect(api.threadBlocks("thread-empty")).resolves.toEqual({
      items: [],
      nextCursor: 0,
      more: false,
      gap: undefined,
    });
  });
});
