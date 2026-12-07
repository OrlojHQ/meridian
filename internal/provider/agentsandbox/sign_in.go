package agentsandbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/OrlojHQ/meridian/internal/antigravityauth"
	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// Harness sign-in in a sign-in Capsule (ADR 0062).

// signInExchange covers agy's code exchange, which capsuled bounds at two
// minutes.
const signInExchange = 150 * time.Second

func (p *Provider) StartHarnessSignIn(ctx context.Context, resourceID, harness string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout+time.Minute)
	defer cancel()
	var start capsuleproto.HarnessSignInStart
	err := p.callRuntime(ctx, resourceID, false, func(client *capsuleproto.Client) error {
		var callErr error
		start, callErr = client.StartHarnessSignIn(ctx, harness)
		return callErr
	})
	if err != nil {
		return "", wrapSignInError(err)
	}
	return start.AuthorizationURL, nil
}

func (p *Provider) FinishHarnessSignIn(ctx context.Context, resourceID, code string) ([]antigravityauth.File, error) {
	ctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout+signInExchange)
	defer cancel()
	var result capsuleproto.HarnessSignInResult
	err := p.callRuntime(ctx, resourceID, false, func(client *capsuleproto.Client) error {
		var callErr error
		result, callErr = client.FinishHarnessSignIn(ctx, code)
		return callErr
	})
	if err != nil {
		return nil, wrapSignInError(err)
	}
	return result.Files, nil
}

func (p *Provider) CancelHarnessSignIn(ctx context.Context, resourceID string) error {
	ctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	return p.callRuntime(ctx, resourceID, true, func(client *capsuleproto.Client) error {
		return client.CancelHarnessSignIn(ctx)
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
