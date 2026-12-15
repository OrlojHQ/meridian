import { useCallback, useId, useRef, type AnimationEvent, type CSSProperties, type RefObject } from "react";
import { Link } from "react-router-dom";

import type { Thread, ThreadLink } from "../api/generated/types.gen";
import { BlockerPeek } from "./BlockerPeek";
import {
  flowSummary,
  laneName,
  useSubagentFlow,
  type AgentLane,
  type FlowController,
} from "./subagentFlow";
import { subagentDiffstat, subagentHref } from "./subagentReportModel";
import { useSubagentTabs } from "./subagentTabs";
import { HarnessMark } from "./ui/HarnessMark";
import { CheckIcon, ChevronIcon } from "./ui/Icons";
import { Spinner, usePrefersReducedMotion } from "./ui/loading";

function Branch({ offset }: { offset: number }) {
  // Each lane owns its path so new siblings never restart a running path.
  const start = 100 + offset * 200;
  const bend = Math.sign(offset) * 22;
  const path = offset === 0 ? "M100 0V72"
    : `M${start} 0 V10 Q${start} 32 ${start - bend} 32 H${100 + bend} Q100 32 100 54 V72`;
  return (
    <svg viewBox="0 0 200 72" preserveAspectRatio="none" className="agent-branch" aria-hidden="true">
      <path className="agent-branch-line" d={path} pathLength="1" />
      <path className="agent-ambient" d={path} pathLength="1" />
      <path className="agent-signal" d={path} pathLength="1" />
    </svg>
  );
}

function InlineBridge() {
  const path = "M0 12 H48";
  return (
    <svg viewBox="0 0 48 24" className="agent-bridge" aria-hidden="true">
      <path className="agent-branch-line" d={path} pathLength="1" />
      <path className="agent-ambient" d={path} pathLength="1" />
      <path className="agent-signal" d={path} pathLength="1" />
    </svg>
  );
}

function laneTone(status: AgentLane["status"]) {
  if (status === "Starting" || status === "Working") return "busy";
  if (status === "Awaiting approval" || status === "Needs input" || status === "Blocked") return "attention";
  if (status === "Done" || status === "Reported") return "done";
  if (status === "Failed") return "failed";
  return "quiet";
}

function LaneCard({ lane }: { lane: AgentLane }) {
  const { link, status } = lane;
  const tabs = useSubagentTabs();
  const pending = status === "Awaiting approval";
  const busy = status === "Starting" || status === "Working";
  const done = status === "Done" || status === "Reported";
  const name = laneName(link);
  const asTab = tabs?.capsuleId === link.parentCapsuleId;
  const diff = subagentDiffstat(link);
  return (
    <div className="agent-card">
      <div className="agent-card-row">
        <div className="agent-name">
          <HarnessMark harness={link.harness} size="sm" />
          {pending || !link.childThreadId || !link.childCapsuleId ? <bdi>{name}</bdi> : (
            <Link
              to={asTab ? tabs.openHref(link.childThreadId) : subagentHref(link)}
              replace={asTab}
              title={`Open ${name}`}
            ><bdi>{name}</bdi></Link>
          )}
        </div>
        <span className="agent-state">
          {busy && <Spinner />}
          {done && <CheckIcon />}
          {status}
        </span>
      </div>
      {diff ? <span className="agent-detail">{diff}</span> : null}
    </div>
  );
}

function LeadButton({
  lead, open, summary, hideSummary, disclosure, controlsId, onToggle,
}: {
  lead: Thread;
  open: boolean;
  summary: string;
  hideSummary: boolean;
  disclosure: RefObject<HTMLButtonElement | null>;
  controlsId: string;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      className="agent-lead"
      ref={disclosure}
      aria-expanded={open}
      aria-controls={open ? controlsId : undefined}
      onClick={onToggle}
    >
      <HarnessMark harness={lead.harness} size="sm" />
      <strong>Lead</strong>
      <span className={hideSummary ? "sr-only" : "agent-lead-status"}>
        {hideSummary ? null : <span className="agent-lead-sep" aria-hidden="true">·</span>}
        <span className={hideSummary ? undefined : "agent-lead-summary"} aria-live="polite">{summary}</span>
      </span>
      <ChevronIcon />
    </button>
  );
}

function LaneActions({
  lead, stale, waiting, approvals, reviewSpawns, disclosure,
}: {
  lead: Thread;
  stale: boolean;
  waiting: AgentLane[];
  approvals: AgentLane[];
  reviewSpawns: () => void;
  disclosure: RefObject<HTMLButtonElement | null>;
}) {
  if ((stale || waiting.length === 0) && approvals.length === 0) return null;
  return (
    <>
      {!stale && waiting.map(({ link }) => (
        <BlockerPeek
          key={link.id}
          lead={lead}
          linkId={link.id}
          thread={{ id: link.childThreadId, capsuleId: link.childCapsuleId }}
          label={laneName(link)}
          onAnswered={() => disclosure.current?.focus({ preventScroll: true })}
        />
      ))}
      {approvals.length > 0 && (
        <button type="button" className="secondary" onClick={reviewSpawns}>Review in Agents</button>
      )}
    </>
  );
}

