package harnesssetup

import (
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"
)

var pinnedPackage = regexp.MustCompile(`^(?:@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*@[0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9.-]+)?$`)

func ValidPackage(value string) bool { return len(value) <= 256 && pinnedPackage.MatchString(value) }
func npxPackage(server any) (string, bool, error) {
	object, ok := server.(map[string]any)
	if !ok {
		return "", false, nil
	}
	var command string
	var args []any
	switch c := object["command"].(type) {
	case string:
		command = c
		args, _ = object["args"].([]any)
	case []any:
		if len(c) > 0 {
			command, _ = c[0].(string)
			args = c[1:]
		}
	}
	if command != "npx" && command != "/opt/meridian-node/bin/npx" {
		return "", false, nil
	}
	for len(args) > 0 {
		value, ok := args[0].(string)
		if !ok {
			return "", true, errors.New("invalid npx arguments")
		}
		if value == "--yes" || value == "-y" || value == "--offline" {
			args = args[1:]
			continue
		}
		if !ValidPackage(value) {
			return "", true, errors.New("npx requires an exact package@version")
		}
		return value, true, nil
	}
	return "", true, errors.New("npx requires a pinned package")
}
func DependenciesForFiles(files []File) ([]string, error) {
	unique := map[string]bool{}
	for _, file := range files {
		if !IsConfig(file.Path) {
			continue
		}
		config, err := parseConfig(file.Path, file.Content)
		if err != nil {
			return nil, err
		}
		object, _ := config.(map[string]any)
		for _, key := range []string{"mcp", "mcp_servers", "mcpServers"} {
			servers, _ := object[key].(map[string]any)
			for _, server := range servers {
				pkg, found, err := npxPackage(server)
				if err != nil {
					return nil, err
				}
				if found {
					unique[pkg] = true
				}
			}
		}
	}
	result := make([]string, 0, len(unique))
	for pkg := range unique {
		result = append(result, pkg)
	}
	sort.Strings(result)
	return result, nil
}

// OfflineNpx adds offline resolution only to imported npx tool definitions.
// Other npm commands in the user's development session retain normal behavior.
func OfflineNpx(p, content string) (string, error) {
	value, err := parseConfig(p, content)
	if err != nil {
		return "", err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return content, nil
	}
	for _, key := range []string{"mcp", "mcp_servers", "mcpServers"} {
		servers, _ := object[key].(map[string]any)
		for _, server := range servers {
			_, found, err := npxPackage(server)
			if err != nil {
				return "", err
			}
			if !found {
				continue
			}
			object := server.(map[string]any)
			if command, ok := object["command"].(string); ok && strings.Contains(command, "npx") {
				args, _ := object["args"].([]any)
				object["command"] = "/opt/meridian-node/bin/npx"
				object["args"] = append([]any{"--offline"}, args...)
			} else if args, ok := object["command"].([]any); ok {
				object["command"] = append([]any{"/opt/meridian-node/bin/npx", "--offline"}, args[1:]...)
			}
		}
	}
	return encodeConfig(p, object)
}

// LazyOptions wraps unauthenticated npx MCP servers with the in-Capsule
// lazy shim. Enabled is the Project opt-in. Home is the setup home the
// catalog files are written under.
type LazyOptions struct {
	Enabled bool
	Home    string
	Idle    time.Duration
}

// LazyNpx rewrites imported unauthenticated npx servers so they answer
// initialize and tools/list from a cached catalog and spawn on the first
// tool call. Authenticated servers, non-npx servers, and a disabled Project
// are left unchanged. A missing or stale catalog is the shim's fallback to
// a direct spawn; this function still points at the shim.
func LazyNpx(p, content string, opt LazyOptions) (string, error) {
	if !opt.Enabled {
		return content, nil
	}
	if opt.Idle <= 0 {
		opt.Idle = 5 * time.Minute
	}
	value, err := parseConfig(p, content)
	if err != nil {
		return "", err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return content, nil
	}
	home := opt.Home
	if home == "" {
		home = "/home/capsule"
	}
	changed := false
	for _, key := range []string{"mcp", "mcp_servers", "mcpServers"} {
		servers, _ := object[key].(map[string]any)
		for name, server := range servers {
			pkg, found, err := npxPackage(server)
			if err != nil {
				return "", err
			}
			if !found || !unauthenticatedMCP(server) || !validCatalogName(name) {
				continue
			}
			entry := server.(map[string]any)
			command := npxCommand(entry)
			if len(command) == 0 || pkg == "" {
				continue
			}
			catalog := home + "/.meridian-mcp-catalog/" + name + ".json"
			prefix := []any{"/usr/local/bin/meridian-mcp", "lazy", "--catalog", catalog, "--idle", opt.Idle.String(), "--"}
			if _, array := entry["command"].([]any); array {
				entry["command"] = append(prefix, command...)
				delete(entry, "args")
			} else {
				entry["command"] = "/usr/local/bin/meridian-mcp"
				entry["args"] = append(prefix[1:], command...)
			}
			changed = true
		}
	}
	if !changed {
		return content, nil
	}
	return encodeConfig(p, object)
}

func unauthenticatedMCP(server any) bool {
	object, ok := server.(map[string]any)
	if !ok {
		return false
	}
	if env, ok := object["env"].(map[string]any); ok && len(env) > 0 {
		return false
	}
	if env, ok := object["environment"].(map[string]any); ok && len(env) > 0 {
		return false
	}
	if headers, ok := object["headers"].(map[string]any); ok && len(headers) > 0 {
		return false
	}
	if raw, ok := object["url"].(string); ok && raw != "" {
		return false
	}
	return true
}

func validCatalogName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func npxCommand(object map[string]any) []any {
	switch command := object["command"].(type) {
	case string:
		args, _ := object["args"].([]any)
		out := make([]any, 0, 1+len(args))
		out = append(out, command)
		return append(out, args...)
	case []any:
		return append([]any{}, command...)
	default:
		return nil
	}
}
