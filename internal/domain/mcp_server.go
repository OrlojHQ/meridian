package domain

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// MCP server limits (ADR 0075).
const (
	MaxMCPServersPerOwner = 32
	MaxMCPNameLen         = 48
	MaxMCPImageLen        = 512
	MaxMCPCommandArgs     = 16
	MaxMCPArgLen          = 256
	MaxMCPEnvEntries      = 32
	MaxMCPFileEntries     = 8
	MaxMCPSecretBytes     = 256 << 10
	MaxMCPCatalogBytes    = 1 << 20
	MaxMCPToolSchemaBytes = 64 << 10
	MaxMCPIdleTimeout     = 24 * time.Hour
)

// MCPServerID is one user-owned MCP server.
type MCPServerID string

// MCPToolPolicy is the operator's per-tool decision.
type MCPToolPolicy string

const (
	MCPToolAllow  MCPToolPolicy = "allow"
	MCPToolAsk    MCPToolPolicy = "ask"
	MCPToolHidden MCPToolPolicy = "hidden"
)

// Valid reports whether the policy is one of the three stored values.
func (p MCPToolPolicy) Valid() bool {
	switch p {
	case MCPToolAllow, MCPToolAsk, MCPToolHidden:
		return true
	default:
		return false
	}
}

// MCPServerRuntimeStatus is the live state of a warm container. It is not
// stored; the broker publishes it.
type MCPServerRuntimeStatus string

const (
	MCPStatusSleeping MCPServerRuntimeStatus = "sleeping"
	MCPStatusStarting MCPServerRuntimeStatus = "starting"
	MCPStatusWarm     MCPServerRuntimeStatus = "warm"
	MCPStatusError    MCPServerRuntimeStatus = "error"
)

// OAuth connection states for a Station MCP server (ADR 0076). Empty is
// disconnected. needs_reconnect means a refresh failed and the access token
// must not be injected until the operator connects again.
const (
	MCPOAuthConnected = "connected"
	MCPOAuthReconnect = "needs_reconnect"
)

// Valid reports whether status is one the broker publishes.
func (s MCPServerRuntimeStatus) Valid() bool {
	switch s {
	case MCPStatusSleeping, MCPStatusStarting, MCPStatusWarm, MCPStatusError:
		return true
	default:
		return false
	}
}

