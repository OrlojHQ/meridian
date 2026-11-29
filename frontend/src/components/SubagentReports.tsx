import { useId, useState } from "react";
import { Link } from "react-router-dom";

import type { ThreadLink } from "../api/generated/types.gen";
import type { ChatItem } from "./threadChat";
import { ChevronIcon, ThreadIcon } from "./ui/Icons";
import {
  resolveSubagentReport,
  subagentHref,
  subagentPhaseLabels,
  subagentsNeedingYou,
} from "./subagentReportModel";

// At most this many subagents are named on the line; the rest are counted.
const MAX_NAMED_REPORTS = 3;

// A report that ended its turn or said it was done is a normal finish and
// shows only the subagent's name. Anything else, such as failed or blocked,
// is said on the line.
const NORMAL_FINISH = new Set(["turn ended", "done"]);

function reportStatusSuffix(status: string) {
  return NORMAL_FINISH.has(status) ? "" : status;
}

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
  const named = reports.slice(0, MAX_NAMED_REPORTS);
  const more = reports.length - named.length;
  const count = item.count || reports.length;
  const described = reports.map((report) => {
    const suffix = reportStatusSuffix(report.status);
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
                const suffix = reportStatusSuffix(report.status);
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
            aria-label={open ? "Hide subagent reports" : "Show subagent reports"}
            aria-expanded={open}
            aria-controls={wakeId}
            onClick={() => setOpen((value) => !value)}
          >
            <ChevronIcon className="tool-chevron" />
          </button>
        )}
      </div>
      {hasDetails && open && (
        <div id={wakeId} className="subagent-wake-panel">
          {reports.length > 0 ? (
            <ul className="subagent-report-list">
              {reports.map((report, index) => {
                const suffix = reportStatusSuffix(report.status);
                return (
                  <li key={`${report.linkId ?? report.name}-${index}`} className="subagent-report-item">
                    <div className="subagent-report-item-head">
                      <span className="tool-name">
                        {report.href ? <Link to={report.href}>{report.name}</Link> : report.name}
                      </span>
                      {suffix && <span className="subagent-wake-status">{suffix}</span>}
                    </div>
                    {report.summary && (
                      <div className="subagent-report-body">{report.summary}</div>
                    )}
                  </li>
                );
              })}
            </ul>
          ) : (
            item.wakeText && <div className="subagent-report-body">{item.wakeText}</div>
          )}
          {item.notices.map((notice, index) => (
            <p key={index} className="subagent-wake-notice">
              {notice}
            </p>
          ))}
        </div>
      )}
    </div>
  );
}

export function SubagentNeedsYouTray({ links }: { links: readonly ThreadLink[] }) {
  const needing = subagentsNeedingYou(links);
  if (needing.length === 0) return null;
  const noun = needing.length === 1 ? "subagent needs you" : "subagents need you";
  return (
    <section className="subagent-tray" aria-label="Subagents that need you">
      <div className="subagent-tray-inner">
        <p>
          <strong>
            {needing.length} {noun}
          </strong>
        </p>
        <ul>
          {needing.map((link) => (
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
  );
}
