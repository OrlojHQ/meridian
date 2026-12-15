import { useRef, type ReactNode } from "react";

import { useSlidingIndicator } from "./motion";

export function Tabs({
  label,
  value,
  onChange,
  tabs,
  variant = "segmented",
}: {
  label: string;
  value: string;
  onChange: (value: string) => void;
  tabs: { id: string; label: string; icon?: ReactNode }[];
  // "underline" is a quiet row of text tabs for compact headers, where a
  // segmented control would outweigh the content below it.
  variant?: "segmented" | "underline";
}) {
  const style = variant === "underline" ? "underline-tabs" : "segmented-control";
  const list = useRef<HTMLDivElement>(null);
  const indicator = useSlidingIndicator(
    list,
    '[aria-selected="true"]',
    [value, variant, tabs.map((tab) => tab.id).join(",")],
    "x",
  );
  return (
    <div
      ref={list}
      className={`ui-tabs ${style}${indicator.ready ? " has-indicator" : ""}`}
      role="tablist"
      aria-label={label}
    >
      <span className="ui-sliding-indicator" style={indicator.style} aria-hidden="true" />
      {tabs.map((tab) => (
        <button
          key={tab.id}
          type="button"
          role="tab"
          aria-selected={value === tab.id}
          className={value === tab.id ? "active" : undefined}
          onClick={() => onChange(tab.id)}
        >
          {tab.icon}
          {tab.label}
        </button>
      ))}
    </div>
  );
}
