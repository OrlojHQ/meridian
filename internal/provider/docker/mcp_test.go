package docker

import (
	"context"
	"errors"
	"io"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestResolveImagePinsDigestAndLaunchRejectsTags(t *testing.T) {
	engine := &mcpFakeEngine{digests: []string{"ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("ab", 32)}}
	runtime, err := NewMCPRuntime(engine, Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := runtime.ResolveImage(context.Background(), "ghcr.io/example/mcp-mail:1.2.0", false)
	if err != nil || pinned != engine.digests[0] {
		t.Fatalf("resolve = %q, %v", pinned, err)
	}
	if _, err := runtime.Start(context.Background(), ports.MCPLaunch{
		InstanceID: "abc", Image: "ghcr.io/example/mcp-mail:1.2.0",
	}); err == nil {
		t.Fatal("unpinned image was launched")
	}
}

func TestStartScrubsSecretFilesWhenCreateFails(t *testing.T) {
	dir := t.TempDir()
	engine := &mcpFakeEngine{createErr: io.ErrClosedPipe}
	runtime, err := NewMCPRuntime(engine, Config{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	_, err = runtime.Start(context.Background(), ports.MCPLaunch{
		InstanceID: "abc",
		Image:      "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("ab", 32),
		Files:      map[string][]byte{"/secrets/token": []byte("super-secret")},
		Env:        map[string]string{"TOKEN": "super-secret"},
	})
	if err == nil {
		t.Fatal("expected create failure")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "mcp-secrets", "abc")); !os.IsNotExist(statErr) {
		t.Fatalf("secret dir left behind: %v", statErr)
	}
	if !engine.created || !strings.Contains(engine.seenEnv, "TOKEN=super-secret") {
		t.Fatal("env was not injected into the container create request")
	}
}

func TestResolveImageRefreshPullsACachedTag(t *testing.T) {
	old := "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("ab", 32)
	next := "ghcr.io/example/mcp-mail@sha256:" + strings.Repeat("cd", 32)
	engine := &mcpFakeEngine{digests: []string{old}, pulled: []string{next}}
	runtime, err := NewMCPRuntime(engine, Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := runtime.ResolveImage(context.Background(), "ghcr.io/example/mcp-mail:1.2.0", false)
	if err != nil || pinned != old || engine.pulls != 0 {
		t.Fatalf("cached = %q pulls %d err %v", pinned, engine.pulls, err)
	}
	pinned, err = runtime.ResolveImage(context.Background(), "ghcr.io/example/mcp-mail:1.2.0", true)
	if err != nil || pinned != next || engine.pulls != 1 {
		t.Fatalf("refreshed = %q pulls %d err %v", pinned, engine.pulls, err)
	}
}

func TestSecretFilesAreReadableByTheContainerUser(t *testing.T) {
	runtime, err := NewMCPRuntime(&mcpFakeEngine{}, Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	dir, mounts, err := runtime.materializeSecrets(ports.MCPLaunch{
		InstanceID: "abc",
		Files:      map[string][]byte{"/secrets/token": []byte("super-secret")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v %v", info.Mode().Perm(), err)
	}
	file, err := os.Stat(mounts[0].Source)
	if err != nil || file.Mode().Perm() != 0o444 {
		t.Fatalf("file mode = %v %v", file.Mode().Perm(), err)
	}
}

func TestCleanupOrphansRemovesLabeledContainers(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "mcp-secrets", "leftover"), 0o700); err != nil {
		t.Fatal(err)
	}
	engine := &mcpFakeEngine{listed: []string{"container-1"}}
	runtime, err := NewMCPRuntime(engine, Config{StateDir: dir, LabelPrefix: "io.orloj.meridian"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.CleanupOrphans(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(engine.removed) != 1 || engine.removed[0] != "container-1" {
		t.Fatalf("removed = %v", engine.removed)
	}
	if _, err := os.Stat(filepath.Join(dir, "mcp-secrets")); !os.IsNotExist(err) {
		t.Fatalf("secrets dir = %v", err)
	}
}

type mcpFakeEngine struct {
	digests   []string
	pulled    []string
	pulls     int
	pullBody  string
	createErr error
	created   bool
	seenEnv   string
	listed    []string
	removed   []string
}

func TestResolveImageFailsWhenPullStreamReportsAnError(t *testing.T) {
	engine := &mcpFakeEngine{
		pullBody: `{"errorDetail":{"message":"manifest unknown"},"error":"manifest unknown"}` + "\n",
	}
	runtime, err := NewMCPRuntime(engine, Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = runtime.ResolveImage(context.Background(), "ghcr.io/example/mcp-mail:1.2.0", true)
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("resolve = %v, want the pull stream error to fail the resolve", err)
	}
	if engine.pulls != 1 {
		t.Fatalf("pulls = %d", engine.pulls)
	}
}

func (e *mcpFakeEngine) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	return client.ImageInspectResult{InspectResponse: image.InspectResponse{
		RepoDigests: e.digests,
		Config:      &dockerspec.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{}},
	}}, nil
}

func (e *mcpFakeEngine) ImagePull(context.Context, string, client.ImagePullOptions) (client.ImagePullResponse, error) {
	e.pulls++
	if len(e.pulled) > 0 {
		e.digests = e.pulled
	}
	return fakePull{ReadCloser: io.NopCloser(strings.NewReader(e.pullBody))}, nil
}

func (e *mcpFakeEngine) ContainerCreate(_ context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	e.created = true
	if options.Config != nil {
		e.seenEnv = strings.Join(options.Config.Env, "\n")
	}
	if e.createErr != nil {
		return client.ContainerCreateResult{}, e.createErr
	}
	return client.ContainerCreateResult{ID: "created"}, nil
}

func (e *mcpFakeEngine) ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error) {
	return client.ContainerStartResult{}, nil
}

func (e *mcpFakeEngine) ContainerAttach(context.Context, string, client.ContainerAttachOptions) (client.ContainerAttachResult, error) {
	return client.ContainerAttachResult{}, nil
}

func (e *mcpFakeEngine) ContainerStop(context.Context, string, client.ContainerStopOptions) (client.ContainerStopResult, error) {
	return client.ContainerStopResult{}, nil
}

func (e *mcpFakeEngine) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	e.removed = append(e.removed, id)
	return client.ContainerRemoveResult{}, nil
}

func (e *mcpFakeEngine) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	result := client.ContainerListResult{}
	for _, id := range e.listed {
		result.Items = append(result.Items, container.Summary{
			ID:     id,
			Labels: map[string]string{"io.orloj.meridian.kind": mcpKind},
		})
	}
	return result, nil
}

type fakePull struct{ io.ReadCloser }

func (fakePull) JSONMessages(context.Context) iter.Seq2[jsonstream.Message, error] { return nil }
func (fakePull) Wait(context.Context) error                                        { return nil }
