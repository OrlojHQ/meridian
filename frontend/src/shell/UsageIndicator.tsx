import { useQuery } from "@tanstack/react-query";
import { useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";

import { api } from "../api/client";
import { UsageWindows } from "../components/PlanUsageMeters";
import { formatObserved, usageByConnection, useNow } from "../components/planUsage";
import { ProviderMark } from "../components/ui/ProviderMark";

type Box = { bottom: number; left: number };

// The status bar's plan usage button (ADR 0067). It is generic: one popover
// section per connection that reports usage. It stays a plain "Usage" label
// until some window reaches the warning level, then names that connection.
// With no connection reporting usage it renders nothing.
export function UsageIndicator({ onOpenSettings }: { onOpenSettings: () => void }) {
  const now = useNow();
  const connections = useQuery({
    queryKey: ["provider-connections"],
    queryFn: api.providerConnections,
    refetchInterval: 60_000,
  });
  const usages = usageByConnection(connections.data?.items, now);
  const [open, setOpen] = useState(false);
  const [box, setBox] = useState<Box>();
  const button = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const panelId = useId();

  useLayoutEffect(() => {
    if (!open || !button.current) return;
    const place = () => {
      const rect = button.current!.getBoundingClientRect();
      const width = Math.min(352, window.innerWidth - 16);
      setBox({
        bottom: window.innerHeight - rect.top + 6,
        left: Math.max(8, Math.min(rect.left, window.innerWidth - width - 8)),
      });
    };
    place();
    window.addEventListener("resize", place);
    return () => window.removeEventListener("resize", place);
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const close = (event: MouseEvent) => {
      const target = event.target as Node;
      if (!panel.current?.contains(target) && !button.current?.contains(target)) setOpen(false);
    };
    const escape = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      event.stopPropagation();
      setOpen(false);
      button.current?.focus();
    };
    window.addEventListener("mousedown", close);
    window.addEventListener("keydown", escape, true);
    return () => {
      window.removeEventListener("mousedown", close);
      window.removeEventListener("keydown", escape, true);
    };
  }, [open]);

  if (usages.length === 0) return null;
  const first = usages[0];
  const tone = first.top.tone;
  const label = tone === "ok" ? "Usage" : `${first.connection.name} ${first.top.percent}%`;
  const title =
    tone === "ok"
      ? "Plan usage"
      : `${first.connection.name}: ${first.top.label.toLowerCase()} window ${first.top.percent}% used`;

  return (
    <>
      <button
        ref={button}
        type="button"
        className={`status-usage usage-${tone}`}
        aria-haspopup="dialog"
        aria-expanded={open}
        aria-controls={open ? panelId : undefined}
        title={title}
        onClick={() => setOpen((value) => !value)}
      >
        <UsageGlyph />
        <span>{label}</span>
      </button>
      {open && box &&
        createPortal(
          <div
            ref={panel}
            id={panelId}
            role="dialog"
            aria-label="Plan usage"
            className="usage-popover"
            style={{ bottom: box.bottom, left: box.left }}
          >
            <header className="usage-popover-header">
              <strong>Plan usage</strong>
              <button
                type="button"
                className="usage-popover-link"
                onClick={() => {
                  setOpen(false);
                  onOpenSettings();
                }}
              >
                Harness settings
              </button>
            </header>
            {usages.map((usage) => (
              <section key={usage.connection.id} className="usage-popover-section" aria-label={usage.connection.name}>
                <div className="usage-popover-connection">
                  <span className="usage-popover-name">
                    <ProviderMark provider={usage.connection.provider} size="sm" />
                    {usage.connection.name}
                  </span>
                  <span className="usage-observed">{formatObserved(usage.observedAt, now)}</span>
                </div>
                <UsageWindows usage={usage} now={now} />
              </section>
            ))}
            <p className="usage-popover-note">Updated when a request goes through Meridian, not live.</p>
          </div>,
          document.body,
        )}
    </>
  );
}

function UsageGlyph() {
  return (
    <svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round">
      <path d="M2.5 11.5a5.5 5.5 0 1 1 11 0" />
      <path d="M8 11.5 10.5 7" />
    </svg>
  );
}
