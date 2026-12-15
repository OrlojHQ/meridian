import { useId, useRef, useState } from "react";
import { Link } from "react-router-dom";

import type { ThreadLink } from "../api/generated/types.gen";
import type { ChatItem } from "./threadChat";
import { ChevronIcon, ThreadIcon } from "./ui/Icons";
import { SmoothDisclosure } from "./ui/motion";
import {
  resolveSubagentReport,
  routineReport,
  subagentHref,
  subagentPhaseLabels,
  subagentsNeedingYou,
} from "./subagentReportModel";

// Cap routine names only. Always name every worker with an exceptional status.
const MAX_NAMED_REPORTS = 3;

// SubagentReportGroup is the quiet line where Meridian woke the lead with
// subagent report headlines. The lead's next reply summarizes them, each
// subagent's Thread holds its full output, and the Agents panel shows each
// status, so the line names the subagents and links to their Threads
// instead of repeating report text. The exact wake prompt, including any
// operator-activity notice, is one click away. It is never drawn as an
// operator message (ADR 0029, from_subagents provenance).
export function SubagentReportGroup({
  item,
  links,
}: {
  item: Extract<ChatItem, { kind: "subagent_reports" }>;
  links: readonly ThreadLink[];
}) {
  const [open, setOpen] = useState(false);
  const wakeId = useId();
  const reports = item.reports.map((report) => resolveSubagentReport(report, links));
  // Don't bury a blocker or failure in "+N more", even for older wakes
  // written before the daemon began ordering urgent outcomes first.
  const urgent = reports.filter((report) => !routineReport(report));
  const routine = reports.filter(routineReport).slice(0, Math.max(0, MAX_NAMED_REPORTS - urgent.length));
  const named = reports.filter((report) => !routineReport(report) || routine.includes(report));
  const more = reports.length - named.length;
  const count = item.count || reports.length;
  const described = reports.map((report) => {
    const suffix = routineReport(report) ? "" : report.status;
    return suffix ? `${report.name} ${suffix}` : report.name;
  });
  const label = described.length > 0
    ? `Subagent reports delivered by Meridian: ${described.join(", ")}`
    : `Meridian delivered ${count} ${count === 1 ? "subagent report" : "subagent reports"}`;
  const hasDetails =
    reports.some((report) => Boolean(report.summary)) ||
    item.notices.length > 0 ||
    Boolean(item.wakeText);
  return (
    <div className="subagent-wake-line" role="group" aria-label={label}>
      <div
        className={`subagent-wake-header${hasDetails ? " interactive" : ""}`}
        onClick={
          hasDetails
            ? (event) => {
                if ((event.target as HTMLElement).closest("a, button")) return;
                setOpen((value) => !value);
              }
            : undefined
        }
      >
        <span className="tool-icon">
          <ThreadIcon />
        </span>
        <span className="subagent-wake-summary">
          {named.length === 0 ? (
            <span className="tool-name">
              {count === 1 ? "Subagent reported" : `${count} subagents reported`}
            </span>
          ) : (
            <>
              <span className="tool-name">Reported by</span>{" "}
              {named.map((report, index) => {
                const suffix = routineReport(report) ? "" : report.status;
                return (
                  <span key={`${report.linkId ?? report.name}-${index}`} className="subagent-wake-name">
                    {index > 0 && ", "}
                    {report.href ? <Link to={report.href}>{report.name}</Link> : report.name}
                    {suffix && <span className="subagent-wake-status"> {suffix}</span>}
                  </span>
                );
              })}
              {more > 0 && <span className="subagent-wake-more"> +{more} more</span>}
            </>
          )}
        </span>
        {hasDetails && (
          <button
            type="button"
            className="subagent-wake-toggle"
            aria-label={`${open ? "Hide" : "Show"} subagent reports · ${described.length ? `Reported by ${described.join(", ")}` : label}`}
            aria-expanded={open}
            aria-controls={wakeId}
            onClick={() => setOpen((value) => !value)}
          >
            <ChevronIcon className="tool-chevron" />
          </button>
        )}
      </div>
      {hasDetails && (
        <SmoothDisclosure open={open} id={wakeId}>
          <div className="subagent-wake-panel">
            <ReportDetails item={item} links={links} />
          </div>
        </SmoothDisclosure>
      )}
    </div>
  );
}

export function ReportDetails({
  item,
  links,
}: {
  item: Extract<ChatItem, { kind: "subagent_reports" }>;
  links: readonly ThreadLink[];
}) {
  const reports = item.reports.map((report) => resolveSubagentReport(report, links));
  return (
    <>
      {reports.length > 0 ? (
        <ul className="subagent-report-list">
          {reports.map((report, index) => (
            <li key={`${report.linkId ?? report.name}-${index}`} className="subagent-report-item">
              <div className="subagent-report-item-head">
                <span className="tool-name">
                  {report.href ? <Link to={report.href}>{report.name}</Link> : report.name}
                </span>
                {report.sequence && <span>Report {report.sequence}</span>}
                {!routineReport(report) && <span className="subagent-wake-status">{report.status}</span>}
              </div>
              {report.summary && <div className="subagent-report-body">{report.summary}</div>}
            </li>
          ))}
        </ul>
      ) : (
        item.wakeText && <div className="subagent-report-body">{item.wakeText}</div>
      )}
      {item.notices.map((notice, index) => (
        <p key={index} className="subagent-wake-notice">{notice}</p>
      ))}
    </>
  );
}

export function SubagentNeedsYouTray({ links }: { links: readonly ThreadLink[] }) {
  const needing = subagentsNeedingYou(links);
  const cached = useRef(needing);
  if (needing.length > 0) cached.current = needing;
  const rows = needing.length > 0 ? needing : cached.current;
  if (rows.length === 0) return null;
  const noun = rows.length === 1 ? "subagent needs you" : "subagents need you";
  return (
    <SmoothDisclosure open={needing.length > 0} className="subagent-tray-collapse">
      <section className="subagent-tray" aria-label="Subagents that need you">
        <div className="subagent-tray-inner">
          <p>
            <strong>
              {rows.length} {noun}
            </strong>
          </p>
          <ul>
            {rows.map((link) => (
              <li key={link.id}>
                <Link to={subagentHref(link)} className="subagent-name">
                  {link.name}
                </Link>
                <span className="badge subagent-phase phase-awaiting_operator">
                  {subagentPhaseLabels.awaiting_operator}
                </span>
              </li>
            ))}
          </ul>
        </div>
      </section>
    </SmoothDisclosure>
  );
}
