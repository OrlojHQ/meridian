package domain

import (
	"strings"
	"testing"
	"time"
)

func TestMCPServerNameAndImage(t *testing.T) {
	if !ValidMCPServerName("gmail") || !ValidMCPServerName("a") || ValidMCPServerName("Gmail") || ValidMCPServerName("") || ValidMCPServerName(strings.Repeat("a", 49)) {
		t.Fatal("name validation")
	}
	pinned := "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("ab", 32)
	if !ValidPinnedImage(pinned) || ValidPinnedImage("ghcr.io/example/mcp-mail:latest") || ValidPinnedImage("mcp/mail:1@sha256:"+strings.Repeat("ab", 32)) {
		t.Fatal("pinned image validation")
	}
	if !ValidPinnedImage("localhost:5000/mcp@sha256:" + strings.Repeat("cd", 32)) {
		t.Fatal("registry port should be allowed on a pinned name")
	}
	if !ValidMCPImageReference("mcp/mail:1.2.0") || ValidMCPImageReference("mcp/mail:1.2.0\n") || ValidMCPImageReference("../mail") {
		t.Fatal("image reference validation")
	}
}

func TestEffectiveToolPolicyDefaultsToAsk(t *testing.T) {
	server := map[string]MCPToolPolicy{"send": MCPToolHidden, "list": MCPToolAllow}
	overrides := map[string]MCPToolPolicy{"list": MCPToolAsk}
	if EffectiveToolPolicy(server, overrides, "list") != MCPToolAsk {
		t.Fatal("project override should win")
	}
	if EffectiveToolPolicy(server, nil, "send") != MCPToolHidden {
		t.Fatal("server policy")
	}
	if EffectiveToolPolicy(server, nil, "other") != MCPToolAsk {
		t.Fatal("missing policy defaults to ask")
	}
}

func TestMCPServerValidateRejectsUnpinnedAndBadEnvelope(t *testing.T) {
	now := time.Now().UTC()
	server := MCPServer{
		ID: "mcp1", OwnerUserID: "usr_1", Name: "mail",
		Image: "ghcr.io/example/mcp-mail:1", ResolvedImage: "ghcr.io/example/mcp-mail:1",
		IdleTimeout: 5 * time.Minute, ResourceVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := server.Validate(); err == nil {
		t.Fatal("unpinned resolved image accepted")
	}
	server.ResolvedImage = "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("ab", 32)
	if err := server.Validate(); err != nil {
		t.Fatal(err)
	}
	server.EnvCiphertext = []byte("x")
	if err := server.Validate(); err == nil {
		t.Fatal("ciphertext without envelope metadata accepted")
	}
}

func TestValidMCPMountPath(t *testing.T) {
	if !ValidMCPMountPath("/secrets/token") || ValidMCPMountPath("/var/run/docker.sock") ||
		ValidMCPMountPath("/workspace/foo") || ValidMCPMountPath("relative") || ValidMCPMountPath("/tmp/../etc/passwd") {
		t.Fatal("mount path validation")
	}
}
