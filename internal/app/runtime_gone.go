package app

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// runtimeRecreatedData is the payload of a capsule.runtime_recreated event:
// the provider resource that Start fresh replaced (ADR 0075).
type runtimeRecreatedData struct {
	PreviousResourceID string `json:"previousResourceId,omitempty"`
}

// removeReplacedRuntime deletes what is left of the runtime a Start fresh
// replaced, before the reconciler creates the new one. A provider can keep
// parts of a runtime after the runtime itself is gone: a Docker Capsule's
// named workspace and home volumes outlive its container, and a new
// container for the same Capsule would mount them again. Delete is
// idempotent, so a create that fails and is retried deletes again harmlessly.
// Nothing is deleted once the new runtime exists: capsule.preparing marks it.
func (r *Reconciler) removeReplacedRuntime(ctx context.Context, capsule domain.Capsule) error {
	if capsule.ProviderResourceID != "" {
		return nil
	}
	var events []domain.Event
	if err := r.store.View(ctx, func(reader ports.Reader) error {
		var err error
		events, err = reader.ListEvents(ctx, "capsule", string(capsule.ID))
		return err
	}); err != nil {
		return err
	}
	for index := len(events) - 1; index >= 0; index-- {
		switch events[index].Type {
		case "capsule.preparing":
			return nil
		case runtimeRecreatedEvent:
			var data runtimeRecreatedData
			if len(events[index].Data) > 0 {
				if err := json.Unmarshal(events[index].Data, &data); err != nil {
					return err
				}
			}
			if data.PreviousResourceID == "" {
				return nil
			}
			err := r.provider.Delete(ctx, data.PreviousResourceID)
			if errors.Is(err, domain.ErrNotFound) {
				return nil
			}
			return err
		}
	}
	return nil
}
