package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/harnesssetup"
	"github.com/OrlojHQ/meridian/internal/ports"
	"log"
	"strings"
	"time"
)

type setupReplay struct {
	Hash  string
	Setup domain.HarnessSetup
}

func setupFingerprint(value any) string {
	raw, _ := json.Marshal(value)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type SetupImport struct {
	ID                      string                 `json:"id,omitempty"`
	Name                    string                 `json:"name"`
	Bundle                  harnesssetup.Bundle    `json:"bundle"`
	Default                 bool                   `json:"default"`
	ExpectedResourceVersion domain.ResourceVersion `json:"expectedResourceVersion"`
}
type SetupMutation struct {
	Name                    string                 `json:"name,omitempty"`
	Revision                string                 `json:"revision,omitempty"`
	Default                 *bool                  `json:"default,omitempty"`
	Deleted                 bool                   `json:"deleted,omitempty"`
	ExpectedResourceVersion domain.ResourceVersion `json:"expectedResourceVersion"`
}

func (s *Service) ListHarnessSetups(ctx context.Context) ([]domain.HarnessSetup, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	var items []domain.HarnessSetup
	err := s.store.View(ctx, func(r ports.Reader) error { var err error; items, err = r.ListHarnessSetups(ctx); return err })
	return items, err
}
func findSetup(items []domain.HarnessSetup, id string) (domain.HarnessSetup, error) {
	for _, item := range items {
		if item.ID == id {
			return item, nil
		}
	}
	return domain.HarnessSetup{}, domain.ErrNotFound
}
func (s *Service) ImportHarnessSetup(ctx context.Context, input SetupImport, key string) (domain.HarnessSetup, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.HarnessSetup{}, err
	}
	if s.secretKey == nil {
		return domain.HarnessSetup{}, domain.ErrUnsupported
	}
	if err := input.Bundle.Validate(); err != nil {
		return domain.HarnessSetup{}, fmt.Errorf("%w: %s", domain.ErrInvalid, err)
	}
	name, err := requireName(input.Name)
	if err != nil {
		return domain.HarnessSetup{}, err
	}
	if err := requireIdempotency(key); err != nil {
		return domain.HarnessSetup{}, err
	}
	fingerprint := setupFingerprint(input)
	input.Name = name
	var result domain.HarnessSetup
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		scope := "setup:import"
		if replay, ok, err := getReplay[setupReplay](ctx, tx, scope, key); err != nil {
			return err
		} else if ok {
			if replay.Hash != fingerprint {
				return domain.ErrConflict
			}
			result = replay.Setup
			return nil
		}
		items, err := tx.ListHarnessSetups(ctx)
		if err != nil {
			return err
		}
		now := s.clock.Now().UTC()
		if result, err = s.saveSetupRevision(ctx, tx, items, input, now); err != nil {
			return err
		}
		return putReplay(ctx, tx, scope, key, setupReplay{Hash: fingerprint, Setup: result}, now)
	})
	return result, err
}

