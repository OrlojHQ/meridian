package sqlite_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

// Migration 0056 stores runtime_gone as a Capsule failure code and gives
// Capsules that failed on the old raw "provider resource <id> is deleted"
// text the code, so they can start fresh (ADR 0079).
func TestRuntimeGoneMigrationBackfillsLegacyDeletedFailures(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "meridian.db"))
	if err != nil {
		t.Fatal(err)
	}
	applyMigrationsBefore(t, db, 56)
	statements := []string{
		`INSERT INTO projects(owner_user_id, id, name, created_at, updated_at, resource_version)
			VALUES ('usr_bootstrap_owner', 'p1', 'p', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 1)`,
	}
	for _, row := range []struct{ id, state, failure, code string }{
		{"legacy", "Failed", "provider resource sbx-legacy is deleted", ""},
		{"other", "Failed", "provider resource sbx-other is preparing", ""},
		{"pull", "Failed", "The Capsule image was not found.", "image_not_found"},
		{"ready", "Ready", "", ""},
	} {
		statements = append(statements,
			`INSERT INTO capsules(owner_user_id, id, project_id, timeline_id, name, state, desired_state,
					provider_resource_id, failure, failure_code, last_activity_at, created_at, updated_at, resource_version)
				VALUES ('usr_bootstrap_owner', 'cap-`+row.id+`', 'p1', 'tl-`+row.id+`', '`+row.id+`', '`+row.state+`', 'Ready',
					'sbx-`+row.id+`', '`+row.failure+`', '`+row.code+`', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 3)`,
			`INSERT INTO timelines(owner_user_id, id, project_id, capsule_id, reason, created_at)
				VALUES ('usr_bootstrap_owner', 'tl-`+row.id+`', 'p1', 'cap-`+row.id+`', 'root', '2026-01-01T00:00:00Z')`,
		)
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("seed: %v\n%s", err, statement)
		}
	}
	if _, err := db.Exec(`UPDATE capsules SET failure_code = 'runtime_gone' WHERE id = 'cap-other'`); err == nil {
		t.Fatal("schema before 0056 accepted runtime_gone")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.View(ctx, func(reader ports.Reader) error {
		legacy, err := reader.GetCapsule(ctx, "cap-legacy")
		if err != nil {
			return err
		}
		if !legacy.IsRuntimeGone() || legacy.ResourceVersion != 4 ||
			legacy.Failure != domain.RuntimeGoneMessage(0) || legacy.ProviderResourceID != "sbx-legacy" {
			t.Fatalf("legacy Capsule = %+v", legacy)
		}
		for _, id := range []domain.CapsuleID{"cap-other", "cap-pull", "cap-ready"} {
			capsule, err := reader.GetCapsule(ctx, id)
			if err != nil {
				return err
			}
			if capsule.FailureCode == domain.RuntimeGone || capsule.ResourceVersion != 3 {
				t.Fatalf("unrelated Capsule %s changed: %+v", id, capsule)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The widened CHECK accepts runtime_gone and still rejects unknown codes.
	raw, err := sql.Open("sqlite", store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE capsules SET failure_code = 'runtime_gone' WHERE id = 'cap-other'`); err != nil {
		t.Fatalf("runtime_gone rejected after 0056: %v", err)
	}
	if _, err := raw.Exec(`UPDATE capsules SET failure_code = 'unknown_code' WHERE id = 'cap-other'`); err == nil {
		t.Fatal("unknown failure code accepted")
	}
	var integrity string
	if err := raw.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity_check = %q, %v", integrity, err)
	}
}
