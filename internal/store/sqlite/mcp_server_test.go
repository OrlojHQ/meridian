package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/secrets"
)

func TestMCPServerRoundTripOwnerIsolationAndCascade(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	pinned := "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("ab", 32)
	server := domain.MCPServer{
		ID: "mcp_mail", OwnerUserID: domain.BootstrapOwnerID, Name: "mail",
		Image: "ghcr.io/example/mcp-mail:1", ResolvedImage: pinned,
		Command: []string{"mcp"}, Args: []string{"--stdio"},
		IdleTimeout:  5 * time.Minute,
		ToolPolicies: map[string]domain.MCPToolPolicy{"send": domain.MCPToolHidden},
		Catalog: domain.MCPCatalog{ProtocolVersion: "2025-06-18", Tools: []domain.MCPToolDefinition{{
			Name: "send", Description: "send a message",
		}}},
		CatalogProbedAt: now, ResourceVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	key, err := secrets.OpenOrCreateKey(secrets.DefaultKeyPath(t.TempDir()), true)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	nonce, cipher, _, _, version, err := key.SealMCP(server, secrets.MCPSecrets{Env: map[string]string{"TOKEN": "value-not-in-sqlite"}})
	if err != nil {
		t.Fatal(err)
	}
	server.EnvelopeVersion = version
	server.KEKID = key.ID
	server.KEKVersion = key.Version
	server.EnvNonce, server.EnvCiphertext = nonce, cipher

	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.InsertProject(ctx, domain.Project{
			OwnerUserID: domain.BootstrapOwnerID, ID: "project-mcp", Name: "mcp",
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}); err != nil {
			return err
		}
		if err := tx.InsertCapsule(ctx, domain.Capsule{
			OwnerUserID: domain.BootstrapOwnerID, ID: "capsule-mcp", ProjectID: "project-mcp", Name: "c",
			State: domain.CapsuleCreating, DesiredState: domain.IntentReady,
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		}); err != nil {
			return err
		}
		if err := tx.InsertMCPServer(ctx, server); err != nil {
			return err
		}
		if err := tx.ReplaceProjectMCPServers(ctx, "project-mcp", []domain.ProjectMCPServer{{
			ProjectID: "project-mcp", MCPServerID: server.ID, CreatedAt: now,
			PolicyOverrides: map[string]domain.MCPToolPolicy{"send": domain.MCPToolAsk},
		}}); err != nil {
			return err
		}
		return tx.InsertCapsuleMCPServers(ctx, []domain.CapsuleMCPServer{{
			CapsuleID: "capsule-mcp", MCPServerID: server.ID, ServerName: server.Name, CreatedAt: now,
		}})
	}); err != nil {
		t.Fatal(err)
	}

	raw, err := store.db.Query(`SELECT env_ciphertext FROM mcp_servers`)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for raw.Next() {
		var blob []byte
		if err := raw.Scan(&blob); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(blob), "value-not-in-sqlite") {
			t.Fatal("SQLite stored the secret in plaintext")
		}
	}

	if _, err := store.db.Exec(`UPDATE mcp_servers SET owner_user_id = 'usr_other' WHERE id = 'mcp_mail'`); err == nil {
		t.Fatal("owner change without a transfer was accepted")
	}

	var loaded domain.MCPServer
	if err := store.View(ctx, func(reader ports.Reader) error {
		var err error
		loaded, err = reader.GetMCPServerByName(ctx, domain.BootstrapOwnerID, "mail")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if loaded.ResolvedImage != pinned || loaded.ToolPolicies["send"] != domain.MCPToolHidden || loaded.Catalog.Tools[0].Name != "send" {
		t.Fatalf("loaded = %+v", loaded)
	}
	opened, err := key.OpenMCP(loaded)
	if err != nil || opened.Env["TOKEN"] != "value-not-in-sqlite" {
		t.Fatalf("open = %+v %v", opened.Env, err)
	}

	loaded.ResourceVersion = 2
	loaded.UpdatedAt = now.Add(time.Minute)
	loaded.ToolPolicies["list"] = domain.MCPToolAllow
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.UpdateMCPServer(ctx, loaded, 1)
	}); err != nil {
		t.Fatal(err)
	}
	stale := loaded
	stale.ResourceVersion = 2
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.UpdateMCPServer(ctx, stale, 1)
	}); err == nil {
		t.Fatal("stale resource version was accepted")
	}

	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.DeleteMCPServer(ctx, loaded.ID, loaded.ResourceVersion)
	}); err != nil {
		t.Fatal(err)
	}
	var projects, capsules int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM project_mcp_servers`).Scan(&projects); err != nil || projects != 0 {
		t.Fatalf("project bindings left = %d, %v", projects, err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM capsule_mcp_servers`).Scan(&capsules); err != nil || capsules != 0 {
		t.Fatalf("capsule pins left = %d, %v", capsules, err)
	}
}
