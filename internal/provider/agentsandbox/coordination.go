package agentsandbox

import (
	"context"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/coordproto"
)

func (p *Provider) ConfigureCoordination(
	ctx context.Context, resourceID string, config coordproto.Config,
) error {
	ctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	return p.callRuntime(ctx, resourceID, true, func(client *capsuleproto.Client) error {
		return client.ConfigureCoordination(ctx, config)
	})
}

func (p *Provider) PollCoordination(
	ctx context.Context, resourceID string, after, consumedGeneration uint64, wait time.Duration,
) (coordproto.Poll, error) {
	ctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout+wait)
	defer cancel()
	var poll coordproto.Poll
	err := p.callRuntime(ctx, resourceID, true, func(client *capsuleproto.Client) error {
		var callErr error
		poll, callErr = client.PollCoordination(ctx, after, consumedGeneration, wait)
		return callErr
	})
	return poll, err
}

func (p *Provider) ReplyCoordination(
	ctx context.Context, resourceID string, replies []coordproto.Reply,
) error {
	ctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	return p.callRuntime(ctx, resourceID, false, func(client *capsuleproto.Client) error {
		return client.ReplyCoordination(ctx, replies)
	})
}

func (p *Provider) NotifyCoordination(
	ctx context.Context, resourceID string, notification coordproto.Notification,
) error {
	ctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	return p.callRuntime(ctx, resourceID, false, func(client *capsuleproto.Client) error {
		return client.NotifyCoordination(ctx, notification)
	})
}
