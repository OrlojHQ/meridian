import { useEffect, useId, useLayoutEffect, useRef, useState } from "react";

import { isInstantMotion, SmoothDisclosure, useSlidingIndicator } from "./ui/motion";
import { usePrefersReducedMotion } from "./ui/loading";
import { planCounts, type PlanStep, type ThreadPlan } from "./threadPlan";

// Titles of plans that were on screen while a turn was running. The settled
// card reads this during its first render, before the live card's cleanup.
const livePlanKeys = new Set<string>();

function planKey(plan: ThreadPlan) {
  return plan.steps.map((step) => step.title).join("\0");
}

function StepIcon({ status, draw }: { status: PlanStep["status"]; draw?: boolean }) {
  switch (status) {
    case "completed":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className={`plan-step-icon${draw ? " is-drawing" : ""}`}>
          <circle cx="8" cy="8" r="6" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <path
            className="plan-check"
            pathLength="1"
            d="m5.5 8.1 1.7 1.7 3.4-3.6"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.5"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
        </svg>
      );
    case "in_progress":
      return (
        <span className="plan-step-dots" aria-hidden="true">
          <span />
          <span />
          <span />
          <span />
        </span>
      );
    case "skipped":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="plan-step-icon">
          <circle cx="8" cy="8" r="6" fill="none" stroke="currentColor" strokeWidth="1.4" strokeDasharray="2 2" />
          <path d="M5.5 8h5" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
        </svg>
      );
    case "failed":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="plan-step-icon">
          <circle cx="8" cy="8" r="6" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <path
            d="m6 6 4 4m0-4-4 4"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.5"
            strokeLinecap="round"
          />
        </svg>
      );
    default:
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="plan-step-icon">
          <circle cx="8" cy="8" r="6" fill="none" stroke="currentColor" strokeWidth="1.4" />
        </svg>
      );
  }
}

function ChevronIcon({ open }: { open: boolean }) {
  return (
    <svg
      viewBox="0 0 16 16"
      aria-hidden="true"
      className={`plan-chevron${open ? " open" : ""}`}
      fill="none"
      stroke="currentColor"
      strokeWidth="1.6"
    >
      <path d="m6 4 4 4-4 4" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

const statusClass: Record<PlanStep["status"], string> = {
  pending: "is-pending",
  in_progress: "is-in-progress",
  completed: "is-completed",
  skipped: "is-skipped",
  failed: "is-failed",
};

const statusAnnouncement: Record<PlanStep["status"], string> = {
  pending: "Pending",
  in_progress: "In progress",
  completed: "Completed",
  skipped: "Skipped",
  failed: "Failed",
};

function useJustCompleted(plan: ThreadPlan) {
  const reduced = usePrefersReducedMotion();
  const previous = useRef<Set<string> | null>(null);
  const timers = useRef<Set<number>>(new Set());
  const [flashing, setFlashing] = useState<ReadonlySet<string>>(() => new Set());
  const completed = plan.steps.filter((step) => step.status === "completed").map((step) => step.title);
  const completedKey = completed.join("\0");
  const just = new Set<string>(flashing);
  if (previous.current && !reduced) {
    for (const title of completed) {
      if (!previous.current.has(title)) just.add(title);
    }
  }
  useEffect(() => {
    const activeTimers = timers.current;
    return () => {
      for (const id of activeTimers) window.clearTimeout(id);
      activeTimers.clear();
    };
  }, []);
  useEffect(() => {
    const prev = previous.current;
    const currentCompleted = completedKey ? completedKey.split("\0") : [];
    previous.current = new Set(currentCompleted);
    if (!prev || reduced) return;
    const added = currentCompleted.filter((title) => !prev.has(title));
    if (added.length === 0) return;
    setFlashing((current) => {
      const next = new Set(current);
      for (const title of added) next.add(title);
      return next;
    });
    const timer = window.setTimeout(() => {
      timers.current.delete(timer);
      setFlashing((current) => {
        const next = new Set(current);
        for (const title of added) next.delete(title);
        return next.size === current.size ? current : next;
      });
    }, 360);
    timers.current.add(timer);
  }, [completedKey, reduced]);
  return just;
}

function PlanStepList({ plan, id }: { plan: ThreadPlan; id?: string }) {
  const listRef = useRef<HTMLDivElement>(null);
  const just = useJustCompleted(plan);
  const signature = plan.steps.map((step) => `${step.title}:${step.status}`).join("|");
  const rail = useSlidingIndicator(listRef, ".plan-step.is-in-progress", [signature], "y");
  const hasActive = plan.steps.some((step) => step.status === "in_progress");
  return (
    <div id={id} ref={listRef} className="plan-card" role="region" aria-label="Agent steps">
      {hasActive && (
        <span className="plan-active-rail ui-sliding-indicator" style={rail.style} aria-hidden="true" />
      )}
      <ol className="plan-steps">
        {plan.steps.map((step, index) => {
          const fresh = just.has(step.title);
          return (
            <li
              key={`${index}-${step.title}`}
              className={`plan-step ${statusClass[step.status]}${fresh ? " is-just-completed" : ""}`}
            >
              <StepIcon status={step.status} draw={fresh} />
              <span className="plan-step-title">{step.title}</span>
              <span className="sr-only"> ({statusAnnouncement[step.status]})</span>
            </li>
          );
        })}
        {plan.more > 0 && (
          <li className="plan-step is-more">
            <span className="plan-step-title">… {plan.more} more</span>
          </li>
        )}
      </ol>
    </div>
  );
}

// ThreadPlanCard renders a harness's native step checklist. While a turn is
// actively running, the card is shown expanded right above the live activity
// line; for completed turns it collapses to a quiet summary row that opens on
// click.
export function ThreadPlanCard({ plan, active }: { plan: ThreadPlan; active: boolean }) {
  const listId = useId();
  const key = planKey(plan);
  const reduced = usePrefersReducedMotion();
  const [expanded, setExpanded] = useState(false);
  const [folding, setFolding] = useState(() => !active && livePlanKeys.has(key));

  useLayoutEffect(() => {
    if (active) {
      livePlanKeys.add(key);
      return () => {
        livePlanKeys.delete(key);
      };
    }
    if (!folding) return;
    if (reduced || isInstantMotion()) {
      setFolding(false);
      return;
    }
    const frame = requestAnimationFrame(() => setFolding(false));
    return () => cancelAnimationFrame(frame);
  }, [active, folding, key, reduced]);

  const showList = active || expanded || folding;
  const { completed, total } = planCounts(plan);
  const allDone = completed === total && total > 0;
  const label = allDone
    ? `${total} ${total === 1 ? "step" : "steps"} completed`
    : `${completed} of ${total} ${total === 1 ? "step" : "steps"} done`;
  return (
    <div className={active ? "plan-live-group" : "plan-collapsed-group"}>
      {!active && (
        <button
          type="button"
          className="tool-line plan-toggle"
          aria-expanded={expanded || folding}
          aria-controls={listId}
          onClick={() => setExpanded((value) => !value)}
        >
          <StepIcon status={allDone ? "completed" : "pending"} />
          <span className="tool-name">{label}</span>
          <ChevronIcon open={expanded || folding} />
        </button>
      )}
      <SmoothDisclosure open={showList}>
        <PlanStepList plan={plan} id={active ? undefined : listId} />
      </SmoothDisclosure>
    </div>
  );
}
