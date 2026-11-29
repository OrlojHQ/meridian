import { useId, useState } from "react";

import { planCounts, type PlanStep, type ThreadPlan } from "./threadPlan";

function StepIcon({ status }: { status: PlanStep["status"] }) {
  switch (status) {
    case "completed":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="plan-step-icon">
          <circle cx="8" cy="8" r="6" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <path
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

function PlanStepList({ plan, id }: { plan: ThreadPlan; id?: string }) {
  return (
    <div id={id} className="plan-card" role="region" aria-label="Agent steps">
      <ol className="plan-steps">
        {plan.steps.map((step, index) => (
          <li key={`${index}-${step.title}`} className={`plan-step ${statusClass[step.status]}`}>
            <StepIcon status={step.status} />
            <span className="plan-step-title">{step.title}</span>
            <span className="sr-only"> ({statusAnnouncement[step.status]})</span>
          </li>
        ))}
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
  const [expanded, setExpanded] = useState(false);
  const listId = useId();
  if (active) {
    return <PlanStepList plan={plan} />;
  }
  const { completed, total } = planCounts(plan);
  const allDone = completed === total && total > 0;
  const label = allDone
    ? `${total} ${total === 1 ? "step" : "steps"} completed`
    : `${completed} of ${total} ${total === 1 ? "step" : "steps"} done`;
  return (
    <div className="plan-collapsed-group">
      <button
        type="button"
        className="tool-line plan-toggle"
        aria-expanded={expanded}
        aria-controls={listId}
        onClick={() => setExpanded((value) => !value)}
      >
        <StepIcon status={allDone ? "completed" : "pending"} />
        <span className="tool-name">{label}</span>
        <ChevronIcon open={expanded} />
      </button>
      {expanded && <PlanStepList plan={plan} id={listId} />}
    </div>
  );
}
