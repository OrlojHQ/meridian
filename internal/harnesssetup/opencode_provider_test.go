package harnesssetup

import (
	"encoding/json"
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

func TestOverlayKeepsOneConfigWhenProvidersAreUnchanged(t *testing.T) {
	providers := `{
  "providers": {
    "proxy": {
      "name": "Same",
      "models": {"default-model": {"name": "Default"}}
    }
  }
}`
	body := `{
  "instructions": ["Keep answers short."],
  "mcp": {"notes": {"url": "https://mcp.example.test/mcp"}},
  "providers": {
    "proxy": {
      "name": "Same",
      "models": {"default-model": {"name": "Default"}}
    }
  }
}`
	canonical, err := MergeOpenCodeProviderCatalog(body, providers, ".config/opencode/opencode.jsonc")
	if err != nil {
		t.Fatal(err)
	}
	again, err := MergeOpenCodeProviderCatalog(canonical, providers, ".config/opencode/opencode.jsonc")
	if err != nil || again != canonical {
		t.Fatalf("catalog merge is not stable:\n%q\n%q", canonical, again)
	}
	pinned := []File{
		{Path: ".config/opencode/opencode.jsonc", Content: canonical},
		{Path: ".config/opencode/AGENTS.md", Content: "edited later"},
		{Path: ".config/opencode/plugins/demo/opencode.json", Content: `{"plugin":true}`},
	}
	current := []File{{Path: ".config/opencode/opencode.json", Content: providers}}
	got := OverlayOpenCodeProviderCatalog(pinned, current)
	if len(got) != len(pinned) {
		t.Fatalf("files = %#v", got)
	}
	for i, file := range pinned {
		if got[i].Path != file.Path || got[i].Content != file.Content {
			t.Fatalf("file %d = %#v, want %#v", i, got[i], file)
		}
	}
	if OpenCodeConfig(".config/opencode/plugins/demo/opencode.json") || OpenCodeConfig("skills/my-opencode.json") {
		t.Fatal("nested opencode.json matched the harness config")
	}
	if !OpenCodeConfig(".config/opencode/opencode.json") || !OpenCodeConfig(".config/opencode/opencode.jsonc") {
		t.Fatal("harness config path was rejected")
	}
}

func TestMergeDropsTheOtherProviderShape(t *testing.T) {
	base := `{"mcp":{"notes":{"url":"https://mcp.example.test/mcp"}},"providers":{"old":{"name":"Stale"}}}`
	catalog := `{"provider":{"proxy":{"name":"Current","models":{"default-model":{"name":"Default"}}}}}`
	merged, err := MergeOpenCodeProviderCatalog(base, catalog, ".config/opencode/opencode.json")
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(merged), &config); err != nil {
		t.Fatal(err)
	}
	if _, ok := config["providers"]; ok {
		t.Fatalf("stale providers kept: %s", merged)
	}
	provider := config["provider"].(map[string]any)["proxy"].(map[string]any)
	if provider["name"] != "Current" || config["mcp"] == nil {
		t.Fatalf("merged = %s", merged)
	}
	back, err := MergeOpenCodeProviderCatalog(merged, `{"providers":{"proxy":{"name":"Plural"}}}`, ".config/opencode/opencode.json")
	if err != nil {
		t.Fatal(err)
	}
	config = map[string]any{}
	if err := json.Unmarshal([]byte(back), &config); err != nil {
		t.Fatal(err)
	}
	if _, ok := config["provider"]; ok {
		t.Fatalf("stale provider kept: %s", back)
	}
	if config["providers"].(map[string]any)["proxy"].(map[string]any)["name"] != "Plural" {
		t.Fatalf("providers = %s", back)
	}
}