// saveSetupRevision saves input as a new revision of a new or existing setup
// inside tx. items is the caller's setups as listed in tx. It is shared by a
// single-harness import and a profile import (ADR 0049).
func (s *Service) saveSetupRevision(ctx context.Context, tx ports.Transaction, items []domain.HarnessSetup, input SetupImport, now time.Time) (domain.HarnessSetup, error) {
	var result domain.HarnessSetup
	var err error
	if input.ID == "" {
		if input.ExpectedResourceVersion != 0 {
			return domain.HarnessSetup{}, domain.ErrConflict
		}
		if len(items) >= 128 {
			return domain.HarnessSetup{}, fmt.Errorf("%w: setup limit reached", domain.ErrInvalid)
		}
		owner, err := ownerOf(ctx)
		if err != nil {
			return domain.HarnessSetup{}, err
		}
		result = domain.HarnessSetup{OwnerUserID: owner, ID: s.ids.NewID(), Harness: input.Bundle.Harness, CreatedAt: now, ResourceVersion: 1}
	} else {
		result, err = findSetup(items, input.ID)
		if err != nil {
			return domain.HarnessSetup{}, err
		}
		if result.Deleted || result.Harness != input.Bundle.Harness || result.ResourceVersion != input.ExpectedResourceVersion {
			return domain.HarnessSetup{}, domain.ErrConflict
		}
		result.ResourceVersion++
	}
	result.Name = input.Name
	result.Default = input.Default
	result.Revision = s.ids.NewID()
	if result.Default {
		for _, item := range items {
			if item.Harness == result.Harness && item.Default && item.ID != result.ID {
				item.Default = false
				item.ResourceVersion++
				if err := tx.PutHarnessSetup(ctx, item); err != nil {
					return domain.HarnessSetup{}, err
				}
			}
		}
	}
	raw, err := json.Marshal(input.Bundle)
	if err != nil {
		return domain.HarnessSetup{}, err
	}
	defer wipe(raw)
	revision := domain.HarnessSetupRevision{OwnerUserID: result.OwnerUserID, ID: result.Revision, SetupID: result.ID, Digest: input.Bundle.Digest(), KeyID: s.secretKey.ID, CreatedAt: now, Files: []string{}}
	for _, f := range input.Bundle.Files {
		revision.Files = append(revision.Files, f.Path)
	}
	revision.Nonce, revision.Ciphertext, err = s.secretKey.SealSetup(setupEnvelopeID(revision), raw)
	if err != nil {
		return domain.HarnessSetup{}, err
	}
	if err := tx.PutHarnessSetup(ctx, result); err != nil {
		return domain.HarnessSetup{}, err
	}
	if err := tx.InsertHarnessSetupRevision(ctx, revision); err != nil {
		return domain.HarnessSetup{}, err
	}
	if err := s.appendEvent(ctx, tx, "harness_setup", result.ID, "harness_setup.imported", result.ResourceVersion, nil); err != nil {
		return domain.HarnessSetup{}, err
	}
	return result, nil
}
func (s *Service) MutateHarnessSetup(ctx context.Context, id string, input SetupMutation, key string) (domain.HarnessSetup, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.HarnessSetup{}, err
	}
	if err := requireIdempotency(key); err != nil {
		return domain.HarnessSetup{}, err
	}
	var result domain.HarnessSetup
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		fingerprint := setupFingerprint(input)
		scope := "setup:mutate:" + id
		if replay, ok, err := getReplay[setupReplay](ctx, tx, scope, key); err != nil {
			return err
		} else if ok {
			if replay.Hash != fingerprint {
				return domain.ErrConflict
			}
			result = replay.Setup
			return nil
		}
		items, err := tx.ListHarnessSetups(ctx)
		if err != nil {
			return err
		}
		result, err = findSetup(items, id)
		if err != nil {
			return err
		}
		if result.Deleted || result.ResourceVersion != input.ExpectedResourceVersion {
			return domain.ErrConflict
		}
		if input.Name != "" {
			result.Name, err = requireName(input.Name)
			if err != nil {
				return err
			}
		}
		if input.Revision != "" {
			rev, err := tx.GetHarnessSetupRevision(ctx, input.Revision)
			if err != nil {
				return err
			}
			if rev.SetupID != id {
				return domain.ErrInvalid
			}
			result.Revision = rev.ID
		}
		if input.Default != nil {
			result.Default = *input.Default
		}
		result.Deleted = input.Deleted
		if result.Deleted {
			result.Default = false
		}
		if result.Default {
			for _, item := range items {
				if item.ID != id && item.Harness == result.Harness && item.Default {
					item.Default = false
					item.ResourceVersion++
					if err := tx.PutHarnessSetup(ctx, item); err != nil {
						return err
					}
				}
			}
		}
		result.ResourceVersion++
		if err := tx.PutHarnessSetup(ctx, result); err != nil {
			return err
		}
		if result.Deleted {
			if err := tx.CollectDeletedHarnessSetups(ctx); err != nil {
				return err
			}
		}
		if err := s.appendEvent(ctx, tx, "harness_setup", id, "harness_setup.updated", result.ResourceVersion, nil); err != nil {
			return err
		}
		return putReplay(ctx, tx, scope, key, setupReplay{Hash: fingerprint, Setup: result}, s.clock.Now().UTC())
	})
	return result, err
}
func (s *Service) HarnessSetupRevisions(ctx context.Context, id string) ([]domain.HarnessSetupRevision, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	var items []domain.HarnessSetupRevision
	err := s.store.View(ctx, func(r ports.Reader) error {
		all, err := r.ListHarnessSetups(ctx)
		if err != nil {
			return err
		}
		if _, err := findSetup(all, id); err != nil {
			return err
		}
		items, err = r.ListHarnessSetupRevisions(ctx, id)
		return err
	})
	return items, err
}

