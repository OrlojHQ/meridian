import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useId, useRef, useState, type CSSProperties } from "react";
import { Link } from "react-router-dom";

import type { Thread, ThreadLink } from "../api/generated/types.gen";
import { harnessName } from "../shell/capsuleActivity";
import { BlockerPeek } from "./BlockerPeek";
import { advanceFlow, emptyFlow, flowSummary, laneName, type AgentLane } from "./subagentFlow";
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
      <path d={path} pathLength="1" />
      <path className="agent-signal" d={path} pathLength="1" />
    </svg>
  );
}

function Lane({ lane, index, count }: { lane: AgentLane; index: number; count: number }) {
  const { link, status, entering } = lane;
  const tabs = useSubagentTabs();
  const pending = status === "Awaiting approval";
  const busy = status === "Starting" || status === "Working";
  const done = status === "Done" || status === "Reported";
  const attention = pending || status === "Needs input" || status === "Blocked";
  const tone = busy ? "busy" : attention ? "attention" : done ? "done" : status === "Failed" ? "failed" : "quiet";
  const name = laneName(link);
  const asTab = tabs?.capsuleId === link.parentCapsuleId;
  return (
    <li
      className={`agent-lane is-${tone}`}
      data-entering={entering}
      style={{ "--lane": Math.min(index, 2) } as CSSProperties}
    >
      {count <= 3 && <Branch offset={(count - 1) / 2 - index} />}
      <div className="agent-card">
        <div className="agent-name">
          <HarnessMark harness={link.harness} size="md" />
          {pending || !link.childThreadId || !link.childCapsuleId ? <bdi>{name}</bdi> : (
            <Link
              to={asTab ? tabs.openHref(link.childThreadId) : subagentHref(link)}
              replace={asTab}
              title={`Open ${name}`}
            ><bdi>{name}</bdi></Link>
          )}
        </div>
        <span className="agent-detail">{subagentDiffstat(link) || harnessName(link.harness)}</span>
        <span className="agent-state">
          {busy && <Spinner />}
          {done && <CheckIcon />}
          {status}
        </span>
      </div>
    </li>
  );
}

export function SubagentLanes({
  lead, links, fresh, stale, reviewSpawns,
}: {
  lead: Thread;
  links: readonly ThreadLink[];
  fresh: boolean;
  stale: boolean;
  reviewSpawns: () => void;
}) {
  const reduced = usePrefersReducedMotion();
  const [flow, setFlow] = useState(emptyFlow);
  const [hidden, setHidden] = useState(false);
  const disclosure = useRef<HTMLButtonElement>(null);
  const restoreFocus = useCallback((tree: HTMLDivElement | null) => {
    if (!tree) return;
    return () => {
      if (tree.contains(document.activeElement)) disclosure.current?.focus({ preventScroll: true });
    };
  }, []);
  const listId = useId();
  const client = useQueryClient();
  if (flow.source !== links || flow.fresh !== fresh) {
    const next = advanceFlow(flow, lead, links, fresh);
    setFlow({
      ...next,
      lanes: reduced ? next.lanes.map((lane) => ({ ...lane, entering: false })) : next.lanes,
      folding: next.folding && !reduced && !hidden,
    });
    if (hidden && next.lanes.some(({ link, entering, status }) => entering ||
      ((status === "Needs input" || status === "Awaiting approval") &&
        !flow.lanes.some((old) => old.link.id === link.id && old.status === status)))) {
      setHidden(false);
    }
  } else if (reduced && (flow.folding || flow.lanes.some((lane) => lane.entering))) {
    setFlow({ ...flow, folding: false, lanes: flow.lanes.map((lane) => ({ ...lane, entering: false })) });
  }
  const { lanes } = flow;
  const waiting = lanes.filter(({ status }) => status === "Needs input");
  const approvals = lanes.filter(({ status }) => status === "Awaiting approval");
  const attention = JSON.stringify([...waiting, ...approvals].map(({ link }) => link.id).sort());
  const previousAttention = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (fresh && previousAttention.current && previousAttention.current !== attention) {
      void client.invalidateQueries({ queryKey: ["board"] });
    }
    previousAttention.current = fresh ? attention : undefined;
  }, [client, fresh, attention]);
  if (!lanes.length) return null;
  const folding = flow.folding && !reduced && !stale;
  const open = !hidden && (!flow.collapsed || folding);
  const summary = stale ? "Showing last known activity" : flowSummary(lanes);
  return (
    <section className="agent-flow" aria-label="Subagent activity" data-folding={folding}>
      <button
        type="button"
        className="agent-lead"
        ref={disclosure}
        aria-expanded={open}
        aria-controls={open ? listId : undefined}
        onClick={() => {
          setHidden(open);
          setFlow({ ...flow, collapsed: false, folding: false,
            lanes: lanes.map((lane) => ({ ...lane, entering: false })) });
        }}
      >
        <HarnessMark harness={lead.harness} size="lg" />
        <span><strong>Lead</strong><span aria-live="polite">{summary}</span></span>
        <ChevronIcon />
      </button>
      {open && (
        <div
          id={listId}
          ref={restoreFocus}
          className="agent-tree"
          onAnimationEnd={(event) => {
            if (event.animationName !== "agent-fold" || !folding) return;
            setFlow((current) => ({ ...current, folding: false }));
          }}
        >
          <ul className={`agent-lanes${lanes.length > 3 ? " is-list" : ""}`}>
            {lanes.map((lane, index) => (
              <Lane key={lane.link.id} lane={lane} index={index} count={lanes.length} />
            ))}
          </ul>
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
        </div>
      )}
    </section>
  );
}