// MCPToolDefinition is one tool from a probe. InputSchema is the JSON Schema
// the harness needs for tools/list. It is not a secret.
type MCPToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// MCPResourceDefinition is one resource from a probe.
type MCPResourceDefinition struct {
	URI         string `json:"uri"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// MCPPromptDefinition is one prompt from a probe.
type MCPPromptDefinition struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// MCPCatalog is the last successful probe. An empty catalog has not been probed.
type MCPCatalog struct {
	ProtocolVersion string                  `json:"protocolVersion,omitempty"`
	ServerName      string                  `json:"serverName,omitempty"`
	ServerVersion   string                  `json:"serverVersion,omitempty"`
	Instructions    string                  `json:"instructions,omitempty"`
	Tools           []MCPToolDefinition     `json:"tools,omitempty"`
	Resources       []MCPResourceDefinition `json:"resources,omitempty"`
	Prompts         []MCPPromptDefinition   `json:"prompts,omitempty"`
}

// Empty reports whether a probe has stored anything.
func (c MCPCatalog) Empty() bool {
	return c.ProtocolVersion == "" && len(c.Tools) == 0 && len(c.Resources) == 0 && len(c.Prompts) == 0
}

// MCPServer is one operator-configured MCP server (ADR 0075).
// Ciphertext fields are the sealed env and file maps. List APIs do not return them.
type MCPServer struct {
	ID              MCPServerID
	OwnerUserID     UserID
	Name            string
	Image           string
	ResolvedImage   string
	Command         []string
	Args            []string
	IdleTimeout     time.Duration
	EnvelopeVersion uint16
	KEKID           string
	KEKVersion      uint32
	EnvNonce        []byte
	EnvCiphertext   []byte
	FilesNonce      []byte
	FilesCiphertext []byte
	Catalog         MCPCatalog
	CatalogProbedAt time.Time
	ToolPolicies    map[string]MCPToolPolicy
	// OAuth is the Station-brokered login for this server (ADR 0076).
	// Status is empty (disconnected), connected, or needs_reconnect.
	// The ciphertext is the sealed refresh and access tokens. List APIs
	// do not return it.
	OAuthStatus       string
	OAuthAuthorizeURL string
	OAuthTokenURL     string
	OAuthClientID     string
	OAuthScopes       string
	OAuthInjection    string
	OAuthKEKID        string
	OAuthKEKVersion   uint32
	OAuthNonce        []byte
	OAuthCiphertext   []byte
	OAuthExpiresAt    time.Time
	ResourceVersion   ResourceVersion
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// ProjectMCPServer authorizes one server for one Project.
type ProjectMCPServer struct {
	ProjectID       ProjectID
	MCPServerID     MCPServerID
	PolicyOverrides map[string]MCPToolPolicy
	CreatedAt       time.Time
}

// CapsuleMCPServer is the immutable pin recorded when a Capsule is created.
type CapsuleMCPServer struct {
	CapsuleID   CapsuleID
	MCPServerID MCPServerID
	ServerName  string
	CreatedAt   time.Time
}

// ReservedMCPServerName reports names that belong to Station built-in
// servers, such as Browser Screen's meridian-browser (ADR 0078). A user
// server may not take one: the built-in server would shadow it.
func ReservedMCPServerName(name string) bool {
	return name == ScreenMCPServerName
}

// ValidMCPServerName reports whether name matches [a-z0-9-]{1,48}.
func ValidMCPServerName(name string) bool {
	if name == "" || len(name) > MaxMCPNameLen {
		return false
	}
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// ValidMCPImageReference reports whether ref can be shown and resolved.
// It rejects whitespace, quotes, and path traversal. It does not require a digest.
func ValidMCPImageReference(ref string) bool {
	if ref == "" || len(ref) > MaxMCPImageLen {
		return false
	}
	if strings.ContainsAny(ref, " \t\r\n\\\"'`") || strings.Contains(ref, "..") {
		return false
	}
	if strings.HasPrefix(ref, "/") || strings.Contains(ref, "://") {
		return false
	}
	for _, r := range ref {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

// ValidPinnedImage reports whether ref is name@sha256:<64 hex> with no tag
// on the last path segment. A registry port (host:5000/name@sha256:…) is allowed.
func ValidPinnedImage(ref string) bool {
	name, digest, ok := strings.Cut(ref, "@sha256:")
	if !ok || !ValidMCPImageReference(name) || strings.Contains(name, "@") || len(digest) != 64 {
		return false
	}
	for _, r := range digest {
		if r < '0' || (r > '9' && r < 'a') || r > 'f' {
			return false
		}
	}
	last := name
	if i := strings.LastIndex(name, "/"); i >= 0 {
		last = name[i+1:]
	}
	return last != "" && !strings.Contains(last, ":")
}

// ValidMCPEnvKey reports whether key can be an environment variable name.
func ValidMCPEnvKey(key string) bool {
	if key == "" || len(key) > 128 {
		return false
	}
	for i, r := range key {
		if i == 0 && !(r == '_' || unicode.IsLetter(r)) {
			return false
		}
		if i > 0 && !(r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return false
		}
	}
	return true
}

// ValidMCPMountPath reports whether path is an absolute mount path inside the
// MCP container. It rejects the Docker socket, the workspace, and proc/sys/dev.
func ValidMCPMountPath(path string) bool {
	if path == "" || len(path) > 256 || !strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
		return false
	}
	if strings.ContainsAny(path, "\x00\r\n") || strings.HasSuffix(path, "/") {
		return false
	}
	switch path {
	case "/", "/proc", "/sys", "/dev", "/workspace", "/var/run/docker.sock", "/run/docker.sock":
		return false
	}
	if strings.HasPrefix(path, "/proc/") || strings.HasPrefix(path, "/sys/") || strings.HasPrefix(path, "/dev/") {
		return false
	}
	if strings.HasPrefix(path, "/workspace/") || strings.Contains(path, "docker.sock") {
		return false
	}
	return true
}

// EffectiveToolPolicy applies a Project override over the server policy.
// A tool with no policy is ask: it is listed and the harness still prompts,
// because a Station server is untrusted (ADR 0045, ADR 0075).
func EffectiveToolPolicy(server, overrides map[string]MCPToolPolicy, tool string) MCPToolPolicy {
	if overrides != nil {
		if policy, ok := overrides[tool]; ok && policy.Valid() {
			return policy
		}
	}
	if server != nil {
		if policy, ok := server[tool]; ok && policy.Valid() {
			return policy
		}
	}
	return MCPToolAsk
}

// Validate checks a stored server. It does not open the envelopes.
func (s MCPServer) Validate() error {
	if s.ID == "" || len(s.ID) > 128 || s.OwnerUserID == "" || !ValidMCPServerName(s.Name) ||
		!ValidMCPImageReference(s.Image) || !ValidPinnedImage(s.ResolvedImage) ||
		s.IdleTimeout < 0 || s.IdleTimeout > MaxMCPIdleTimeout ||
		s.ResourceVersion <= 0 || s.CreatedAt.IsZero() || s.UpdatedAt.IsZero() {
		return fmt.Errorf("%w: invalid MCP server", ErrInvalid)
	}
	if err := validateMCPArgs(s.Command); err != nil || validateMCPArgs(s.Args) != nil {
		return fmt.Errorf("%w: invalid MCP server command", ErrInvalid)
	}
	if err := validateToolPolicies(s.ToolPolicies); err != nil {
		return err
	}
	if err := s.validateOAuth(); err != nil {
		return err
	}
	sealed := len(s.EnvCiphertext) > 0 || len(s.FilesCiphertext) > 0
	if sealed {
		if s.EnvelopeVersion == 0 || s.KEKID == "" || s.KEKVersion == 0 {
			return fmt.Errorf("%w: invalid MCP server envelope", ErrInvalid)
		}
		if (len(s.EnvCiphertext) == 0) != (len(s.EnvNonce) == 0) ||
			(len(s.FilesCiphertext) == 0) != (len(s.FilesNonce) == 0) {
			return fmt.Errorf("%w: invalid MCP server envelope", ErrInvalid)
		}
	} else if s.EnvelopeVersion != 0 || s.KEKID != "" || len(s.EnvNonce) != 0 || len(s.FilesNonce) != 0 {
		return fmt.Errorf("%w: invalid MCP server envelope", ErrInvalid)
	}
	return nil
}