// PinnedHarnessSetups returns the revisions pinned to each Capsule.
// A Capsule that started clean is absent from the map. Names follow renames;
// the revision and its save time do not.
func (s *Service) PinnedHarnessSetups(ctx context.Context, ids []domain.CapsuleID) (map[domain.CapsuleID][]domain.PinnedHarnessSetup, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	result := map[domain.CapsuleID][]domain.PinnedHarnessSetup{}
	if len(ids) == 0 {
		return result, nil
	}
	err := s.store.View(ctx, func(r ports.Reader) error {
		var err error
		result, err = r.ListPinnedHarnessSetups(ctx, ids)
		return err
	})
	return result, err
}

// pinHarnessSetups snapshots the owner's profile inside Capsule creation's
// transaction: one setup revision per harness and the git identity (ADR
// 0049). The sentinel "clean" opts out of both. An explicit setup applies
// only to its harness.
func (s *Service) pinHarnessSetups(ctx context.Context, tx ports.Transaction, id domain.CapsuleID, selection string) error {
	if selection == "clean" {
		return nil
	}
	items, err := tx.ListHarnessSetups(ctx)
	if err != nil {
		return err
	}
	capsule, err := tx.GetCapsule(ctx, id)
	if err != nil {
		return err
	}
	if err := pinProfileIdentity(ctx, tx, capsule, s.clock.Now().UTC()); err != nil {
		return err
	}
	if selection != "" {
		item, err := findSetup(items, selection)
		if err != nil {
			return err
		}
		if item.Deleted {
			return domain.ErrNotFound
		}
		if capsule.LauncherHarness != "" && capsule.LauncherHarness != item.Harness {
			return domain.ErrInvalid
		}
		return tx.PinHarnessSetup(ctx, id, item.Harness, item.Revision)
	}
	overrides, err := tx.ProjectHarnessSetups(ctx, capsule.ProjectID)
	if err != nil {
		return err
	}
	selected, err := resolveHarnessSetups(items, overrides)
	if err != nil {
		return err
	}
	for harness, item := range selected {
		if err := tx.PinHarnessSetup(ctx, id, harness, item.Revision); err != nil {
			return err
		}
	}
	return nil
}

