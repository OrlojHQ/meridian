package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

// An App stored before a Station could hold several keeps its row id, so its
// sealed envelope, which binds that id, still opens (ADR 0074).
func TestGitHubAppsMigrationKeepsTheExistingApp(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	key, err := secrets.OpenOrCreateKey(filepath.Join(dataDir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(key.Zero)
	legacy := domain.GitHubApp{
		ID: domain.GitHubAppLegacyRowID, AppID: 42, Slug: "meridian-b789cc3f", ResourceVersion: 3,
	}
	nonce, ciphertext, err := key.SealGitHubApp(legacy, secrets.GitHubAppSecrets{
		PrivateKey: "pem-value", WebhookSecret: "hook-value", ClientSecret: "client-value",
	})
	if err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", filepath.Join(dataDir, "meridian.db"))
	if err != nil {
		t.Fatal(err)
	}
	applyMigrationsBefore(t, db, 50)
	if _, err := db.Exec(`
		INSERT INTO github_app (
			id, app_id, slug, name, client_id, html_url, owner_login, owner_type,
			webhook_active, created_by, envelope_version, kek_id, kek_version,
			nonce, ciphertext, created_at, updated_at, resource_version
		) VALUES ('station', 42, 'meridian-b789cc3f', 'Meridian-b789cc3f', 'Iv1.x',
			'https://github.com/apps/meridian-b789cc3f', 'AnonJon', 'User', 0, 'usr_bootstrap_owner',
			?, ?, ?, ?, ?, '2026-11-23T00:00:00Z', '2026-11-24T00:00:00Z', 3)`,
		secrets.GitHubAppEnvelopeVersion(), key.ID, key.Version, nonce, ciphertext,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO github_app_installations (
			installation_id, account_login, account_type, repository_selection, suspended, updated_at
		) VALUES (5, 'AnonJon', 'User', 'all', 0, '2026-11-24T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var apps []domain.GitHubApp
	var installations []domain.GitHubAppInstallation
	if err := store.View(ctx, func(reader ports.Reader) error {
		var err error
		if apps, err = reader.ListGitHubApps(ctx); err != nil {
			return err
		}
		installations, err = reader.ListGitHubAppInstallations(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(apps) != 1 || apps[0].ID != domain.GitHubAppLegacyRowID || apps[0].AppID != 42 ||
		apps[0].OwnerLogin != "AnonJon" || apps[0].ResourceVersion != 3 {
		t.Fatalf("apps = %+v", apps)
	}
	opened, err := key.OpenGitHubApp(apps[0])
	if err != nil || opened.PrivateKey != "pem-value" || opened.WebhookSecret != "hook-value" {
		t.Fatalf("opened = %+v %v", opened, err)
	}
	if len(installations) != 1 || installations[0].ID != 5 || installations[0].AppRowID != domain.GitHubAppLegacyRowID {
		t.Fatalf("installations = %+v", installations)
	}
}

func TestGitHubAppsAreOnePerAccount(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	app := func(id string, appID int64, owner string) domain.GitHubApp {
		return domain.GitHubApp{
			ID: id, AppID: appID, Slug: id, Name: id, ClientID: "Iv1." + id, HTMLURL: "https://github.com/apps/" + id,
			OwnerLogin: owner, OwnerType: "User", CreatedBy: domain.BootstrapOwnerID,
			EnvelopeVersion: 1, KEKID: "kek", KEKVersion: 1, Nonce: []byte{1}, Ciphertext: []byte{2},
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}
	}
	write := func(fn func(ports.Transaction) error) error { return store.Transact(ctx, fn) }
	if err := write(func(tx ports.Transaction) error { return tx.PutGitHubApp(ctx, app("gha_user", 1, "AnonJon")) }); err != nil {
		t.Fatal(err)
	}
	if err := write(func(tx ports.Transaction) error { return tx.PutGitHubApp(ctx, app("gha_dup", 2, "anonjon")) }); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second App for the same account = %v", err)
	}
	if err := write(func(tx ports.Transaction) error { return tx.PutGitHubApp(ctx, app("gha_org", 3, "OrlojHQ")) }); err != nil {
		t.Fatal(err)
	}
	if err := write(func(tx ports.Transaction) error { return tx.PutGitHubApp(ctx, app("bad id!", 4, "other")) }); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("invalid row id = %v", err)
	}
	install := func(id int64, account string) domain.GitHubAppInstallation {
		return domain.GitHubAppInstallation{ID: id, AccountLogin: account, AccountType: "User", RepositorySelection: "all", UpdatedAt: now}
	}
	if err := write(func(tx ports.Transaction) error {
		if err := tx.ReplaceGitHubAppInstallations(ctx, "gha_user", []domain.GitHubAppInstallation{install(10, "AnonJon")}); err != nil {
			return err
		}
		return tx.ReplaceGitHubAppInstallations(ctx, "gha_org", []domain.GitHubAppInstallation{install(20, "OrlojHQ")})
	}); err != nil {
		t.Fatal(err)
	}
	// Replacing one App's installations leaves the other's alone.
	if err := write(func(tx ports.Transaction) error {
		return tx.ReplaceGitHubAppInstallations(ctx, "gha_user", []domain.GitHubAppInstallation{install(11, "AnonJon")})
	}); err != nil {
		t.Fatal(err)
	}
	if err := write(func(tx ports.Transaction) error { return tx.DeleteGitHubApp(ctx, "gha_user", 1) }); err != nil {
		t.Fatal(err)
	}
	if err := store.View(ctx, func(reader ports.Reader) error {
		apps, err := reader.ListGitHubApps(ctx)
		if err != nil {
			return err
		}
		installations, err := reader.ListGitHubAppInstallations(ctx)
		if err != nil {
			return err
		}
		if len(apps) != 1 || apps[0].ID != "gha_org" {
			t.Fatalf("apps = %+v", apps)
		}
		if len(installations) != 1 || installations[0].ID != 20 || installations[0].AppRowID != "gha_org" {
			t.Fatalf("installations = %+v", installations)
		}
		if _, err := reader.GetGitHubApp(ctx, "gha_user"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("deleted App = %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