func (s MCPServer) validateOAuth() error {
	switch s.OAuthStatus {
	case "", MCPOAuthConnected, MCPOAuthReconnect:
	default:
		return fmt.Errorf("%w: invalid MCP OAuth status", ErrInvalid)
	}
	if s.OAuthStatus == "" {
		if s.OAuthAuthorizeURL != "" || s.OAuthTokenURL != "" || s.OAuthClientID != "" ||
			s.OAuthScopes != "" || s.OAuthInjection != "" || s.OAuthKEKID != "" ||
			s.OAuthKEKVersion != 0 || len(s.OAuthNonce) != 0 || len(s.OAuthCiphertext) != 0 ||
			!s.OAuthExpiresAt.IsZero() {
			return fmt.Errorf("%w: invalid MCP OAuth envelope", ErrInvalid)
		}
		return nil
	}
	if !validOAuthURL(s.OAuthAuthorizeURL) || !validOAuthURL(s.OAuthTokenURL) ||
		s.OAuthClientID == "" || len(s.OAuthClientID) > 256 || len(s.OAuthScopes) > 512 ||
		!ValidOAuthInjection(s.OAuthInjection) {
		return fmt.Errorf("%w: invalid MCP OAuth configuration", ErrInvalid)
	}
	if (len(s.OAuthCiphertext) == 0) != (len(s.OAuthNonce) == 0) {
		return fmt.Errorf("%w: invalid MCP OAuth envelope", ErrInvalid)
	}
	if s.OAuthStatus == MCPOAuthConnected && (len(s.OAuthCiphertext) == 0 || s.OAuthKEKID == "" || s.OAuthKEKVersion == 0) {
		return fmt.Errorf("%w: invalid MCP OAuth envelope", ErrInvalid)
	}
	return nil
}

// ValidOAuthInjection reports whether value is env:NAME or file:/absolute/path.
func ValidOAuthInjection(value string) bool {
	mode, target, ok := strings.Cut(value, ":")
	if !ok || target == "" {
		return false
	}
	switch mode {
	case "env":
		return ValidMCPEnvKey(target)
	case "file":
		return ValidMCPMountPath(target)
	default:
		return false
	}
}

func validOAuthURL(raw string) bool {
	if raw == "" || len(raw) > 512 || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	if strings.HasPrefix(raw, "https://") {
		return true
	}
	return strings.HasPrefix(raw, "http://127.0.0.1") || strings.HasPrefix(raw, "http://localhost")
}

func validateMCPArgs(args []string) error {
	if len(args) > MaxMCPCommandArgs {
		return fmt.Errorf("%w: too many MCP command arguments", ErrInvalid)
	}
	for _, arg := range args {
		if arg == "" || len(arg) > MaxMCPArgLen || strings.ContainsAny(arg, "\x00\r\n") {
			return fmt.Errorf("%w: invalid MCP command argument", ErrInvalid)
		}
	}
	return nil
}

func validateToolPolicies(policies map[string]MCPToolPolicy) error {
	if len(policies) > 256 {
		return fmt.Errorf("%w: too many MCP tool policies", ErrInvalid)
	}
	for name, policy := range policies {
		if !validToolName(name) || !policy.Valid() {
			return fmt.Errorf("%w: invalid MCP tool policy", ErrInvalid)
		}
	}
	return nil
}

func validToolName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

// ValidateCatalog checks a probe result before it is stored.
func ValidateCatalog(catalog MCPCatalog) error {
	encoded, err := json.Marshal(catalog)
	if err != nil {
		return fmt.Errorf("%w: invalid MCP catalog", ErrInvalid)
	}
	if len(encoded) > MaxMCPCatalogBytes {
		return fmt.Errorf("%w: MCP catalog exceeds limit", ErrInvalid)
	}
	seen := map[string]bool{}
	for _, tool := range catalog.Tools {
		if !validToolName(tool.Name) || seen[tool.Name] || len(tool.Description) > 4096 {
			return fmt.Errorf("%w: invalid MCP tool", ErrInvalid)
		}
		seen[tool.Name] = true
		if len(tool.InputSchema) > MaxMCPToolSchemaBytes {
			return fmt.Errorf("%w: MCP tool schema exceeds limit", ErrInvalid)
		}
		if len(tool.InputSchema) > 0 && !json.Valid(tool.InputSchema) {
			return fmt.Errorf("%w: MCP tool schema is not JSON", ErrInvalid)
		}
	}
	return nil
}
