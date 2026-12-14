package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

func (r *repository) ListBoardCapsules(ctx context.Context, owner domain.UserID, project domain.ProjectID, page ports.Page) ([]domain.Capsule, bool, error) {
	if page.Offset < 0 || page.Limit < 1 || page.Limit > 500 {
		return nil, false, domain.ErrInvalid
	}
	if project != "" {
		if _, err := r.GetProject(ctx, project); err != nil {
			return nil, false, err
		}
	}
	rows, err := r.q.QueryContext(ctx, `
		SELECT c.id, c.project_id, c.timeline_id, c.name, c.launcher_harness, c.state,
			c.desired_state, c.provider_resource_id, c.origin_moment_id, c.restore_complete,
			c.maintenance, c.failure, c.failure_code, c.image_reference, c.role,
			c.lead_thread_id, c.link_id, c.promoted_at, c.last_activity_at, c.created_at,
			c.updated_at, c.resource_version, c.owner_user_id
		FROM projects p JOIN capsules c ON c.project_id = p.id
		WHERE (? = '' OR p.owner_user_id = ?) AND c.owner_user_id = p.owner_user_id
			AND p.state <> 'deleted' AND (? = '' OR p.id = ?) AND c.state <> 'Deleted'
		ORDER BY p.created_at, p.id, c.created_at, c.id LIMIT ? OFFSET ?`,
		owner, owner, project, project, page.Limit+1, page.Offset)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var capsules []domain.Capsule
	for rows.Next() {
		if len(capsules) == page.Limit {
			return capsules, true, nil
		}
		capsule, err := scanCapsule(rows)
		if err != nil {
			return nil, false, err
		}
		capsules = append(capsules, capsule)
	}
	return capsules, false, rows.Err()
}

// Probe the unique active index first. Only an inactive Capsule needs to
// compare history. Strip the UTC suffix so RFC3339Nano's variable-length
// fractions sort correctly even for times within the same second.
const boardPrimaryThread = `COALESCE(
	(SELECT id FROM threads WHERE capsule_id = c.id AND state = 'active'),
	(SELECT id FROM threads WHERE capsule_id = c.id AND state <> 'deleted'
	 ORDER BY rtrim(updated_at, 'Z') DESC, created_at, id LIMIT 1))`

// Collect only keys from the histories, then fetch the selected rows in
// batches. In particular, absent deliveries and checks cost no extra queries.
const boardKeys = `
	SELECT c.id, t.id,
		COALESCE((SELECT id FROM runs WHERE id = t.current_run_id AND capsule_id = c.id),
			(SELECT id FROM runs WHERE capsule_id = c.id
			ORDER BY created_at DESC, id DESC LIMIT 1)),
		(SELECT id FROM deliveries WHERE capsule_id = c.id
			ORDER BY created_at DESC, id DESC LIMIT 1),
		(SELECT id FROM remote_ci_watches WHERE capsule_id = c.id AND superseded = 0
			ORDER BY created_at DESC LIMIT 1),
		pc.project_id IS NOT NULL,
		CASE WHEN pc.project_id IS NOT NULL THEN
			(SELECT id FROM check_runs WHERE capsule_id = c.id AND state <> 'cancelled'
			 ORDER BY created_at DESC LIMIT 1) END,
		COALESCE(ctrl.epoch, 0), COALESCE(ctrl.auto_rework_stopped, 0),
		EXISTS(SELECT 1 FROM delivery_check_gates WHERE capsule_id = c.id),
		l.id, g.id,
		CASE WHEN c.state IN ('Creating', 'Preparing', 'Failed') THEN
			(SELECT capsule_id FROM capsule_startup WHERE capsule_id = c.id) END,
		CASE WHEN t.id IS NOT NULL THEN EXISTS(
			SELECT 1 FROM thread_links WHERE parent_thread_id = t.id AND owner_user_id = c.owner_user_id
		) ELSE 0 END,
		CASE WHEN c.lead_thread_id IS NOT NULL THEN EXISTS(
			SELECT 1 FROM threads lead JOIN capsules parent ON parent.id = lead.capsule_id
			WHERE lead.id = c.lead_thread_id AND parent.state <> 'Deleted'
				AND parent.project_id = c.project_id AND parent.owner_user_id = c.owner_user_id
				AND lead.id = (SELECT ` + boardPrimaryThread + ` FROM capsules c WHERE c.id = parent.id)
		) ELSE 0 END
	FROM capsules c
	LEFT JOIN threads t ON t.id = ` + boardPrimaryThread + `
	LEFT JOIN project_checks pc ON pc.project_id = c.project_id
	LEFT JOIN capsule_check_controls ctrl ON ctrl.capsule_id = c.id
	LEFT JOIN coordination_grants g ON g.root_thread_id = t.id AND g.project_id = c.project_id
	LEFT JOIN thread_links l ON l.id = c.link_id AND l.child_capsule_id = c.id
		AND l.owner_user_id = c.owner_user_id
	WHERE c.id IN (SELECT value FROM json_each(?))`

