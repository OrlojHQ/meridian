package docker

import (
	"context"
	"errors"
	"fmt"

	"github.com/OrlojHQ/meridian/internal/antigravityauth"
	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// Harness sign-in in a sign-in Capsule (ADR 0062).

func (p *Provider) StartHarnessSignIn(ctx context.Context, resourceID, harness string) (string, error) {
	var start capsuleproto.HarnessSignInStart
	err := p.callRuntime(ctx, resourceID, false, func(supervisor *capsuleproto.Client) error {
		var callErr error
		start, callErr = supervisor.StartHarnessSignIn(ctx, harness)
		return callErr
	})
	if err != nil {
		return "", wrapSignInError(err)
	}
	return start.AuthorizationURL, nil
}

func (p *Provider) FinishHarnessSignIn(ctx context.Context, resourceID, code string) ([]antigravityauth.File, error) {
	var result capsuleproto.HarnessSignInResult
	err := p.callRuntime(ctx, resourceID, false, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.FinishHarnessSignIn(ctx, code)
		return callErr
	})
	if err != nil {
		return nil, wrapSignInError(err)
	}
	return result.Files, nil
}

func (p *Provider) CancelHarnessSignIn(ctx context.Context, resourceID string) error {
	return p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		return supervisor.CancelHarnessSignIn(ctx)
	})
}

func wrapSignInError(err error) error {
	var protocolError *capsuleproto.Error
	if errors.As(err, &protocolError) && protocolError.Code == "sign_in_rejected" {
		return fmt.Errorf("%w: %w", ports.ErrHarnessSignInRejected, err)
	}
	return err
}

var _ ports.HarnessSignInRuntime = (*Provider)(nil)
