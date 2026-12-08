package agentsandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/OrlojHQ/meridian/internal/dialpolicy"
	"github.com/OrlojHQ/meridian/internal/domain"
)

// resolveRegistryDigest asks a registry for the immutable digest of a tag.
// Response bodies are discarded. A token from a bearer challenge is used once
// and is not included in errors.
func resolveRegistryDigest(ctx context.Context, client *http.Client, ref string) (string, error) {
	if client == nil {
		client = dialpolicy.PublicClient()
	}
	host, repo, tag, err := splitImageRef(ref)
	if err != nil {
		return "", err
	}
	endpoint := "https://" + registryAPIHost(host) + "/v2/" + repo + "/manifests/" + tag
	digest, challenge, status, err := registryManifestDigest(ctx, client, endpoint, "")
	if err != nil {
		return "", err
	}
	if digest == "" && status == http.StatusUnauthorized && challenge != "" {
		token, err := registryBearer(ctx, client, challenge)
		if err != nil {
			return "", fmt.Errorf("%w: registry authentication is required; pin the image as name@sha256:…", domain.ErrInvalid)
		}
		digest, _, status, err = registryManifestDigest(ctx, client, endpoint, token)
		if err != nil {
			return "", err
		}
	}
	if !validDigest(digest) {
		if status == http.StatusUnauthorized {
			return "", fmt.Errorf("%w: registry authentication is required; pin the image as name@sha256:…", domain.ErrInvalid)
		}
		return "", fmt.Errorf("%w: registry did not return an image digest", domain.ErrInvalid)
	}
	return pinnedName(host, repo, digest), nil
}

func registryManifestDigest(ctx context.Context, client *http.Client, endpoint, token string) (digest, challenge string, status int, err error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", 0, fmt.Errorf("%w: image reference is invalid", domain.ErrInvalid)
	}
	request.Header.Set("Accept", strings.Join([]string{
		"application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.v2+json",
		"application/vnd.docker.distribution.manifest.list.v2+json",
		"application/vnd.oci.image.index.v1+json",
	}, ", "))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(request)
	if err != nil {
		return "", "", 0, fmt.Errorf("%w: registry did not return an image digest", domain.ErrInvalid)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	if response.StatusCode == http.StatusUnauthorized {
		return "", response.Header.Get("Www-Authenticate"), response.StatusCode, nil
	}
	if response.StatusCode != http.StatusOK {
		return "", "", response.StatusCode, nil
	}
	return response.Header.Get("Docker-Content-Digest"), "", response.StatusCode, nil
}

func registryBearer(ctx context.Context, client *http.Client, header string) (string, error) {
	if len(header) < len("bearer ") || !strings.EqualFold(header[:len("bearer ")], "bearer ") {
		return "", fmt.Errorf("%w: registry authentication is required", domain.ErrInvalid)
	}
	fields := map[string]string{}
	for _, part := range strings.Split(header[len("bearer "):], ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		fields[strings.ToLower(key)] = strings.Trim(value, `"`)
	}
	realm := fields["realm"]
	parsed, err := url.Parse(realm)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", fmt.Errorf("%w: registry authentication is required", domain.ErrInvalid)
	}
	query := parsed.Query()
	if fields["service"] != "" {
		query.Set("service", fields["service"])
	}
	if fields["scope"] != "" {
		query.Set("scope", fields["scope"])
	}
	parsed.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", fmt.Errorf("%w: registry authentication is required", domain.ErrInvalid)
	}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("%w: registry authentication is required", domain.ErrInvalid)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 16<<10))
	if err != nil || response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: registry authentication is required", domain.ErrInvalid)
	}
	var payload struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return "", fmt.Errorf("%w: registry authentication is required", domain.ErrInvalid)
	}
	if payload.Token != "" {
		return payload.Token, nil
	}
	return payload.AccessToken, nil
}

func splitImageRef(ref string) (host, repo, tag string, err error) {
	if strings.Contains(ref, "@") || !domain.ValidMCPImageReference(ref) {
		return "", "", "", fmt.Errorf("%w: image reference is invalid", domain.ErrInvalid)
	}
	name := ref
	tag = "latest"
	if slash := strings.LastIndex(name, "/"); slash >= 0 {
		if colon := strings.LastIndex(name[slash+1:], ":"); colon >= 0 {
			tag = name[slash+1+colon+1:]
			name = name[:slash+1+colon]
		}
	} else if colon := strings.LastIndex(name, ":"); colon > 0 {
		tag = name[colon+1:]
		name = name[:colon]
	}
	if tag == "" {
		return "", "", "", fmt.Errorf("%w: image reference is invalid", domain.ErrInvalid)
	}
	switch {
	case !strings.Contains(name, "/"):
		return "docker.io", "library/" + name, tag, nil
	case firstIsRegistry(name):
		host, repo, _ = strings.Cut(name, "/")
		return host, repo, tag, nil
	default:
		return "docker.io", name, tag, nil
	}
}

func firstIsRegistry(name string) bool {
	first, _, _ := strings.Cut(name, "/")
	return strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost"
}

// registryAPIHost is the host that serves the registry HTTP API. Docker Hub
// accepts image names as docker.io but serves the API at registry-1.docker.io.
func registryAPIHost(host string) string {
	if host == "docker.io" {
		return "registry-1.docker.io"
	}
	return host
}

func pinnedName(host, repo, digest string) string {
	if host == "docker.io" {
		repo = strings.TrimPrefix(repo, "library/")
		return repo + "@" + digest
	}
	return host + "/" + repo + "@" + digest
}

func validDigest(digest string) bool {
	hex, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(hex) != 64 {
		return false
	}
	for _, r := range hex {
		if r < '0' || (r > '9' && r < 'a') || r > 'f' {
			return false
		}
	}
	return true
}