func (r *repository) BoardSummaries(ctx context.Context, ids []domain.CapsuleID) (map[domain.CapsuleID]*ports.BoardSummary, error) {
	summaries := make(map[domain.CapsuleID]*ports.BoardSummary, len(ids))
	if len(ids) == 0 {
		return summaries, nil
	}
	var threads, parents, runs, deliveries, watches, checks, links, grants, startups []string
	byThread := make(map[domain.ThreadID]*ports.BoardSummary)
	byGrant := make(map[domain.CoordinationGrantID]*ports.BoardSummary)
	keys, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := r.q.QueryContext(ctx, boardKeys, string(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id domain.CapsuleID
		var thread, run, delivery, watch, check, link, grant, startup sql.NullString
		s := &ports.BoardSummary{}
		if err := rows.Scan(&id, &thread, &run, &delivery, &watch, &s.HasProjectChecks, &check,
			&s.Control.Epoch, &s.Control.Stopped, &s.CheckGate, &link, &grant, &startup,
			&s.HasChildren, &s.LeadListed); err != nil {
			return nil, err
		}
		s.Control.CapsuleID = id
		summaries[id] = s
		if thread.Valid {
			threads = append(threads, thread.String)
		}
		if s.HasChildren {
			parents = append(parents, thread.String)
			byThread[domain.ThreadID(thread.String)] = s
		}
		if grant.Valid {
			grants = append(grants, grant.String)
			byGrant[domain.CoordinationGrantID(grant.String)] = s
		}
		if run.Valid {
			runs = append(runs, run.String)
		}
		if delivery.Valid {
			deliveries = append(deliveries, delivery.String)
		}
		if watch.Valid {
			watches = append(watches, watch.String)
		}
		if check.Valid {
			checks = append(checks, check.String)
		}
		if link.Valid {
			links = append(links, link.String)
		}
		if startup.Valid {
			startups = append(startups, startup.String)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	const byID = ` WHERE id IN (SELECT value FROM json_each(?))`
	const runSelect = `SELECT id, capsule_id, harness, state, exit_status, failure, event_cursor,
		created_at, started_at, finished_at, updated_at, resource_version FROM runs`
	if err := boardBatch(ctx, r, threads, threadSelect+byID, scanThread, func(t domain.Thread) {
		summaries[t.CapsuleID].Thread = &t
	}); err != nil {
		return nil, err
	}
	if err := boardBatch(ctx, r, runs, runSelect+byID, scanRun, func(run domain.Run) {
		summaries[run.CapsuleID].Run = &run
	}); err != nil {
		return nil, err
	}
	if err := boardBatch(ctx, r, deliveries, deliverySelect+byID, scanDelivery, func(d domain.Delivery) {
		summaries[d.CapsuleID].LatestDelivery = &d
	}); err != nil {
		return nil, err
	}
	if err := boardBatch(ctx, r, watches, remoteCISelect+byID, func(row scanner) (domain.RemoteCIWatch, error) {
		return scanRemoteCI(row)
	}, func(w domain.RemoteCIWatch) {
		summaries[w.CapsuleID].RemoteCI = &w
	}); err != nil {
		return nil, err
	}
	if err := boardBatch(ctx, r, checks, checkRunSelect+byID, func(row scanner) (domain.CheckRun, error) {
		return scanCheckRun(row)
	}, func(c domain.CheckRun) {
		summaries[c.CapsuleID].CheckRun = &c
	}); err != nil {
		return nil, err
	}
	if err := boardBatch(ctx, r, grants, workQueueSelect+` WHERE grant_id IN (SELECT value FROM json_each(?))`,
		scanWorkQueue, func(q domain.WorkQueue) { byGrant[q.GrantID].WorkQueue = &q }); err != nil {
		return nil, err
	}
	if err := boardBatch(ctx, r, startups, `
		SELECT capsule_id, phase, phases, current_bytes, total_bytes, updated_at
		FROM capsule_startup WHERE capsule_id IN (SELECT value FROM json_each(?))`,
		scanBoardStartup, func(p domain.StartupProgress) { summaries[p.CapsuleID].Startup = &p }); err != nil {
		return nil, err
	}
	if err := boardBatch(ctx, r, links, linkSelect+byID, scanLink, func(l domain.ThreadLink) {
		if s := summaries[l.ChildCapsuleID]; s != nil {
			s.Link = &l
		}
	}); err != nil {
		return nil, err
	}
	// Keep the same per-parent bound as ListThreadLinksByParent, including
	// children beyond this page. Check ownership through the parent Thread.
	err = boardBatch(ctx, r, parents, linkSelect+`
		WHERE id IN (
			SELECT ranked.id FROM (
				SELECT l.id, l.child_capsule_id, l.owner_user_id,
					row_number() OVER (PARTITION BY l.parent_thread_id ORDER BY l.created_at, l.id) AS n
				FROM thread_links l JOIN threads t ON t.id = l.parent_thread_id
				WHERE l.parent_thread_id IN (SELECT value FROM json_each(?))
					AND l.owner_user_id = t.owner_user_id
			) ranked JOIN capsules child ON child.id = ranked.child_capsule_id
			WHERE n <= 1000 AND child.owner_user_id = ranked.owner_user_id
				AND child.state NOT IN ('Deleting', 'Deleted') AND child.desired_state <> 'Deleted'
		)
		ORDER BY parent_thread_id, created_at, id`, scanLink, func(l domain.ThreadLink) {
		s := byThread[l.ParentThreadID]
		s.Children = append(s.Children, l)
	})
	return summaries, err
}

func scanBoardStartup(row scanner) (domain.StartupProgress, error) {
	var id domain.CapsuleID
	var phase domain.StartupPhase
	var phases, updated string
	var current, total int64
	if err := row.Scan(&id, &phase, &phases, &current, &total, &updated); err != nil {
		return domain.StartupProgress{}, err
	}
	at, err := parseTime(updated)
	if err != nil {
		return domain.StartupProgress{}, err
	}
	var parsed []domain.StartupPhase
	for name := range strings.SplitSeq(phases, ",") {
		parsed = append(parsed, domain.StartupPhase(name))
	}
	return domain.NewStartupProgress(id, phase, parsed, current, total, at)
}

// A single bound JSON array keeps statement size independent of page size.
func boardBatch[T any](ctx context.Context, r *repository, ids []string, query string, scan func(scanner) (T, error), add func(T)) error {
	if len(ids) == 0 {
		return nil
	}
	keys, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := r.q.QueryContext(ctx, query, string(keys))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return err
		}
		add(item)
	}
	return rows.Err()
}