// resolveHarnessSetups is what a new Capsule in a Project pins: the Project
// override for a harness if it has one, otherwise the owner's default.
func resolveHarnessSetups(items []domain.HarnessSetup, overrides map[string]string) (map[string]domain.HarnessSetup, error) {
	selected := map[string]domain.HarnessSetup{}
	for _, item := range items {
		if item.Default && !item.Deleted {
			selected[item.Harness] = item
		}
	}
	for harness, setup := range overrides {
		delete(selected, harness)
		if setup == "clean" {
			continue
		}
		item, err := findSetup(items, setup)
		if err != nil {
			return nil, err
		}
		if item.Deleted {
			return nil, fmt.Errorf("%w: project setup was deleted; select a replacement", domain.ErrConflict)
		}
		selected[harness] = item
	}
	return selected, nil
}
func (s *Service) runtimeHarnessSetup(ctx context.Context, id domain.CapsuleID, harness string) (*harnesssetup.RuntimeSetup, error) {
	// Structured adapters may use a suffix but must identify a supported pack.
	harness = strings.TrimSuffix(harness, "-structured")
	var result *harnesssetup.RuntimeSetup
	err := s.store.View(ctx, func(r ports.Reader) error {
		revision, err := r.GetPinnedHarnessSetup(ctx, id, harness)
		if err != nil || revision == "" {
			return err
		}
		bundle, err := s.openHarnessBundle(ctx, r, revision)
		if err != nil {
			return err
		}
		result = &harnesssetup.RuntimeSetup{Revision: revision, Bundle: bundle}
		capsule, err := r.GetCapsule(ctx, id)
		if err != nil {
			return err
		}
		project, err := r.GetProject(ctx, capsule.ProjectID)
		if err != nil {
			return err
		}
		result.LazyNpx = project.LazyNpxMCP
		if harness == "opencode" {
			if err := s.overlayCurrentOpenCodeCatalog(ctx, r, capsule, result); err != nil {
				return err
			}
		}
		return result.Bundle.Validate()
	})
	return result, err
}

// overlayCurrentOpenCodeCatalog replaces provider entries in the pinned
// OpenCode config with the current revision of the setup this Capsule pinned,
// or the Project's OpenCode setup when that one is gone. The revision id
// stays the pin, so the Capsule home and its session files do not move. MCP
// servers, agents, and other pinned keys stay. A catalog that the pinned
// bundle cannot accept is left off and the pinned files are kept.
func (s *Service) overlayCurrentOpenCodeCatalog(ctx context.Context, r ports.Reader, capsule domain.Capsule, setup *harnesssetup.RuntimeSetup) error {
	if s.secretKey == nil || setup == nil {
		return nil
	}
	items, err := r.ListHarnessSetups(ctx)
	if err != nil {
		return err
	}
	owned := make([]domain.HarnessSetup, 0, len(items))
	for _, item := range items {
		if item.OwnerUserID == capsule.OwnerUserID {
			owned = append(owned, item)
		}
	}
	overrides, err := r.ProjectHarnessSetups(ctx, capsule.ProjectID)
	if err != nil {
		return err
	}
	pinnedSetupID := ""
	if rev, err := r.GetHarnessSetupRevision(ctx, setup.Revision); err == nil {
		pinnedSetupID = rev.SetupID
	} else if !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	current, ok := selectOpenCodeCatalogSetup(owned, overrides, pinnedSetupID)
	if !ok || current.Revision == "" || current.Revision == setup.Revision {
		return nil
	}
	bundle, err := s.openHarnessBundle(ctx, r, current.Revision)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	pinned := setup.Bundle.Files
	setup.Bundle.Files = harnesssetup.OverlayOpenCodeProviderCatalog(pinned, bundle.Files)
	if err := setup.Bundle.Validate(); err != nil {
		setup.Bundle.Files = pinned
		log.Printf("WARNING: OpenCode provider catalog for Capsule %s was not applied (%v); keeping the pinned setup", capsule.ID, err)
		return nil
	}
	return nil
}

// selectOpenCodeCatalogSetup chooses whose provider entries to render.
// The setup that owns the pinned revision wins while it still exists.
// Otherwise only the Project's OpenCode override, or the owner's default
// OpenCode setup, is used. A deleted or missing OpenCode setup, and every
// other harness, is ignored so the pinned catalog stays.
func selectOpenCodeCatalogSetup(items []domain.HarnessSetup, overrides map[string]string, pinnedSetupID string) (domain.HarnessSetup, bool) {
	if pinnedSetupID != "" {
		if item, err := findSetup(items, pinnedSetupID); err == nil && !item.Deleted && item.Harness == "opencode" {
			return item, true
		}
	}
	if override, ok := overrides["opencode"]; ok {
		if override == "" || override == "clean" {
			return domain.HarnessSetup{}, false
		}
		item, err := findSetup(items, override)
		if err != nil || item.Deleted || item.Harness != "opencode" {
			return domain.HarnessSetup{}, false
		}
		return item, true
	}
	for _, item := range items {
		if item.Harness == "opencode" && item.Default && !item.Deleted {
			return item, true
		}
	}
	return domain.HarnessSetup{}, false
}

