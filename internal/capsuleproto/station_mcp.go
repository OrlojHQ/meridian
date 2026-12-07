package capsuleproto

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// StationMCPServer is one pinned Station MCP server (ADR 0075).
type StationMCPServer struct {
	Name string `json:"name"`
}

// StationMCPDelivery is the lease and server list for one Capsule session.
// The lease is a gateway credential, not an MCP secret.
type StationMCPDelivery struct {
	GatewayURL string             `json:"gatewayUrl"`
	Lease      string             `json:"lease,omitempty"`
	CA         string             `json:"ca,omitempty"`
	Servers    []StationMCPServer `json:"servers"`
}

func (d *StationMCPDelivery) wipe() {
	if d == nil {
		return
	}
	d.Lease = ""
}

// prepareStationMCP writes the gateway lease outside the workspace and records
// how the harness should reach each pinned server.
func (s *Server) prepareStationMCP(delivery *StationMCPDelivery, harness string, env map[string]string) (map[string]string, error) {
	if delivery == nil || len(delivery.Servers) == 0 {
		return env, nil
	}
	if env == nil {
		env = map[string]string{}
	}
	env["MERIDIAN_MCP_GATEWAY_URL"] = strings.TrimRight(delivery.GatewayURL, "/")
	dir := s.config.NotesBase
	if dir == "" {
		dir = s.config.SessionDir
	}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		path := filepath.Join(dir, "mcp-lease")
		if err := os.WriteFile(path, []byte(delivery.Lease), 0o600); err != nil {
			return nil, err
		}
		env["MERIDIAN_MCP_LEASE_FILE"] = path
	} else if delivery.Lease != "" {
		env["MERIDIAN_MCP_LEASE"] = delivery.Lease
	}
	if delivery.CA != "" && env["SSL_CERT_FILE"] == "" && s.config.HarnessHome != "" {
		// Reuse the provider gateway trust bundle path even when no model
		// connection is active (ADR 0037, ADR 0075).
		root, err := os.OpenRoot(s.config.HarnessHome)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		if err := trustGatewayCA(root, s.config.HarnessHome, delivery.CA, env); err != nil {
			return nil, err
		}
	}
	if err := s.mergeNativeMCP(harness, delivery); err != nil {
		return nil, err
	}
	return env, nil
}

func injectUntrustedMCP(args []string, delivery *StationMCPDelivery) []string {
	if delivery == nil || len(delivery.Servers) == 0 {
		return args
	}
	var flags []string
	for _, server := range delivery.Servers {
		if server.Name == "" {
			continue
		}
		flags = append(flags, "--untrusted-mcp-server", server.Name+"=/usr/local/bin/meridian-mcp,stdio,"+server.Name)
	}
	if len(flags) == 0 {
		return args
	}
	for i, arg := range args {
		if arg == "--" {
			out := append([]string{}, args[:i]...)
			out = append(out, flags...)
			return append(out, args[i:]...)
		}
	}
	return append(args, flags...)
}

// mergeNativeMCP adds Station servers to a native harness config in the
// private home. It only adds entries and does not touch /workspace.
func (s *Server) mergeNativeMCP(harness string, delivery *StationMCPDelivery) error {
	home := s.config.HarnessHome
	if home == "" || strings.HasSuffix(harness, "-structured") {
		return nil
	}
	switch strings.TrimSuffix(harness, "-structured") {
	case "claude":
		return mergeJSONMCP(filepath.Join(home, ".claude.json"), delivery)
	case "codex":
		return mergeJSONMCP(filepath.Join(home, ".meridian", "codex-mcp.json"), delivery)
	default:
		return mergeJSONMCP(filepath.Join(home, ".meridian", "mcp-servers.json"), delivery)
	}
}

func mergeJSONMCP(path string, delivery *StationMCPDelivery) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	config := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
		if json.Unmarshal(raw, &config) != nil {
			config = map[string]any{}
		}
	}
	servers, _ := config["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	for _, server := range delivery.Servers {
		servers[server.Name] = map[string]any{
			"command": "/usr/local/bin/meridian-mcp",
			"args":    []string{"stdio", server.Name},
		}
	}
	config["mcpServers"] = servers
	encoded, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, encoded, 0o600)
}
