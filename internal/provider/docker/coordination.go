package docker

import (
	"context"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/coordproto"
)

func (p *Provider) ConfigureCoordination(
	ctx context.Context, resourceID string, config coordproto.Config,
) error {
	return p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		return supervisor.ConfigureCoordination(ctx, config)
	})
}

func (p *Provider) PollCoordination(
	ctx context.Context, resourceID string, after, consumedGeneration uint64, wait time.Duration,
) (coordproto.Poll, error) {
	var poll coordproto.Poll
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		poll, callErr = supervisor.PollCoordination(ctx, after, consumedGeneration, wait)
		return callErr
	})
	return poll, err
}

func (p *Provider) ReplyCoordination(
	ctx context.Context, resourceID string, replies []coordproto.Reply,
) error {
	return p.callRuntime(ctx, resourceID, false, func(supervisor *capsuleproto.Client) error {
		return supervisor.ReplyCoordination(ctx, replies)
	})
}

func (p *Provider) NotifyCoordination(
	ctx context.Context, resourceID string, notification coordproto.Notification,
) error {
	return p.callRuntime(ctx, resourceID, false, func(supervisor *capsuleproto.Client) error {
		return supervisor.NotifyCoordination(ctx, notification)
	})
}