func (s *Service) openHarnessBundle(ctx context.Context, r ports.Reader, revision string) (harnesssetup.Bundle, error) {
	item, err := r.GetHarnessSetupRevision(ctx, revision)
	if err != nil {
		return harnesssetup.Bundle{}, err
	}
	raw, err := s.secretKey.OpenSetup(setupEnvelopeID(item), item.KeyID, item.Nonce, item.Ciphertext)
	if err != nil {
		return harnesssetup.Bundle{}, err
	}
	defer wipe(raw)
	var bundle harnesssetup.Bundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return harnesssetup.Bundle{}, domain.ErrCorrupt
	}
	if bundle.Digest() != item.Digest {
		return harnesssetup.Bundle{}, domain.ErrCorrupt
	}
	if err := bundle.Validate(); err != nil {
		return harnesssetup.Bundle{}, err
	}
	return bundle, nil
}

func (s *Service) ProjectHarnessSetups(ctx context.Context, id domain.ProjectID) (map[string]string, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	var result map[string]string
	err := s.store.View(ctx, func(r ports.Reader) error {
		if _, err := r.GetProject(ctx, id); err != nil {
			return err
		}
		var err error
		result, err = r.ProjectHarnessSetups(ctx, id)
		return err
	})
	return result, err
}
func (s *Service) SetProjectHarnessSetup(ctx context.Context, id domain.ProjectID, harness, setup string) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	if !harnesssetup.Supported(harness) {
		return domain.ErrInvalid
	}
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		project, err := tx.GetProject(ctx, id)
		if err != nil {
			return err
		}
		if err := projectAcceptsWork(project); err != nil {
			return err
		}
		if setup != "" && setup != "clean" {
			items, err := tx.ListHarnessSetups(ctx)
			if err != nil {
				return err
			}
			item, err := findSetup(items, setup)
			if err != nil {
				return err
			}
			if item.Deleted || item.Harness != harness {
				return domain.ErrInvalid
			}
		}
		return tx.SetProjectHarnessSetup(ctx, id, harness, setup)
	})
}

// HarnessSetupContents returns one consistent setup version for explicit editing.
func (s *Service) HarnessSetupContents(ctx context.Context, id string) (SetupImport, error) {
	if err := requirePrincipal(ctx); err != nil {
		return SetupImport{}, err
	}
	var result SetupImport
	if s.secretKey == nil {
		return result, domain.ErrUnsupported
	}
	err := s.store.View(ctx, func(r ports.Reader) error {
		items, err := r.ListHarnessSetups(ctx)
		if err != nil {
			return err
		}
		setup, err := findSetup(items, id)
		if err != nil {
			return err
		}
		if setup.Deleted {
			return domain.ErrNotFound
		}
		revision, err := r.GetHarnessSetupRevision(ctx, setup.Revision)
		if err != nil {
			return err
		}
		if revision.SetupID != id {
			return domain.ErrCorrupt
		}
		raw, err := s.secretKey.OpenSetup(setupEnvelopeID(revision), revision.KeyID, revision.Nonce, revision.Ciphertext)
		if err != nil {
			return err
		}
		defer wipe(raw)
		result = SetupImport{ID: setup.ID, Name: setup.Name, Default: setup.Default, ExpectedResourceVersion: setup.ResourceVersion}
		if err := json.Unmarshal(raw, &result.Bundle); err != nil {
			return domain.ErrCorrupt
		}
		if result.Bundle.Digest() != revision.Digest || result.Bundle.Harness != setup.Harness {
			return domain.ErrCorrupt
		}
		return result.Bundle.Validate()
	})
	return result, err
}

// setupEnvelopeID binds a revision to its owner as well as its immutable id.
func setupEnvelopeID(revision domain.HarnessSetupRevision) string {
	return "owner:" + string(revision.OwnerUserID) + ":" + revision.ID
}
