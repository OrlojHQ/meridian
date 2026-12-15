import { useQuery } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState } from "react";
import { NavLink } from "react-router-dom";

import type { NoteProposalSummary, Project } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { noteProposalPath } from "./ProjectNotes";
import { proposerName } from "./notesText";
import { usePrefersReducedMotion } from "./ui/loading";
import { isInstantMotion, useFlipList } from "./ui/motion";

// pendingProposalLine names the Project, the note and the proposing Thread
// only. It never quotes proposal or note text, so agent text cannot reach the
// operator before the review page frames it as agent text (ADR 0060
// section 7). The Thread is named by its bounded link name or its role.
export function pendingProposalLine(
  proposal: Pick<NoteProposalSummary, "name" | "source" | "delete">,
  projectName: string | undefined,
) {
  const thread = proposerName(proposal.source);
  return {
    note: `${proposal.name}.md${proposal.delete ? " (delete)" : ""}`,
    detail: `${projectName ?? "A Project"} · from ${thread}`,
  };
}

// NotesToReview is the Inbox's "Notes to review" section. A pending proposal
// raises no attention and no alert; it is only listed here and on the
// Project's Notes tab.
export function NotesToReview({ projects }: { projects: Project[] }) {
  const pending = useQuery(queries.pendingNoteProposals());
  const reduced = usePrefersReducedMotion();
  const items = useMemo(
    () => (pending.data?.items ?? []).filter((item) => item.state === "pending"),
    [pending.data?.items],
  );
  const itemKey = items.map((item) => item.id).join("|");
  const listRef = useRef<HTMLUListElement>(null);
  const previous = useRef(items);
  const leaveTimer = useRef<number | undefined>(undefined);
  const [leaving, setLeaving] = useState<NoteProposalSummary[]>([]);
  useEffect(() => () => window.clearTimeout(leaveTimer.current), []);
  useEffect(() => {
    if (reduced || isInstantMotion()) {
      previous.current = items;
      setLeaving([]);
      return;
    }
    const ids = new Set(items.map((item) => item.id));
    const removed = previous.current.filter((item) => !ids.has(item.id));
    previous.current = items;
    if (removed.length === 0) return;
    setLeaving((current) => {
      const merged = [...current.filter((item) => !ids.has(item.id))];
      for (const item of removed) {
        if (!merged.some((existing) => existing.id === item.id)) merged.push(item);
      }
      return merged;
    });
    window.clearTimeout(leaveTimer.current);
    leaveTimer.current = window.setTimeout(() => {
      leaveTimer.current = undefined;
      setLeaving([]);
    }, 220);
  }, [itemKey, items, reduced]);
  const visible = [
    ...items.map((item) => ({ item, leaving: false })),
    ...leaving.filter((item) => !items.some((current) => current.id === item.id)).map((item) => ({ item, leaving: true })),
  ];
  useFlipList(listRef, "[data-flip-id]", "data-flip-id", visible.map(({ item }) => item.id).join("|"), 280);
  if (visible.length === 0) return null;
  const names = new Map(projects.map((project) => [project.id, project.name]));
  return (
    <section className="capsule-group notes-to-review" aria-label="Notes to review">
      <h2>
        Notes to review
        <b className="notes-to-review-count" aria-label={`${items.length} to review`}>{items.length}</b>
      </h2>
      <ul ref={listRef}>
        {visible.map(({ item, leaving: gone }) => {
          const line = pendingProposalLine(item, names.get(item.projectId));
          return (
            <li key={item.id} data-flip-id={item.id} className={gone ? "is-leaving" : undefined}>
              <NavLink to={noteProposalPath(item.id)} className="capsule-row note-review-row">
                <span className="note-review-dot" aria-hidden="true" />
                <span className="capsule-row-body">
                  <span className="capsule-row-top">
                    <strong className="mono">{line.note}</strong>
                  </span>
                  <small>{line.detail}</small>
                </span>
              </NavLink>
            </li>
          );
        })}
      </ul>
    </section>
  );
}
