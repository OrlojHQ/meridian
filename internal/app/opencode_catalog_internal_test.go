package app

import (
	"context"
	"fmt"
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
