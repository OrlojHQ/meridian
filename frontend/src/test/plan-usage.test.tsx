import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { ProviderConnection } from "../api/generated/types.gen";
import { ThreadPlanUsageWarning } from "../components/PlanUsageMeters";
import { formatObserved, formatReset, planWindows, usageByConnection } from "../components/planUsage";
import { UsageIndicator } from "../shell/UsageIndicator";

// Components read the real clock, so fixtures are relative to it.
const now = new Date();
const minutes = (n: number) => new Date(now.getTime() + n * 60_000).toISOString();

function claude(fiveHour: number, overrides: Partial<ProviderConnection> = {}): ProviderConnection {
  return {
    id: "claude",
    provider: "anthropic",
    name: "Claude",
    createdAt: "2026-11-20T00:00:00Z",
    resourceVersion: 1,
    revoked: false,
    credentialKind: "oauth",
    planUsage: {
      observedAt: minutes(-2),
      status: "allowed",
      windows: [
        { kind: "five_hour", utilization: fiveHour, resetsAt: minutes(108) },
        { kind: "seven_day", utilization: 0.31, resetsAt: minutes(3 * 24 * 60) },
      ],
    },
    ...overrides,
  };
}

function wrap(children: ReactNode) {
  return render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      {children}
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe("plan usage helpers", () => {
  it("rounds windows, grades them, and drops a window that already reset", () => {
    const usage = claude(0.86).planUsage!;
    usage.windows.push({ kind: "five_hour", utilization: 0.99, resetsAt: minutes(-1) });
    expect(planWindows(usage, now)).toEqual([
      expect.objectContaining({ kind: "five_hour", label: "5-hour", percent: 86, tone: "warn" }),
      expect.objectContaining({ kind: "seven_day", label: "Weekly", percent: 31, tone: "ok" }),
    ]);
    const full = planWindows({ observedAt: minutes(0), windows: [{ kind: "five_hour", utilization: 1.02 }] }, now);
    expect(full[0]).toMatchObject({ percent: 102, tone: "full" });
  });

  it("ignores revoked connections, unknown windows, and connections without usage", () => {
    const unknown = claude(0.5);
    unknown.planUsage!.windows = [{ kind: "seven_day_opus" as "seven_day", utilization: 0.5 }];
    expect(usageByConnection([claude(0.5, { revoked: true }), unknown, claude(0.5, { planUsage: undefined })], now)).toEqual([]);
  });

  it("puts the connection closest to a limit first", () => {
    const low = claude(0.2, { id: "low", name: "Low" });
    const high = claude(0.9, { id: "high", name: "High" });
    expect(usageByConnection([low, high], now).map((item) => item.connection.id)).toEqual(["high", "low"]);
  });

  it("describes resets and observation times in plain words", () => {
    expect(formatReset(new Date(minutes(108)), now)).toBe("resets in 1h 48m");
    expect(formatReset(new Date(minutes(22)), now)).toBe("resets in 22m");
    expect(formatReset(new Date(minutes(3 * 24 * 60)), now)).toMatch(/^resets \S+ /);
    expect(formatObserved(new Date(minutes(-0.5)), now)).toBe("just now");
    expect(formatObserved(new Date(minutes(-2)), now)).toBe("2m ago");
    expect(formatObserved(new Date(minutes(-180)), now)).toBe("3h ago");
  });
});

describe("status bar usage button", () => {
  it("renders nothing when no connection reports usage", async () => {
    const list = vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [claude(0.5, { planUsage: undefined })] });
    const { container } = wrap(<UsageIndicator onOpenSettings={() => {}} />);
    await vi.waitFor(() => expect(list).toHaveBeenCalled());
    expect(container).toBeEmptyDOMElement();
  });

  it("stays a plain label below the warning level and opens the windows", async () => {
    vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [claude(0.62)] });
    const open = vi.fn();
    wrap(<UsageIndicator onOpenSettings={open} />);
    const button = await screen.findByRole("button", { name: "Usage" });
    await userEvent.click(button);
    const dialog = screen.getByRole("dialog", { name: "Plan usage" });
    expect(within(dialog).getByText("Claude")).toBeInTheDocument();
    expect(within(dialog).getByRole("meter", { name: "5-hour window used" })).toHaveAttribute("aria-valuenow", "62");
    expect(within(dialog).getByText(/not live/)).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole("button", { name: "Harness settings" }));
    expect(open).toHaveBeenCalled();
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("names the connection and its highest window near a limit", async () => {
    vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [claude(0.86)] });
    wrap(<UsageIndicator onOpenSettings={() => {}} />);
    const button = await screen.findByRole("button", { name: "Claude 86%" });
    expect(button).toHaveClass("usage-warn");
  });
});

describe("thread warning", () => {
  it("appears only on a Claude Thread whose Project connection is near a limit", async () => {
    vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [claude(1)] });
    const grant = vi.spyOn(api, "projectConnection").mockResolvedValue({ connectionId: "claude" });
    wrap(<ThreadPlanUsageWarning projectId="project" harness="claude" />);
    expect(await screen.findByRole("status")).toHaveTextContent(/Claude plan limit reached · resets in/);
    expect(grant).toHaveBeenCalledWith("project", "claude");
  });

  it("stays hidden below the warning level and for other harnesses", async () => {
    const list = vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [claude(0.5)] });
    const grant = vi.spyOn(api, "projectConnection").mockResolvedValue({ connectionId: "claude" });
    const { container } = wrap(
      <>
        <ThreadPlanUsageWarning projectId="project" harness="claude" />
        <ThreadPlanUsageWarning projectId="project" harness="codex" />
      </>,
    );
    await vi.waitFor(() => expect(list).toHaveBeenCalled());
    expect(container).toBeEmptyDOMElement();
    expect(grant).toHaveBeenCalledTimes(1);
  });
});
