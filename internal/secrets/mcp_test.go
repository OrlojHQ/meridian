package secrets

import (
	"bytes"
	"testing"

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
	if err != nil || version != MCPEnvelopeVersion() || len(envCipher) == 0 || len(filesCipher) == 0 {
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
	emptyNonce, emptyCipher, _, _, emptyVersion, err := key.SealMCP(server, MCPSecrets{})
	if err != nil || emptyVersion != 0 || emptyNonce != nil || emptyCipher != nil {
		t.Fatalf("empty seal = %v %d", err, emptyVersion)
	}
}
