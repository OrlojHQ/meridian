package sqlite_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	"github.com/OrlojHQ/meridian/migrations"
	_ "modernc.org/sqlite"
)

func TestUpgradeFromEveryMigrationBoundary(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(migrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for boundary := 0; boundary <= len(entries); boundary++ {
		boundary := boundary
		t.Run(fmt.Sprintf("version_%d", boundary), func(t *testing.T) {
			t.Parallel()
			dataDir := t.TempDir()
			path := filepath.Join(dataDir, "meridian.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`
				CREATE TABLE schema_migrations (
					version INTEGER PRIMARY KEY,
					name TEXT NOT NULL UNIQUE,
					applied_at TEXT NOT NULL
				)`); err != nil {
				t.Fatal(err)
			}
			for index, entry := range entries {
				if index >= boundary || entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" {
					continue
				}
				content, err := migrations.Files.ReadFile(entry.Name())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(string(content)); err != nil {
					t.Fatalf("apply fixture %s: %v", entry.Name(), err)
				}
				prefix, _, _ := strings.Cut(entry.Name(), "_")
				version, _ := strconv.Atoi(prefix)
				if _, err := db.Exec(
					"INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)",
					version, entry.Name(), "2026-01-01T00:00:00Z",
				); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := sqlite.Open(context.Background(), dataDir)
			if err != nil {
				t.Fatalf("upgrade from boundary %d: %v", boundary, err)
			}
			version, err := store.SchemaVersion(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if version != sqlite.CurrentSchemaVersion {
				t.Fatalf("schema version = %d, want %d", version, sqlite.CurrentSchemaVersion)
			}
			store.Close()
		})
	}
}

func TestUpgradePermitsOnlyRetryableFailedThreadIntents(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "meridian.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	applyMigrationsBefore(t, db, 57)
	const retry = `UPDATE project_thread_intents SET state='provisioning', failure_code='', failure_message=''`
	const seed = `INSERT INTO project_thread_intents(id,project_id,capsule_id,thread_id,run_id,message_id,block_id,
		capsule_name,requested_name,harness,idempotency_key,state,failure_code,wrapped_dek,kek_id,kek_version,
		envelope_version,ciphertext,created_at,updated_at,resource_version,owner_user_id)
		VALUES ('i','p','c','t','r','m','b','cap','cap','claude','key','failed','capsule_failed',
		zeroblob(64),'k',1,1,zeroblob(32),'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',1,?)`
	for _, stmt := range []string{
		`INSERT INTO projects(id,name,created_at,updated_at,resource_version,owner_user_id)
		 VALUES ('p','project','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',1,?)`,
		`INSERT INTO capsules(id,project_id,timeline_id,name,state,desired_state,created_at,updated_at,resource_version,owner_user_id)
		 VALUES ('c','p','tl','cap','Failed','Ready','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',1,?)`,
		`INSERT INTO timelines(id,project_id,capsule_id,reason,created_at,owner_user_id)
		 VALUES ('tl','p','c','root','2026-01-01T00:00:00Z',?)`,
		seed,
	} {
		if _, err := db.Exec(stmt, domain.BootstrapOwnerID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(retry); err == nil {
		t.Fatal("unexpected retry before migration")
	}
	store, err := sqlite.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, code := range []string{"capsule_failed", "repository_access", "unsupported"} {
		if _, err := db.Exec(`UPDATE project_thread_intents SET state='failed', failure_code=?`, code); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(retry); (err == nil) != (code != "unsupported") {
			t.Fatalf("retry %s: %v", code, err)
		}
	}
	if _, err := db.Exec(`UPDATE project_thread_intents SET thread_id='other'`); err == nil {
		t.Fatal("intent identity must remain immutable")
	}
}

func TestMigrationSixBackfillsActivityAndTimelineMomentKind(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "meridian.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			applied_at TEXT NOT NULL
		)`); err != nil {
		t.Fatal(err)
	}
	entries, err := fs.ReadDir(migrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "000") || entry.Name() >= "0006" {
			continue
		}
		content, err := migrations.Files.ReadFile(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(content)); err != nil {
			t.Fatalf("apply %s: %v", entry.Name(), err)
		}
		prefix, _, _ := strings.Cut(entry.Name(), "_")
		version, _ := strconv.Atoi(prefix)
		if _, err := db.Exec(
			"INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)",
			version, entry.Name(), "2026-01-01T00:00:00Z",
		); err != nil {
			t.Fatal(err)
		}
	}
	created := "2026-08-24T12:00:00Z"
	hash := strings.Repeat("a", 64)
	seed, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`
		INSERT INTO projects(id, name, repository_url, setup_argv, image_reference, created_at, updated_at, resource_version)
		VALUES ('project', 'project', '', '[]', '', ?, ?, 1)`,
		created, created,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`
		INSERT INTO capsules(id, project_id, timeline_id, name, state, desired_state, provider_resource_id,
			origin_moment_id, restore_complete, maintenance, failure, created_at, updated_at, resource_version)
		VALUES ('capsule', 'project', 'timeline', 'capsule', 'Ready', 'Ready', 'resource',
			NULL, 1, '', '', ?, ?, 1)`,
		created, created,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`
		INSERT INTO timelines(id, project_id, capsule_id, forked_from_moment_id, reason, created_at)
		VALUES ('timeline', 'project', 'capsule', NULL, 'root', ?)`,
		created,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`
		INSERT INTO moments(id, project_id, capsule_id, timeline_id, parent_moment_id, name,
			archive_sha256, archive_size, manifest_sha256, image_digest, project_setup_hash,
			git_branch, git_head, git_dirty_summary, created_at, final)
		VALUES ('moment', 'project', 'capsule', 'timeline', NULL, 'checkpoint',
			?, 1, ?, 'sha256:image', ?, '', '', '', ?, 0)`,
		hash, strings.Repeat("b", 64), hash, created,
	); err != nil {
		t.Fatal(err)
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wantTime, _ := time.Parse(time.RFC3339, created)
	if err := store.View(ctx, func(reader ports.Reader) error {
		capsule, err := reader.GetCapsule(ctx, "capsule")
		if err != nil {
			return err
		}
		if !capsule.LastActivityAt.Equal(wantTime) {
			t.Fatalf("last activity = %s, want %s", capsule.LastActivityAt, wantTime)
		}
		moment, err := reader.GetMoment(ctx, "moment")
		if err != nil {
			return err
		}
		if moment.Kind != domain.MomentTimeline {
			t.Fatalf("migrated Moment kind = %q", moment.Kind)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRejectsNewerSchema(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "meridian.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			applied_at TEXT NOT NULL
		);
		INSERT INTO schema_migrations(version, name, applied_at)
		VALUES (999, '0999_future.sql', '2026-01-01T00:00:00Z')
	`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := sqlite.Open(context.Background(), dataDir); err == nil ||
		!strings.Contains(err.Error(), "newer than supported") {
		t.Fatalf("newer schema error = %v", err)
	}
}

func TestRejectsTamperedMigrationRecord(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	store, err := sqlite.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "meridian.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		"UPDATE schema_migrations SET name = '0005_tampered.sql' WHERE version = 5",
	); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlite.Open(context.Background(), dataDir); !errors.Is(err, domain.ErrCorrupt) {
		t.Fatalf("tampered migration error = %v", err)
	}
}

func TestMigrationTwentyTwoDropsSavedMockHarness(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "meridian.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			applied_at TEXT NOT NULL
		)`); err != nil {
		t.Fatal(err)
	}
	entries, err := fs.ReadDir(migrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" || entry.Name() >= "0022" {
			continue
		}
		content, err := migrations.Files.ReadFile(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(content)); err != nil {
			t.Fatalf("apply %s: %v", entry.Name(), err)
		}
		prefix, _, _ := strings.Cut(entry.Name(), "_")
		version, _ := strconv.Atoi(prefix)
		if _, err := db.Exec(
			"INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)",
			version, entry.Name(), "2026-01-01T00:00:00Z",
		); err != nil {
			t.Fatal(err)
		}
	}
	created := "2026-08-24T12:00:00Z"
	encode := func(images []domain.HarnessImage) string {
		t.Helper()
		raw, err := json.Marshal(images)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	insert := func(id string, version int, images []domain.HarnessImage) {
		t.Helper()
		if _, err := db.Exec(`
			INSERT INTO projects(id, name, created_at, updated_at, resource_version, harness_images)
			VALUES (?, ?, ?, ?, ?, ?)`,
			id, id, created, created, version, encode(images),
		); err != nil {
			t.Fatal(err)
		}
	}
	insert("mixed", 4, []domain.HarnessImage{
		{Name: "opencode", ImageReference: "meridian-capsule-opencode:dev"},
		{Name: "mock", ImageReference: "meridian-capsule:dev"},
		{Name: "mock-structured", ImageReference: "meridian-capsule-integration:dev"},
	})
	insert("only-mock", 2, []domain.HarnessImage{
		{Name: "mock", ImageReference: "meridian-capsule:dev"},
	})
	insert("kept", 7, []domain.HarnessImage{
		{Name: "pi", ImageReference: "meridian-capsule-pi:dev"},
	})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	names := func(id domain.ProjectID) (int64, []string) {
		t.Helper()
		var project domain.Project
		if err := store.View(ctx, func(reader ports.Reader) error {
			var err error
			project, err = reader.GetProject(ctx, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(project.HarnessImages))
		for _, image := range project.HarnessImages {
			got = append(got, image.Name+"="+image.ImageReference)
		}
		return int64(project.ResourceVersion), got
	}
	if version, got := names("mixed"); version != 5 ||
		strings.Join(got, ",") != "opencode=meridian-capsule-opencode:dev,mock-structured=meridian-capsule-integration:dev" {
		t.Fatalf("mixed allowlist = %d %v", version, got)
	}
	if version, got := names("only-mock"); version != 3 || len(got) != 0 {
		t.Fatalf("only-mock allowlist = %d %v", version, got)
	}
	if version, got := names("kept"); version != 7 || strings.Join(got, ",") != "pi=meridian-capsule-pi:dev" {
		t.Fatalf("untouched allowlist = %d %v", version, got)
	}

	// An allowlist written after the migration, the way tests and local
	// end-to-end configuration do, is not stripped.
	now := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertProject(ctx, domain.Project{
			OwnerUserID: domain.BootstrapOwnerID,
			ID:          "explicit", Name: "explicit", CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
			HarnessImages: []domain.HarnessImage{
				{Name: "mock", ImageReference: "meridian-capsule:dev"},
			},
		})
	}); err != nil {
		t.Fatal(err)
	}
	if version, got := names("explicit"); version != 1 || strings.Join(got, ",") != "mock=meridian-capsule:dev" {
		t.Fatalf("explicit allowlist = %d %v", version, got)
	}
}

func TestMigrationThirtyBackfillsRequiredIsolationEmpty(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "meridian.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			applied_at TEXT NOT NULL
		)`); err != nil {
		t.Fatal(err)
	}
	entries, err := fs.ReadDir(migrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" || entry.Name() >= "0030" {
			continue
		}
		content, err := migrations.Files.ReadFile(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(content)); err != nil {
			t.Fatalf("apply %s: %v", entry.Name(), err)
		}
		prefix, _, _ := strings.Cut(entry.Name(), "_")
		version, _ := strconv.Atoi(prefix)
		if _, err := db.Exec(
			"INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)",
			version, entry.Name(), "2026-01-01T00:00:00Z",
		); err != nil {
			t.Fatal(err)
		}
	}
	created := "2026-08-24T12:00:00Z"
	// The bootstrap owner exists from migration 0023; only the Project needs
	// seeding here.
	if _, err := db.Exec(`
		INSERT INTO projects(id, name, created_at, updated_at, resource_version, owner_user_id)
		VALUES ('existing', 'existing', ?, ?, 1, ?)`, created, created, domain.BootstrapOwnerID,
	); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var project domain.Project
	if err := store.View(ctx, func(reader ports.Reader) error {
		var err error
		project, err = reader.GetProject(ctx, "existing")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A pre-0030 Project has no requirement: it accepts whatever the
	// installation provides, as it did before the column existed.
	if project.RequiredIsolation != "" {
		t.Fatalf("required isolation = %q, want empty", project.RequiredIsolation)
	}
}
