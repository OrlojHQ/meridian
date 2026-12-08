package secrets

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
)

func TestSealMCPBindsOwnerAndMap(t *testing.T) {
	key, err := newKey()
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	server := domain.MCPServer{ID: "mcp_1", OwnerUserID: "usr_a", Name: "mail"}
	envNonce, envCipher, filesNonce, filesCipher, version, err := key.SealMCP(server, MCPSecrets{
		Env:   map[string]string{"TOKEN": "super-secret-value"},
		Files: map[string][]byte{"/secrets/token": []byte("file-secret")},
	})
	if err != nil || version != mcpEnvelopeVersion || len(envCipher) == 0 || len(filesCipher) == 0 {
		t.Fatalf("seal = %v, version %d", err, version)
	}
	if bytes.Contains(envCipher, []byte("super-secret-value")) || bytes.Contains(filesCipher, []byte("file-secret")) {
		t.Fatal("ciphertext contains plaintext")
	}
	server.EnvelopeVersion = version
	server.KEKID = key.ID
	server.KEKVersion = key.Version
	server.EnvNonce, server.EnvCiphertext = envNonce, envCipher
	server.FilesNonce, server.FilesCiphertext = filesNonce, filesCipher
	opened, err := key.OpenMCP(server)
	if err != nil || opened.Env["TOKEN"] != "super-secret-value" || string(opened.Files["/secrets/token"]) != "file-secret" {
		t.Fatalf("open = %+v, %v", opened, err)
	}
	other := server
	other.OwnerUserID = "usr_b"
	if _, err := key.OpenMCP(other); err == nil {
		t.Fatal("ciphertext opened for a different owner")
	}
	swapped := server
	swapped.EnvNonce, swapped.FilesNonce = server.FilesNonce, server.EnvNonce
	swapped.EnvCiphertext, swapped.FilesCiphertext = server.FilesCiphertext, server.EnvCiphertext
	if _, err := key.OpenMCP(swapped); err == nil {
		t.Fatal("env ciphertext opened as a file map")
	}
	oauthNonce, oauthCipher, err := key.SealMCPOAuth(server, MCPOAuthSecret{
		RefreshToken: "refresh-token-value", AccessToken: "access-token-value",
		Expiry: time.Unix(1_800_000_000, 0),
	})
	if err != nil || bytes.Contains(oauthCipher, []byte("refresh-token-value")) || bytes.Contains(oauthCipher, []byte("access-token-value")) {
		t.Fatal("oauth ciphertext contains plaintext")
	}
	server.OAuthNonce, server.OAuthCiphertext = oauthNonce, oauthCipher
	server.OAuthKEKID, server.OAuthKEKVersion = key.ID, key.Version
	openedOAuth, err := key.OpenMCPOAuth(server)
	if err != nil || openedOAuth.AccessToken != "access-token-value" {
		t.Fatalf("open oauth = %+v %v", openedOAuth, err)
	}
	otherOAuth := server
	otherOAuth.OwnerUserID = "usr_b"
	if _, err := key.OpenMCPOAuth(otherOAuth); err == nil {
		t.Fatal("oauth ciphertext opened for a different owner")
	}
	asEnv := server
	asEnv.EnvNonce, asEnv.EnvCiphertext = oauthNonce, oauthCipher
	if _, err := key.OpenMCP(asEnv); err == nil {
		t.Fatal("oauth ciphertext opened as an env map")
	}
	short := server
	short.EnvNonce = envNonce[:4]
	if _, err := key.OpenMCP(short); !errors.Is(err, domain.ErrCorrupt) {
		t.Fatalf("short nonce: %v", err)
	}
	short = server
	short.EnvCiphertext = envCipher[:4]
	if _, err := key.OpenMCP(short); !errors.Is(err, domain.ErrCorrupt) {
		t.Fatalf("short ciphertext: %v", err)
	}
	emptyNonce, emptyCipher, _, _, emptyVersion, err := key.SealMCP(server, MCPSecrets{})
	if err != nil || emptyVersion != 0 || emptyNonce != nil || emptyCipher != nil {
		t.Fatalf("empty seal = %v %d", err, emptyVersion)
	}
}