function SubagentLanesView({
  lead, stale, reviewSpawns, flowController,
}: {
  lead: Thread;
  stale: boolean;
  reviewSpawns: () => void;
  flowController: FlowController;
}) {
  const reduced = usePrefersReducedMotion();
  const { flow, setFlow, hidden, setHidden } = flowController;
  const disclosure = useRef<HTMLButtonElement>(null);
  const restoreFocus = useCallback((node: HTMLElement | null) => {
    if (!node) return;
    return () => {
      if (node.contains(document.activeElement)) disclosure.current?.focus({ preventScroll: true });
    };
  }, []);
  const listId = useId();
  const actionsId = useId();
  const { lanes } = flow;
  if (!lanes.length) return null;
  const folding = flow.folding && !reduced && !stale;
  const open = !hidden && (!flow.collapsed || folding);
  const summary = stale ? "Showing last known activity" : flowSummary(lanes);
  const isInline = lanes.length === 1;
  const settled = lanes.every((lane) => lane.status === "Done" || lane.status === "Reported");
  const resting = !open && settled;
  const waiting = lanes.filter(({ status }) => status === "Needs input");
  const approvals = lanes.filter(({ status }) => status === "Awaiting approval");
  const onToggle = () => {
    setHidden(open);
    setFlow({
      ...flow, collapsed: false, folding: false,
      lanes: lanes.map((lane) => ({ ...lane, entering: false })),
    });
  };
  const onFoldEnd = (event: AnimationEvent<HTMLDivElement>) => {
    if (event.target !== event.currentTarget || !folding) return;
    if (event.animationName !== "agent-fold" && event.animationName !== "agent-fold-x") return;
    setFlow((current) => (current.folding ? { ...current, folding: false } : current));
  };
  const hasActions = (!stale && waiting.length > 0) || approvals.length > 0;
  const actions = hasActions ? (
    <LaneActions
      lead={lead}
      stale={stale}
      waiting={waiting}
      approvals={approvals}
      reviewSpawns={reviewSpawns}
      disclosure={disclosure}
    />
  ) : null;
  const className = [
    "agent-flow",
    isInline ? "is-inline" : "",
    open ? "" : "is-collapsed",
    resting ? "is-resting" : "",
  ].filter(Boolean).join(" ");
  const inlineLane = isInline ? lanes[0] : undefined;
  return (
    <section className={className} aria-label="Subagent activity" data-folding={folding}>
      {isInline ? (
        <>
          <div className="agent-inline-row">
            <LeadButton
              lead={lead}
              open={open}
              summary={summary}
              hideSummary={open}
              disclosure={disclosure}
              controlsId={hasActions ? `${listId} ${actionsId}` : listId}
              onToggle={onToggle}
            />
            {open && inlineLane && (
              <div
                id={listId}
                ref={restoreFocus}
                className={`agent-bridge-wrap is-${laneTone(inlineLane.status)}`}
                onAnimationEnd={onFoldEnd}
              >
                <div className="agent-inline-track">
                  <InlineBridge />
                  <div
                    className={`agent-lane is-${laneTone(inlineLane.status)}`}
                    data-entering={inlineLane.entering}
                  >
                    <LaneCard lane={inlineLane} />
                  </div>
                </div>
              </div>
            )}
          </div>
          {open && hasActions && (
            <div id={actionsId} className="agent-actions" ref={restoreFocus}>{actions}</div>
          )}
        </>
      ) : (
        <>
          <LeadButton
            lead={lead}
            open={open}
            summary={summary}
            hideSummary={false}
            disclosure={disclosure}
            controlsId={listId}
            onToggle={onToggle}
          />
          {open && (
            <div id={listId} ref={restoreFocus} className="agent-tree-wrap" onAnimationEnd={onFoldEnd}>
              <div className="agent-tree-inner">
                <ul className={lanes.length > 3 ? "agent-lanes is-list" : "agent-lanes"}>
                  {lanes.map((lane, index) => (
                    <li
                      key={lane.link.id}
                      className={`agent-lane is-${laneTone(lane.status)}`}
                      data-entering={lane.entering}
                      style={{ "--lane": Math.min(index, 2) } as CSSProperties}
                    >
                      {lanes.length <= 3 && <Branch offset={(lanes.length - 1) / 2 - index} />}
                      <LaneCard lane={lane} />
                    </li>
                  ))}
                </ul>
                {actions}
              </div>
            </div>
          )}
        </>
      )}
    </section>
  );
}

function ConnectedSubagentLanes({
  lead, links, fresh, stale, reviewSpawns,
}: {
  lead: Thread;
  links: readonly ThreadLink[];
  fresh: boolean;
  stale: boolean;
  reviewSpawns: () => void;
}) {
  const flowController = useSubagentFlow(lead, links, fresh);
  return (
    <SubagentLanesView
      lead={lead}
      stale={stale}
      reviewSpawns={reviewSpawns}
      flowController={flowController}
    />
  );
}

export function SubagentLanes({
  flowController,
  ...props
}: {
  lead: Thread;
  links: readonly ThreadLink[];
  fresh: boolean;
  stale: boolean;
  reviewSpawns: () => void;
  flowController?: FlowController;
}) {
  if (flowController) {
    return <SubagentLanesView {...props} flowController={flowController} />;
  }
  return <ConnectedSubagentLanes {...props} />;
}
