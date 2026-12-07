package app

import (
	"context"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

func (r *scopedReader) GetMCPServer(ctx context.Context, id domain.MCPServerID) (domain.MCPServer, error) {
	item, err := r.inner.GetMCPServer(ctx, id)
	if err != nil {
		return domain.MCPServer{}, err
	}
	if err := r.owned("mcp_server", string(id), item.OwnerUserID); err != nil {
		return domain.MCPServer{}, err
	}
	return item, nil
}

func (r *scopedReader) GetMCPServerByName(ctx context.Context, owner domain.UserID, name string) (domain.MCPServer, error) {
	if err := r.keyOwner(owner); err != nil {
		return domain.MCPServer{}, domain.ErrNotFound
	}
	return r.inner.GetMCPServerByName(ctx, owner, name)
}

func (r *scopedReader) ListMCPServers(ctx context.Context, owner domain.UserID) ([]domain.MCPServer, error) {
	if owner == "" {
		if !r.scope.all {
			return nil, nil
		}
		return r.inner.ListMCPServers(ctx, "")
	}
	if err := r.keyOwner(owner); err != nil {
		return nil, nil
	}
	return r.inner.ListMCPServers(ctx, owner)
}

func (r *scopedReader) ListProjectMCPServers(ctx context.Context, id domain.ProjectID) ([]domain.ProjectMCPServer, error) {
	if err := r.project(ctx, id); err != nil {
		return nil, err
	}
	return r.inner.ListProjectMCPServers(ctx, id)
}

func (r *scopedReader) ListOwnerProjectMCPServers(ctx context.Context, owner domain.UserID) ([]domain.ProjectMCPServer, error) {
	if owner == "" {
		if !r.scope.all {
			return nil, nil
		}
		return r.inner.ListOwnerProjectMCPServers(ctx, "")
	}
	if err := r.keyOwner(owner); err != nil {
		return nil, nil
	}
	return r.inner.ListOwnerProjectMCPServers(ctx, owner)
}

func (r *scopedReader) ListCapsuleMCPServers(ctx context.Context, id domain.CapsuleID) ([]domain.CapsuleMCPServer, error) {
	if err := r.capsule(ctx, id); err != nil {
		return nil, err
	}
	return r.inner.ListCapsuleMCPServers(ctx, id)
}

func (t *scopedTx) InsertMCPServer(ctx context.Context, item domain.MCPServer) error {
	if err := t.scope.check(item.OwnerUserID); err != nil {
		return err
	}
	return t.tx.InsertMCPServer(ctx, item)
}

func (t *scopedTx) UpdateMCPServer(ctx context.Context, item domain.MCPServer, expected domain.ResourceVersion) error {
	if err := t.scope.check(item.OwnerUserID); err != nil {
		return err
	}
	if _, err := t.GetMCPServer(ctx, item.ID); err != nil {
		return err
	}
	return t.tx.UpdateMCPServer(ctx, item, expected)
}

func (t *scopedTx) DeleteMCPServer(ctx context.Context, id domain.MCPServerID, expected domain.ResourceVersion) error {
	if _, err := t.GetMCPServer(ctx, id); err != nil {
		return err
	}
	return t.tx.DeleteMCPServer(ctx, id, expected)
}

func (t *scopedTx) ReplaceProjectMCPServers(ctx context.Context, id domain.ProjectID, items []domain.ProjectMCPServer) error {
	if err := t.project(ctx, id); err != nil {
		return err
	}
	for _, item := range items {
		server, err := t.GetMCPServer(ctx, item.MCPServerID)
		if err != nil {
			return err
		}
		if err := t.scope.check(server.OwnerUserID); err != nil {
			return err
		}
	}
	return t.tx.ReplaceProjectMCPServers(ctx, id, items)
}

func (t *scopedTx) InsertCapsuleMCPServers(ctx context.Context, items []domain.CapsuleMCPServer) error {
	for _, item := range items {
		if err := t.capsule(ctx, item.CapsuleID); err != nil {
			return err
		}
		if _, err := t.GetMCPServer(ctx, item.MCPServerID); err != nil {
			return err
		}
	}
	return t.tx.InsertCapsuleMCPServers(ctx, items)
}

// Keep ports imported if the compiler needs the method set to match.
var _ ports.Reader = (*scopedReader)(nil)
