package app

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/harnesssetup"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

type catalogClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *catalogClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(time.Millisecond)
	return c.now
}

type catalogIDs struct {
	mu   sync.Mutex
	next int
}

func (i *catalogIDs) NewID() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.next++
	return fmt.Sprintf("catalog-%d", i.next)
}

type catalogQueue struct{}

func (catalogQueue) Enqueue(context.Context, domain.CapsuleID) error { return nil }

func TestRuntimeHarnessSetupOverlaysCurrentOpenCodeCatalog(t *testing.T) {
	ctx := operatorContext()
	db, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key, err := secrets.OpenOrCreateKey(filepath.Join(t.TempDir(), "keys", "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	service := NewService(db, &catalogClock{now: time.Now()}, &catalogIDs{}, catalogQueue{})
	service.ConfigureSecrets(key)

	pinned := `{
  "mcp": {"notes": {"type": "remote", "url": "https://mcp.example.test/mcp"}},
  "instructions": ["Keep answers short."],
  "providers": {
    "proxy": {
      "name": "Old proxy",
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": {"baseURL": "https://proxy.example.test/v1"},
      "models": {"default-model": {"name": "Default"}}
    }
  }
}`
	input := SetupImport{
		Name: "Personal", Default: true,
		Bundle: harnesssetup.Bundle{Harness: "opencode", Files: []harnesssetup.File{{
			Path: ".config/opencode/opencode.jsonc", Content: pinned,
		}}},
	}
	first, err := service.ImportHarnessSetup(ctx, input, "import-pinned")
	if err != nil {
		t.Fatal(err)
	}
	project, err := service.CreateProject(ctx, "project", "project")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsule(ctx, project.ID, "one", "capsule-pinned")
	if err != nil {
		t.Fatal(err)
	}
	input.ID = first.ID
	input.ExpectedResourceVersion = first.ResourceVersion
	input.Bundle.Files = []harnesssetup.File{{
		Path: ".config/opencode/opencode.jsonc",
		Content: `{
  "providers": {
    "proxy": {
      "name": "Current catalog",
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": {"baseURL": "https://proxy.example.test/v1"},
      "models": {
        "default-model": {"name": "Default"},
        "example.other": {"name": "Other"}
      }
    }
  }
}`,
	}}
	if _, err := service.ImportHarnessSetup(ctx, input, "import-current"); err != nil {
		t.Fatal(err)
	}
	setup, err := service.runtimeHarnessSetup(ctx, capsule.ID, "opencode-structured")
	if err != nil {
		t.Fatal(err)
	}
	if setup.Revision != first.Revision {
		t.Fatalf("revision = %s, want pinned %s", setup.Revision, first.Revision)
	}
	if len(setup.Bundle.Files) != 1 {
		t.Fatalf("files = %#v", setup.Bundle.Files)
	}
	content := setup.Bundle.Files[0].Content
	if !strings.Contains(content, "https://mcp.example.test/mcp") || !strings.Contains(content, "Keep answers short.") {
		t.Fatalf("pinned settings dropped: %s", content)
	}
	if !strings.Contains(content, "Current catalog") || !strings.Contains(content, "example.other") || strings.Contains(content, "Old proxy") {
		t.Fatalf("catalog = %s", content)
	}
}

func TestOpenCodeCatalogIgnoresDeletedHarnessOverrides(t *testing.T) {
	service, ctx := newCatalogService(t)
	project, capsule := pinOpenCodeCapsule(t, service, ctx, opencodeConfig("Old proxy", "default-model"))
	updated := serviceMustImportRevision(t, service, ctx, "opencode", true, opencodeConfig("Current catalog", "default-model", "example.other"))
	if updated.ID == "" {
		t.Fatal("missing setup")
	}
	codex, err := service.ImportHarnessSetup(ctx, SetupImport{
		Name: "Codex notes", Default: true,
		Bundle: harnesssetup.Bundle{Harness: "codex", Files: []harnesssetup.File{{
			Path: ".codex/AGENTS.md", Content: "notes",
		}}},
	}, "import-codex")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetProjectHarnessSetup(ctx, project.ID, "codex", codex.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.MutateHarnessSetup(ctx, codex.ID, SetupMutation{
		Deleted: true, ExpectedResourceVersion: codex.ResourceVersion,
	}, "delete-codex"); err != nil {
		t.Fatal(err)
	}
	setup, err := service.runtimeHarnessSetup(ctx, capsule.ID, "opencode")
	if err != nil {
		t.Fatalf("deleted Codex override failed the OpenCode session: %v", err)
	}
	if !strings.Contains(setup.Bundle.Files[0].Content, "Current catalog") {
		t.Fatalf("catalog = %s", setup.Bundle.Files[0].Content)
	}
}

func TestOpenCodeCatalogFollowsThePinnedSetup(t *testing.T) {
	service, ctx := newCatalogService(t)
	selected, err := service.ImportHarnessSetup(ctx, SetupImport{
		Name: "Selected",
		Bundle: harnesssetup.Bundle{Harness: "opencode", Files: []harnesssetup.File{{
			Path: ".config/opencode/opencode.jsonc", Content: opencodeConfig("Selected old", "default-model"),
		}}},
	}, "import-selected")
	if err != nil {
		t.Fatal(err)
	}
	def, err := service.ImportHarnessSetup(ctx, SetupImport{
		Name: "Default catalog", Default: true,
		Bundle: harnesssetup.Bundle{Harness: "opencode", Files: []harnesssetup.File{{
			Path: ".config/opencode/opencode.jsonc", Content: opencodeConfig("Default old", "default-model"),
		}}},
	}, "import-default")
	if err != nil {
		t.Fatal(err)
	}
	project, err := service.CreateProject(ctx, "project", "project-selected")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsuleForHarness(ctx, project.ID, "one", "", "capsule-selected", selected.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ImportHarnessSetup(ctx, SetupImport{
		ID: selected.ID, Name: "Selected", ExpectedResourceVersion: selected.ResourceVersion,
		Bundle: harnesssetup.Bundle{Harness: "opencode", Files: []harnesssetup.File{{
			Path: ".config/opencode/opencode.jsonc", Content: opencodeConfig("From selected", "default-model", "example.other"),
		}}},
	}, "update-selected"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ImportHarnessSetup(ctx, SetupImport{
		ID: def.ID, Name: "Default catalog", Default: true, ExpectedResourceVersion: def.ResourceVersion,
		Bundle: harnesssetup.Bundle{Harness: "opencode", Files: []harnesssetup.File{{
			Path: ".config/opencode/opencode.jsonc", Content: opencodeConfig("From default", "default-model", "example.third"),
		}}},
	}, "update-default"); err != nil {
		t.Fatal(err)
	}
	setup, err := service.runtimeHarnessSetup(ctx, capsule.ID, "opencode")
	if err != nil {
		t.Fatal(err)
	}
	content := setup.Bundle.Files[0].Content
	if !strings.Contains(content, "From selected") || strings.Contains(content, "From default") || strings.Contains(content, "example.third") {
		t.Fatalf("catalog = %s", content)
	}
	if !strings.Contains(content, "example.other") {
		t.Fatalf("selected catalog missing: %s", content)
	}
}

func TestOpenCodeCatalogKeepsPinWhenOverlayIsInvalid(t *testing.T) {
	service, ctx := newCatalogService(t)
	_, capsule := pinOpenCodeCapsule(t, service, ctx, opencodeConfig("Old proxy", "default-model"))
	setups, err := service.ListHarnessSetups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var current domain.HarnessSetup
	for _, item := range setups {
		if item.Harness == "opencode" {
			current = item
		}
	}
	referenced := `{
  "providers": {
    "proxy": {
      "name": "Current catalog",
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": {
        "baseURL": "https://proxy.example.test/v1",
        "headers": {"X-Skill": "@meridian-home@/.config/opencode/skills/extra/SKILL.md"}
      },
      "models": {"default-model": {"name": "Default"}}
    }
  }
}`
	if _, err := service.ImportHarnessSetup(ctx, SetupImport{
		ID: current.ID, Name: current.Name, Default: true, ExpectedResourceVersion: current.ResourceVersion,
		Bundle: harnesssetup.Bundle{Harness: "opencode", Files: []harnesssetup.File{
			{Path: ".config/opencode/opencode.jsonc", Content: referenced},
			{Path: ".config/opencode/skills/extra/SKILL.md", Content: "skill"},
		}},
	}, "import-referenced"); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	setup, err := service.runtimeHarnessSetup(ctx, capsule.ID, "opencode")
	if err != nil {
		t.Fatalf("invalid catalog failed the session: %v", err)
	}
	content := setup.Bundle.Files[0].Content
	if strings.Contains(content, "skills/extra/SKILL.md") || !strings.Contains(content, "Old proxy") {
		t.Fatalf("pinned catalog was not kept: %s", content)
	}
	if !strings.Contains(logs.String(), "WARNING:") || !strings.Contains(logs.String(), string(capsule.ID)) {
		t.Fatalf("warning = %q", logs.String())
	}
}

func newCatalogService(t *testing.T) (*Service, context.Context) {
	t.Helper()
	ctx := operatorContext()
	db, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	key, err := secrets.OpenOrCreateKey(filepath.Join(t.TempDir(), "keys", "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { key.Zero() })
	service := NewService(db, &catalogClock{now: time.Now()}, &catalogIDs{}, catalogQueue{})
	service.ConfigureSecrets(key)
	return service, ctx
}

func pinOpenCodeCapsule(t *testing.T, service *Service, ctx context.Context, content string) (domain.Project, domain.Capsule) {
	t.Helper()
	if _, err := service.ImportHarnessSetup(ctx, SetupImport{
		Name: "Personal", Default: true,
		Bundle: harnesssetup.Bundle{Harness: "opencode", Files: []harnesssetup.File{{
			Path: ".config/opencode/opencode.jsonc", Content: content,
		}}},
	}, "import-pinned"); err != nil {
		t.Fatal(err)
	}
	project, err := service.CreateProject(ctx, "project", "project-pin")
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.CreateCapsule(ctx, project.ID, "one", "capsule-pin")
	if err != nil {
		t.Fatal(err)
	}
	return project, capsule
}

func serviceMustImportRevision(t *testing.T, service *Service, ctx context.Context, harness string, isDefault bool, content string) domain.HarnessSetup {
	t.Helper()
	setups, err := service.ListHarnessSetups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var current domain.HarnessSetup
	for _, item := range setups {
		if item.Harness == harness && item.Default {
			current = item
		}
	}
	path := ".config/opencode/opencode.jsonc"
	if harness == "codex" {
		path = ".codex/AGENTS.md"
	}
	updated, err := service.ImportHarnessSetup(ctx, SetupImport{
		ID: current.ID, Name: current.Name, Default: isDefault, ExpectedResourceVersion: current.ResourceVersion,
		Bundle: harnesssetup.Bundle{Harness: harness, Files: []harnesssetup.File{{Path: path, Content: content}}},
	}, "import-revision-"+harness)
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

func opencodeConfig(name string, models ...string) string {
	var entries []string
	for _, model := range models {
		entries = append(entries, fmt.Sprintf("%q: {\"name\": %q}", model, model))
	}
	return fmt.Sprintf(`{
  "mcp": {"notes": {"type": "remote", "url": "https://mcp.example.test/mcp"}},
  "instructions": ["Keep answers short."],
  "providers": {
    "proxy": {
      "name": %q,
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": {"baseURL": "https://proxy.example.test/v1"},
      "models": {%s}
    }
  }
}`, name, strings.Join(entries, ", "))
}
