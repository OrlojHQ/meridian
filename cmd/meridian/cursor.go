package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/OrlojHQ/meridian/pkg/client"
)

var cursorPollInterval = 2 * time.Second

// connectCursor runs standalone Sign in with Cursor via PKCE browser polling
// (ADR 0073). The daemon holds the PKCE verifier and polls api2.cursor.sh;
// this command prints the standalone Cursor login link and waits until done.
func connectCursor(ctx context.Context, config *cliConfig, api *client.Client, connectionID string) error {
	request := &client.CursorSignInRequest{}
	if connectionID != "" {
		request.ConnectionId = client.NewOptString(connectionID)
	}
	signIn, err := api.StartCursorSignIn(ctx, request)
	if err != nil {
		return apiCallError(err)
	}
	_, _ = fmt.Fprintf(config.stdout, "Open this page in a browser and sign in with your Cursor account:\n\n  %s\n\nYour standalone Cursor account stays separate and is not unified with xAI/Grok.\nWaiting for Cursor sign-in…\n", signIn.AuthorizationUrl)

	interval := cursorPollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	for {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = api.CancelCursorSignIn(cancelCtx, client.CancelCursorSignInParams{SignInId: signIn.ID})
			cancel()
			return ctx.Err()
		case <-timer.C:
		}
		status, err := api.GetCursorSignIn(ctx, client.GetCursorSignInParams{SignInId: signIn.ID})
		if err != nil {
			return apiCallError(err)
		}
		switch status.State {
		case client.CursorSignInStatePending:
			continue
		case client.CursorSignInStateFailed:
			return errors.New(status.Failure.Or("Cursor sign-in did not complete"))
		case client.CursorSignInStateCompleted:
			return writeJSON(config.stdout, status)
		}
	}
}
