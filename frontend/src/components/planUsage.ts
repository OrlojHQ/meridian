import { useEffect, useState } from "react";

import type { PlanUsage, ProviderConnection } from "../api/generated/types.gen";

// Plan usage (ADR 0067): the rolling windows a subscription connection has
// used, as the provider gateway last saw them. The numbers move only when a
// request goes through the gateway, so every view says when they were read.

export type UsageTone = "ok" | "warn" | "full";

export type UsageWindowView = {
  kind: string;
  label: string;
  percent: number;
  tone: UsageTone;
  resetsAt?: Date;
};

export type ConnectionUsage = {
  connection: ProviderConnection;
  observedAt: Date;
  windows: UsageWindowView[];
  /** The window closest to its limit. */
  top: UsageWindowView;
};

/** From this fraction a window is shown as a warning. */
export const USAGE_WARN = 0.8;

const windowLabels: Record<string, string> = { five_hour: "5-hour", seven_day: "Weekly" };

export function usageTone(fraction: number): UsageTone {
  if (fraction >= 1) return "full";
  if (fraction >= USAGE_WARN) return "warn";
  return "ok";
}

function validDate(value: string | undefined) {
  if (!value) return undefined;
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? undefined : date;
}

/**
 * The windows still worth showing. A window whose reset time has passed no
 * longer describes the plan, so it is left out rather than shown stale.
 */
export function planWindows(usage: PlanUsage | undefined, now: Date): UsageWindowView[] {
  if (!usage) return [];
  const views: UsageWindowView[] = [];
  for (const window of usage.windows ?? []) {
    const label = windowLabels[window.kind];
    if (!label || typeof window.utilization !== "number" || !Number.isFinite(window.utilization)) continue;
    const resetsAt = validDate(window.resetsAt);
    if (resetsAt && resetsAt.getTime() <= now.getTime()) continue;
    const fraction = Math.max(0, window.utilization);
    views.push({
      kind: window.kind,
      label,
      percent: Math.round(fraction * 100),
      tone: usageTone(fraction),
      resetsAt,
    });
  }
  return views;
}

function highest(windows: UsageWindowView[]) {
  return windows.reduce((top, window) => (window.percent > top.percent ? window : top));
}

export function connectionUsage(connection: ProviderConnection, now: Date): ConnectionUsage | undefined {
  if (connection.revoked || !connection.planUsage) return undefined;
  const observedAt = validDate(connection.planUsage.observedAt);
  const windows = planWindows(connection.planUsage, now);
  if (!observedAt || windows.length === 0) return undefined;
  return { connection, observedAt, windows, top: highest(windows) };
}

/** Connections with usage to show, the one closest to a limit first. */
export function usageByConnection(items: ProviderConnection[] | undefined, now: Date): ConnectionUsage[] {
  const usages: ConnectionUsage[] = [];
  for (const item of items ?? []) {
    const usage = connectionUsage(item, now);
    if (usage) usages.push(usage);
  }
  return usages.sort((a, b) => b.top.percent - a.top.percent);
}

function duration(ms: number) {
  const minutes = Math.max(1, Math.round(ms / 60_000));
  if (minutes < 60) return `${minutes}m`;
  const hours = Math.floor(minutes / 60);
  const rest = minutes % 60;
  return rest === 0 ? `${hours}h` : `${hours}h ${rest}m`;
}

export function formatReset(resetsAt: Date | undefined, now: Date) {
  if (!resetsAt) return "";
  const ms = resetsAt.getTime() - now.getTime();
  if (ms < 24 * 60 * 60_000) return `resets in ${duration(ms)}`;
  const day = resetsAt.toLocaleDateString(undefined, { weekday: "short" });
  const time = resetsAt.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
  return `resets ${day} ${time}`;
}

export function formatObserved(observedAt: Date, now: Date) {
  const ms = Math.max(0, now.getTime() - observedAt.getTime());
  if (ms < 60_000) return "just now";
  const minutes = Math.floor(ms / 60_000);
  if (minutes < 60) return `${minutes}m ago`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `${hours}h ago`;
  return `${Math.floor(hours / 24)}d ago`;
}

/** The current time, refreshed so relative times and expired windows update. */
export function useNow(intervalMs = 30_000) {
  const [now, setNow] = useState(() => new Date());
  useEffect(() => {
    const timer = window.setInterval(() => setNow(new Date()), intervalMs);
    return () => window.clearInterval(timer);
  }, [intervalMs]);
  return now;
}
