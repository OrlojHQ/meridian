package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

func TestScreenSettingsAndMediaArtifactsStore(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	project := domain.Project{
		ID: "proj-scr", OwnerUserID: domain.BootstrapOwnerID, Name: "web",
		State: domain.ProjectActive, ResourceVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	capsule := domain.Capsule{
		ID: "cap-scr", ProjectID: project.ID, OwnerUserID: domain.BootstrapOwnerID,
		Name: "c1", State: domain.CapsuleReady, DesiredState: domain.IntentReady,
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

	// Default screen settings: disabled, public egress.
	var settings domain.ProjectScreenSettings
	if err := store.View(ctx, func(r ports.Reader) error {
		var err error
		settings, err = r.GetProjectScreenSettings(ctx, project.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if settings.Enabled || settings.Egress != domain.ScreenEgressPublic {
		t.Fatalf("unexpected default settings: %+v", settings)
	}

	// Update screen settings.
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.UpdateProjectScreenSettings(ctx, project.ID, domain.ProjectScreenSettings{
			Enabled: true,
			Egress:  domain.ScreenEgressCapsuleOnly,
		}, 1, now.Add(time.Minute))
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.View(ctx, func(r ports.Reader) error {
		var err error
		settings, err = r.GetProjectScreenSettings(ctx, project.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !settings.Enabled || settings.Egress != domain.ScreenEgressCapsuleOnly {
		t.Fatalf("unexpected updated settings: %+v", settings)
	}

	// Insert media artifact and check ArtifactReferenced + Delete.
	digest := strings.Repeat("b", 64)
	art := domain.CapsuleMediaArtifact{
		ID:             "med-1",
		CapsuleID:      capsule.ID,
		OwnerUserID:    domain.BootstrapOwnerID,
		Kind:           domain.MediaKindScreenshot,
		MediaType:      "image/png",
		Caption:        "Dashboard loaded",
		URLPath:        "/dashboard",
		ArtifactDigest: digest,
		SizeBytes:      2048,
		Width:          1280,
		Height:         800,
		CreatedBy:      domain.MediaCreatorAgent,
		CreatedAt:      now,
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertCapsuleMediaArtifact(ctx, art)
	}); err != nil {
		t.Fatal(err)
	}
	var referenced bool
	if err := store.View(ctx, func(r ports.Reader) error {
		var err error
		referenced, err = r.ArtifactReferenced(ctx, digest)
		return err
	}); err != nil || !referenced {
		t.Fatalf("expected artifact digest to be referenced: %v, %v", referenced, err)
	}

	var deletedDigest string
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		var err error
		deletedDigest, err = tx.DeleteCapsuleMediaArtifact(ctx, art.ID)
		return err
	}); err != nil || deletedDigest != digest {
		t.Fatalf("DeleteCapsuleMediaArtifact = %q, %v", deletedDigest, err)
	}
	if err := store.View(ctx, func(r ports.Reader) error {
		var err error
		referenced, err = r.ArtifactReferenced(ctx, digest)
		return err
	}); err != nil || referenced {
		t.Fatalf("expected artifact digest to no longer be referenced: %v, %v", referenced, err)
	}

	// A corrupt stored egress value fails closed. The column CHECK normally
	// rejects this; the read path still refuses to treat it as public.
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints = ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE projects SET screen_egress = ? WHERE id = ?`, "bogus", project.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.View(ctx, func(r ports.Reader) error {
		var err error
		settings, err = r.GetProjectScreenSettings(ctx, project.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if settings.Egress != domain.ScreenEgressCapsuleOnly {
		t.Fatalf("invalid stored egress = %q, want capsule_only", settings.Egress)
	}
}
