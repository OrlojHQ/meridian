// Package serviceenv is the environment variable policy for companion service
// variables injected into a Capsule (ADR 0077). Both meridiand validation and
// capsuled enforcement use it, so the two cannot drift apart.
package serviceenv

import "strings"

// blockedNames are variables that change how processes load code, find
// binaries, reach the network, or authenticate. A companion service must never
// set them in a Capsule process.
var blockedNames = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"PWD": true, "OLDPWD": true, "IFS": true, "ENV": true, "BASH_ENV": true,
	"CDPATH": true, "PS4": true, "PROMPT_COMMAND": true, "TMPDIR": true,
	"TERM": true, "EDITOR": true, "VISUAL": true, "PAGER": true,
	"SSH_ASKPASS": true, "SSH_AUTH_SOCK": true, "GH_TOKEN": true, "GITHUB_TOKEN": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
	"FTP_PROXY": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
	"CURL_CA_BUNDLE": true, "REQUESTS_CA_BUNDLE": true, "NODE_EXTRA_CA_CERTS": true,
	"NODE_OPTIONS": true, "NODE_PATH": true, "PYTHONPATH": true, "PYTHONSTARTUP": true,
	"PYTHONHOME": true, "PERL5OPT": true, "PERL5LIB": true, "RUBYOPT": true,
	"RUBYLIB": true, "JAVA_TOOL_OPTIONS": true, "_JAVA_OPTIONS": true,
	"KUBECONFIG": true, "XDG_CONFIG_HOME": true, "XDG_RUNTIME_DIR": true,
}

// blockedPrefixes cover whole families: the reserved Meridian namespace,
// dynamic loader controls, Docker engine access, and Git behaviour.
var blockedPrefixes = []string{
	"MERIDIAN_", "LD_", "DYLD_", "DOCKER_", "GIT_", "BASH_FUNC_",
}

// Blocked reports whether name must not be injected into a Capsule as a
// companion service variable. The check ignores case: proxies and some
// loaders honour lowercase spellings too.
func Blocked(name string) bool {
	upper := strings.ToUpper(name)
	if upper == "MERIDIAN" || blockedNames[upper] {
		return true
	}
	for _, prefix := range blockedPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// ValidName reports whether name is a portable POSIX variable name.
func ValidName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i, r := range name {
		alpha := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_'
		if i == 0 && !alpha {
			return false
		}
		if !alpha && !(r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}
