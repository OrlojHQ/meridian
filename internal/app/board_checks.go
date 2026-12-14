package app

import (
	"context"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// Keep the existing checks/CI derivation in summaryIn. Its Capsule lookups
// come from the page, and because Capsules are contiguous by Project we only
// need to retain one Project and its configuration (including a missing one).
type boardChecksReader struct {
	ports.Reader
	summaries map[domain.CapsuleID]*ports.BoardSummary
	project   domain.Project
	configID  domain.ProjectID
	config    domain.ProjectChecks
	configErr error
}

func (r *boardChecksReader) GetProject(ctx context.Context, id domain.ProjectID) (domain.Project, error) {
	if id != r.project.ID {
		project, err := r.Reader.GetProject(ctx, id)
		if err != nil {
			return domain.Project{}, err
		}
		r.project = project
	}
	return r.project, nil
}

func (r *boardChecksReader) GetProjectChecks(ctx context.Context, id domain.ProjectID) (domain.ProjectChecks, error) {
	if id != r.configID {
		r.configID = id
		r.config, r.configErr = r.Reader.GetProjectChecks(ctx, id)
	}
	return r.config, r.configErr
}

func (r *boardChecksReader) LatestRemoteCI(_ context.Context, id domain.CapsuleID) (domain.RemoteCIWatch, error) {
	if row := r.summaries[id]; row != nil && row.RemoteCI != nil {
		return *row.RemoteCI, nil
	}
	return domain.RemoteCIWatch{}, domain.ErrNotFound
}

func (r *boardChecksReader) LatestCheckRun(_ context.Context, id domain.CapsuleID) (domain.CheckRun, error) {
	if row := r.summaries[id]; row != nil && row.CheckRun != nil {
		return *row.CheckRun, nil
	}
	return domain.CheckRun{}, domain.ErrNotFound
}

func (r *boardChecksReader) GetCheckControl(_ context.Context, id domain.CapsuleID) (domain.CheckControl, error) {
	if row := r.summaries[id]; row != nil {
		return row.Control, nil
	}
	return domain.CheckControl{}, domain.ErrNotFound
}

func (r *boardChecksReader) CapsuleHasCheckGate(_ context.Context, id domain.CapsuleID) (bool, error) {
	if row := r.summaries[id]; row != nil {
		return row.CheckGate, nil
	}
	return false, domain.ErrNotFound
}
