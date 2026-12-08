package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

func TestProjectAndCapsuleServicesStore(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "meridian.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	project := domain.Project{
		ID: "proj-1", OwnerUserID: domain.BootstrapOwnerID, Name: "demo",
		State: domain.ProjectActive, ResourceVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	capsule := domain.Capsule{
		ID: "cap-1", ProjectID: project.ID, OwnerUserID: domain.BootstrapOwnerID,
		Name: "cap", State: domain.CapsuleCreating, DesiredState: domain.IntentReady,
		ResourceVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.InsertProject(ctx, project); err != nil {
			return err
		}
		return tx.InsertCapsule(ctx, capsule)
	}); err != nil {
		t.Fatal(err)
	}

	pinned := "postgres@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	svc := domain.ProjectService{
		ID:              "psvc-1",
		ProjectID:       project.ID,
		Name:            "postgres",
		Preset:          domain.ServicePresetPostgres,
		Image:           "postgres:16-alpine",
		ResolvedImage:   pinned,
		Port:            5432,
		MemoryMB:        512,
		InitSQL:         "CREATE TABLE t(id int);",
		Enabled:         true,
		ResourceVersion: 1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertProjectService(ctx, svc)
	}); err != nil {
		t.Fatal(err)
	}

	// Duplicate port on same project must fail with conflict.
	dupPort := svc
	dupPort.ID = "psvc-2"
	dupPort.Name = "postgres-2"
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertProjectService(ctx, dupPort)
	}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected conflict on duplicate port, got %v", err)
	}

	// Update with optimistic concurrency.
	svc.MemoryMB = 1024
	svc.ResourceVersion = 2
	svc.UpdatedAt = now.Add(time.Minute)
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.UpdateProjectService(ctx, svc, 1)
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.UpdateProjectService(ctx, svc, 1)
	}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected conflict on stale version, got %v", err)
	}

	// Insert and update CapsuleService pin.
	pin := domain.CapsuleService{
		CapsuleID:     capsule.ID,
		Name:          "postgres",
		Preset:        domain.ServicePresetPostgres,
		ResolvedImage: pinned,
		Port:          5432,
		MemoryMB:      1024,
		State:         domain.CapsuleServiceStarting,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.InsertCapsuleServices(ctx, []domain.CapsuleService{pin}); err != nil {
			return err
		}
		return tx.UpdateCapsuleServiceState(ctx, capsule.ID, "postgres", domain.CapsuleServiceReady, "", now.Add(2*time.Minute))
	}); err != nil {
		t.Fatal(err)
	}

	var got []domain.CapsuleService
	if err := store.View(ctx, func(r ports.Reader) error {
		var err error
		got, err = r.ListCapsuleServices(ctx, capsule.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].State != domain.CapsuleServiceReady || got[0].MemoryMB != 1024 {
		t.Fatalf("unexpected capsule services: %#v", got)
	}
	if sealed, err := store.HasSealedServiceEnvelopes(ctx); err != nil || sealed {
		t.Fatalf("sealed envelopes before any secret = %v, %v", sealed, err)
	}

	// Two pins on one Capsule may not share a port.
	clash := pin
	clash.Name = "postgres-two"
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertCapsuleServices(ctx, []domain.CapsuleService{clash})
	}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected conflict on duplicate Capsule service port, got %v", err)
	}

	sealedPin := pin
	sealedPin.Name = "redis"
	sealedPin.Preset = domain.ServicePresetRedis
	sealedPin.Port = 6379
	sealedPin.CredEnvelopeVersion, sealedPin.CredKEKID, sealedPin.CredKEKVersion = 1, "kek", 1
	sealedPin.CredNonce, sealedPin.CredCiphertext = []byte("123456789012"), []byte("ciphertext-and-tag")
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertCapsuleServices(ctx, []domain.CapsuleService{sealedPin})
	}); err != nil {
		t.Fatal(err)
	}
	if sealed, err := store.HasSealedServiceEnvelopes(ctx); err != nil || !sealed {
		t.Fatalf("sealed envelopes after a sealed pin = %v, %v", sealed, err)
	}

	// Delete ProjectService with wrong expected version fails, right succeeds.
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.DeleteProjectService(ctx, svc.ID, 1)
	}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict on stale delete, got %v", err)
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.DeleteProjectService(ctx, svc.ID, 2)
	}); err != nil {
		t.Fatal(err)
	}
}
