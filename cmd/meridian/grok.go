package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/OrlojHQ/meridian/pkg/client"
)

var grokPollInterval = 2 * time.Second

// connectGrok runs Sign in with Grok via RFC 8628 device-code OAuth2 (ADR 0072).
// The daemon holds the device_code and polls auth.x.ai; this command prints the
// verification link and user code and waits for the daemon to finish.
func connectGrok(ctx context.Context, config *cliConfig, api *client.Client, connectionID string) error {
	request := &client.GrokSignInRequest{
		Surface: client.NewOptGrokSignInRequestSurface(client.GrokSignInRequestSurfaceCli),
	}
	if connectionID != "" {
		request.ConnectionId = client.NewOptString(connectionID)
	}
	signIn, err := api.StartGrokSignIn(ctx, request)
	if err != nil {
		return apiCallError(err)
	}
	link := signIn.VerificationUri
	if complete, ok := signIn.VerificationUriComplete.Get(); ok && complete != "" {
		link = complete
	}
	_, _ = fmt.Fprintf(config.stdout, "Open this page in a browser and approve Meridian:\n\n  %s\n\nConfirmation code: %s\n\nWaiting for Grok sign-in…\n", link, signIn.UserCode)

	interval := grokPollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	for {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = api.CancelGrokSignIn(cancelCtx, client.CancelGrokSignInParams{SignInId: signIn.ID})
			cancel()
			return ctx.Err()
		case <-timer.C:
		}
		status, err := api.GetGrokSignIn(ctx, client.GetGrokSignInParams{SignInId: signIn.ID})
		if err != nil {
			return apiCallError(err)
		}
		switch status.State {
		case client.GrokSignInStatePending:
			continue
		case client.GrokSignInStateFailed:
			return errors.New(status.Failure.Or("Grok sign-in did not complete"))
		case client.GrokSignInStateCompleted:
			return writeJSON(config.stdout, status)
		}
	}
}
