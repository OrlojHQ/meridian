import { useQuery } from "@tanstack/react-query";

import { api } from "../api/client";
import type { ProviderConnection } from "../api/generated/types.gen";
import {
  connectionUsage,
  formatObserved,
  formatReset,
  useNow,
  type ConnectionUsage,
  type UsageWindowView,
} from "./planUsage";

export function UsageBar({ window, compact = false }: { window: UsageWindowView; compact?: boolean }) {
  return (
    <span
      className={`usage-bar usage-${window.tone}${compact ? " usage-bar-compact" : ""}`}
      role="meter"
      aria-label={`${window.label} window used`}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={Math.min(window.percent, 100)}
      aria-valuetext={`${window.percent}%`}
    >
      <span style={{ width: `${Math.min(window.percent, 100)}%` }} />
    </span>
  );
}

/** One row per window: label, bar, percent, and when it resets. */
export function UsageWindows({ usage, now }: { usage: ConnectionUsage; now: Date }) {
  return (
    <dl className="usage-windows">
      {usage.windows.map((window) => (
        <div key={window.kind} className={`usage-window usage-${window.tone}`}>
          <dt>{window.label}</dt>
          <dd>
            <UsageBar window={window} />
            <span className="usage-percent">{window.percent}%</span>
            <span className="usage-reset">{formatReset(window.resetsAt, now)}</span>
          </dd>
        </div>
      ))}
    </dl>
  );
}

/** Plan usage on a Harness settings connection card. */
export function ConnectionPlanUsage({ connection }: { connection: ProviderConnection }) {
  const now = useNow();
  const usage = connectionUsage(connection, now);
  if (!usage) return null;
  return (
    <section className="connection-usage" aria-label={`${connection.name} plan usage`}>
      <header>
        <span>Plan usage</span>
        <span className="usage-observed">from the last request, {formatObserved(usage.observedAt, now)}</span>
      </header>
      <UsageWindows usage={usage} now={now} />
    </section>
  );
}

/**
 * A Thread toolbar warning shown only when the Project's Claude connection
 * is close to, or at, a plan limit. Below that the status bar is enough.
 */
export function ThreadPlanUsageWarning({ projectId, harness }: { projectId?: string; harness: string }) {
  const now = useNow();
  const enabled = Boolean(projectId) && harness === "claude";
  const grant = useQuery({
    queryKey: ["project-connection", projectId, harness],
    queryFn: () => api.projectConnection(projectId!, harness),
    enabled,
    staleTime: 60_000,
  });
  const connections = useQuery({
    queryKey: ["provider-connections"],
    queryFn: api.providerConnections,
    enabled: enabled && Boolean(grant.data?.connectionId),
    refetchInterval: 60_000,
  });
  const connection = connections.data?.items.find((item) => item.id === grant.data?.connectionId);
  const usage = connection ? connectionUsage(connection, now) : undefined;
  if (!usage || usage.top.tone === "ok") return null;
  const { top } = usage;
  const reset = formatReset(top.resetsAt, now);
  const text = top.tone === "full" ? `Claude plan limit reached${reset ? ` · ${reset}` : ""}` : `Claude plan ${top.percent}%${reset ? ` · ${reset}` : ""}`;
  return (
    <span
      className={`thread-plan-usage usage-${top.tone}`}
      role="status"
      title={`${usage.connection.name}: ${top.label.toLowerCase()} window ${top.percent}% used, as of ${formatObserved(usage.observedAt, now)}`}
    >
      <UsageBar window={top} compact />
      <span>{text}</span>
    </span>
  );
}
