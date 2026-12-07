package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"

	"github.com/OrlojHQ/meridian/internal/domain"
)

const mcpEnvelopeVersion uint16 = 1

// MCPSecrets is the sealed env map and mount-path file map for one server.
// Values are plaintext only inside this process, and only while sealing or
// opening. Callers zero them when they are done.
type MCPSecrets struct {
	Env   map[string]string
	Files map[string][]byte
}

type mcpEnvPayload struct {
	Env map[string]string `json:"env"`
}

type mcpFilesPayload struct {
	Files map[string][]byte `json:"files"`
}

// SealMCP seals env and file secrets for server. Empty maps produce a nil
// nonce and ciphertext for that map. A server with no secrets returns nils
// and a zero version. The authenticated context binds the server id, owner,
// name, and which map it is, so one user's ciphertext does not open as
// another's and an env envelope does not open as a file envelope.
func (k *InstallationKey) SealMCP(server domain.MCPServer, secrets MCPSecrets) (envNonce, envCipher, filesNonce, filesCipher []byte, version uint16, err error) {
	if k == nil || server.ID == "" || server.OwnerUserID == "" || !domain.ValidMCPServerName(server.Name) {
		return nil, nil, nil, nil, 0, domain.ErrInvalid
	}
	if err := validateMCPSecrets(secrets); err != nil {
		return nil, nil, nil, nil, 0, err
	}
	if len(secrets.Env) == 0 && len(secrets.Files) == 0 {
		return nil, nil, nil, nil, 0, nil
	}
	if len(secrets.Env) > 0 {
		envNonce, envCipher, err = k.sealMCPMap(server, "env", mcpEnvPayload{Env: secrets.Env})
		if err != nil {
			return nil, nil, nil, nil, 0, err
		}
	}
	if len(secrets.Files) > 0 {
		filesNonce, filesCipher, err = k.sealMCPMap(server, "files", mcpFilesPayload{Files: secrets.Files})
		if err != nil {
			zero(envCipher)
			return nil, nil, nil, nil, 0, err
		}
	}
	return envNonce, envCipher, filesNonce, filesCipher, mcpEnvelopeVersion, nil
}

// OpenMCP opens a server's envelopes. A server with no ciphertext returns
// empty maps. A ciphertext sealed for a different owner, id, name, or map
// does not open.
func (k *InstallationKey) OpenMCP(server domain.MCPServer) (MCPSecrets, error) {
	if k == nil {
		return MCPSecrets{}, domain.ErrKeyMismatch
	}
	if len(server.EnvCiphertext) == 0 && len(server.FilesCiphertext) == 0 {
		return MCPSecrets{}, nil
	}
	if server.KEKID != k.ID || server.KEKVersion != k.Version || server.EnvelopeVersion != mcpEnvelopeVersion ||
		server.OwnerUserID == "" || server.ID == "" {
		return MCPSecrets{}, domain.ErrKeyMismatch
	}
	var out MCPSecrets
	if len(server.EnvCiphertext) > 0 {
		var payload mcpEnvPayload
		if err := k.openMCPMap(server, "env", server.EnvNonce, server.EnvCiphertext, &payload); err != nil {
			return MCPSecrets{}, err
		}
		out.Env = payload.Env
	}
	if len(server.FilesCiphertext) > 0 {
		var payload mcpFilesPayload
		if err := k.openMCPMap(server, "files", server.FilesNonce, server.FilesCiphertext, &payload); err != nil {
			zeroSecrets(out)
			return MCPSecrets{}, err
		}
		out.Files = payload.Files
	}
	return out, nil
}

// MCPEnvelopeVersion is the version stored on a sealed server.
func MCPEnvelopeVersion() uint16 { return mcpEnvelopeVersion }

// ZeroMCPSecrets wipes secret bytes. String values cannot be wiped in place;
// callers drop the map.
func ZeroMCPSecrets(secrets MCPSecrets) { zeroSecrets(secrets) }

func zeroSecrets(secrets MCPSecrets) {
	for path, value := range secrets.Files {
		zero(value)
		secrets.Files[path] = nil
	}
}

func (k *InstallationKey) sealMCPMap(server domain.MCPServer, kind string, payload any) ([]byte, []byte, error) {
	plain, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	defer zero(plain)
	if len(plain) > MaxValueBytes {
		return nil, nil, fmt.Errorf("%w: MCP secret exceeds limit", domain.ErrInvalid)
	}
	block, err := aes.NewCipher(k.key[:])
	if err != nil {
		return nil, nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, err
	}
	return nonce, aead.Seal(nil, nonce, plain, mcpAAD(server, kind)), nil
}

func (k *InstallationKey) openMCPMap(server domain.MCPServer, kind string, nonce, ciphertext []byte, dest any) error {
	block, err := aes.NewCipher(k.key[:])
	if err != nil {
		return err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	plain, err := aead.Open(nil, nonce, ciphertext, mcpAAD(server, kind))
	if err != nil {
		return domain.ErrKeyMismatch
	}
	defer zero(plain)
	if json.Unmarshal(plain, dest) != nil {
		return domain.ErrCorrupt
	}
	return nil
}

func mcpAAD(server domain.MCPServer, kind string) []byte {
	return []byte(fmt.Sprintf("meridian.mcp-server.v1\x00%s\x00%s\x00%s\x00%s\x00%d",
		server.ID, server.OwnerUserID, server.Name, kind, mcpEnvelopeVersion))
}

func validateMCPSecrets(secrets MCPSecrets) error {
	if len(secrets.Env) > domain.MaxMCPEnvEntries || len(secrets.Files) > domain.MaxMCPFileEntries {
		return fmt.Errorf("%w: too many MCP secrets", domain.ErrInvalid)
	}
	for key, value := range secrets.Env {
		if !domain.ValidMCPEnvKey(key) || value == "" || len(value) > domain.MaxMCPSecretBytes {
			return fmt.Errorf("%w: invalid MCP env secret", domain.ErrInvalid)
		}
	}
	for path, value := range secrets.Files {
		if !domain.ValidMCPMountPath(path) || len(value) == 0 || len(value) > domain.MaxMCPSecretBytes {
			return fmt.Errorf("%w: invalid MCP file secret", domain.ErrInvalid)
		}
	}
	return nil
}
