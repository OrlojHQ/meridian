package harnesssetup

import (
	"strings"
	"testing"
)

func TestOverlayOpenCodeProviderCatalogKeepsPinnedSettings(t *testing.T) {
	pinned := []File{{
		Path: ".config/opencode/opencode.jsonc",
		Content: `{
  "mcp": {"notes": {"type": "remote", "url": "https://mcp.example.test/mcp"}},
  "instructions": ["Keep answers short."],
  "providers": {
    "proxy": {
      "name": "Old proxy",
      "models": {"default-model": {"name": "Default"}}
    }
  }
}`,
	}}
	current := []File{{
		Path: ".config/opencode/opencode.json",
		Content: `{
  "providers": {
    "proxy": {
      "name": "Current catalog",
      "models": {
        "default-model": {"name": "Default"},
        "example.other": {"name": "Other"}
      }
    }
  }
}`,
	}}
	got := OverlayOpenCodeProviderCatalog(pinned, current)
	if len(got) != 1 || got[0].Path != pinned[0].Path {
		t.Fatalf("files = %#v", got)
	}
	if !strings.Contains(got[0].Content, "https://mcp.example.test/mcp") || !strings.Contains(got[0].Content, "Keep answers short.") {
		t.Fatalf("pinned settings dropped: %s", got[0].Content)
	}
	if !strings.Contains(got[0].Content, "Current catalog") || !strings.Contains(got[0].Content, "example.other") || strings.Contains(got[0].Content, "Old proxy") {
		t.Fatalf("catalog = %s", got[0].Content)
	}
	same := OverlayOpenCodeProviderCatalog(pinned, nil)
	if len(same) != 1 || same[0].Content != pinned[0].Content {
		t.Fatalf("empty catalog changed the pin: %#v", same)
	}
}
