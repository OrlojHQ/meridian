package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

type fakeEngine struct {
	mu           sync.Mutex
	inspectCalls int
	image        image.InspectResponse
	containers   map[string]container.InspectResponse
	networks     map[string]network.Inspect
	volumes      map[string]volume.Volume
	created      *client.ContainerCreateOptions
	volumeFails  int
	imageWait    <-chan struct{}
	missing      bool
	pulled       []string
	pullBody     client.ImagePullResponse
	pullErr      error
	// startExits makes ContainerStart leave the container exited, like a
	// Capsule that crashes on startup.
	startExits bool
	starts     int
	// createNetwork is attached to created containers so a test supervisor
	// answers them.
	createNetwork *container.NetworkSettings
	// renameErr fails a ContainerRename from the named container.
	renameErr map[string]error
	// images answers ImageInspect for specific references; others get image.
	images map[string]image.InspectResponse
	// removedImages records references ImageRemove deleted.
	removedImages []string
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		image:      image.InspectResponse{ID: "sha256:" + strings.Repeat("a", 64)},
		containers: make(map[string]container.InspectResponse),
		networks:   make(map[string]network.Inspect),
		volumes:    make(map[string]volume.Volume),
	}
}

func (e *fakeEngine) ImageInspect(ctx context.Context, reference string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if e.imageWait != nil {
		select {
		case <-e.imageWait:
		case <-ctx.Done():
			return client.ImageInspectResult{}, ctx.Err()
		}
	}
	if e.missing {
		return client.ImageInspectResult{}, errdefs.ErrNotFound
	}
	if found, ok := e.images[reference]; ok {
		return client.ImageInspectResult{InspectResponse: found}, nil
	}
	return client.ImageInspectResult{InspectResponse: e.image}, nil
}

type nopPull struct{}

func (nopPull) Read([]byte) (int, error) { return 0, io.EOF }
func (nopPull) Close() error             { return nil }
func (nopPull) JSONMessages(context.Context) iter.Seq2[jsonstream.Message, error] {
	return func(func(jsonstream.Message, error) bool) {}
}
func (nopPull) Wait(context.Context) error { return nil }

func (e *fakeEngine) ImagePull(_ context.Context, reference string, _ client.ImagePullOptions) (client.ImagePullResponse, error) {
	e.pulled = append(e.pulled, reference)
	if e.pullErr != nil {
		return nil, e.pullErr
	}
	e.missing = false
	if e.pullBody != nil {
		return e.pullBody, nil
	}
	return nopPull{}, nil
}
func (e *fakeEngine) VolumeInspect(_ context.Context, id string, _ client.VolumeInspectOptions) (client.VolumeInspectResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	value, ok := e.volumes[id]
	if !ok {
		return client.VolumeInspectResult{}, errdefs.ErrNotFound
	}
	return client.VolumeInspectResult{Volume: value}, nil
}
func (e *fakeEngine) VolumeCreate(_ context.Context, options client.VolumeCreateOptions) (client.VolumeCreateResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	value := volume.Volume{Name: options.Name, Labels: options.Labels}
	e.volumes[options.Name] = value
	return client.VolumeCreateResult{Volume: value}, nil
}
func (e *fakeEngine) VolumeRemove(_ context.Context, id string, _ client.VolumeRemoveOptions) (client.VolumeRemoveResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.volumeFails > 0 {
		e.volumeFails--
		return client.VolumeRemoveResult{}, errors.New("injected volume removal failure")
	}
	if _, ok := e.volumes[id]; !ok {
		return client.VolumeRemoveResult{}, errdefs.ErrNotFound
	}
	delete(e.volumes, id)
	return client.VolumeRemoveResult{}, nil
}
func (e *fakeEngine) NetworkInspect(_ context.Context, id string, _ client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	value, ok := e.networks[id]
	if !ok {
		return client.NetworkInspectResult{}, errdefs.ErrNotFound
	}
	return client.NetworkInspectResult{Network: value}, nil
}
func (e *fakeEngine) NetworkCreate(_ context.Context, name string, options client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	value := network.Inspect{Network: network.Network{Name: name, ID: name, Internal: options.Internal, Labels: options.Labels}}
	e.networks[name] = value
	return client.NetworkCreateResult{ID: name}, nil
}
func (e *fakeEngine) NetworkRemove(_ context.Context, id string, _ client.NetworkRemoveOptions) (client.NetworkRemoveResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.networks[id]; !ok {
		return client.NetworkRemoveResult{}, errdefs.ErrNotFound
	}
	delete(e.networks, id)
	return client.NetworkRemoveResult{}, nil
}
func (e *fakeEngine) ContainerInspect(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.inspectCalls++
	value, ok := e.containers[id]
	if !ok {
		return client.ContainerInspectResult{}, errdefs.ErrNotFound
	}
	return client.ContainerInspectResult{Container: value}, nil
}
func (e *fakeEngine) ContainerCreate(_ context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.created = &options
	e.containers[options.Name] = container.InspectResponse{
		ID: options.Name, Name: "/" + options.Name, Config: options.Config, HostConfig: options.HostConfig,
		State: &container.State{}, NetworkSettings: e.createNetwork,
	}
	return client.ContainerCreateResult{ID: options.Name}, nil
}
func (e *fakeEngine) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.starts++
	value := e.containers[id]
	if e.startExits {
		value.State.Running, value.State.Status, value.State.ExitCode = false, container.StateExited, 1
	} else {
		value.State.Running, value.State.Status, value.State.ExitCode = true, container.StateRunning, 0
	}
	e.containers[id] = value
	return client.ContainerStartResult{}, nil
}
func (e *fakeEngine) ContainerStop(_ context.Context, id string, _ client.ContainerStopOptions) (client.ContainerStopResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	value, ok := e.containers[id]
	if !ok {
		return client.ContainerStopResult{}, errdefs.ErrNotFound
	}
	value.State.Running, value.State.Paused, value.State.Status = false, false, container.StateExited
	e.containers[id] = value
	return client.ContainerStopResult{}, nil
}
func (e *fakeEngine) ContainerRename(_ context.Context, id string, options client.ContainerRenameOptions) (client.ContainerRenameResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.renameErr[id]; err != nil {
		return client.ContainerRenameResult{}, err
	}
	value, ok := e.containers[id]
	if !ok {
		return client.ContainerRenameResult{}, errdefs.ErrNotFound
	}
	if _, taken := e.containers[options.NewName]; taken {
		return client.ContainerRenameResult{}, errors.New("container name already in use")
	}
	delete(e.containers, id)
	value.ID = options.NewName
	e.containers[options.NewName] = value
	return client.ContainerRenameResult{}, nil
}
func (e *fakeEngine) ContainerPause(_ context.Context, id string, _ client.ContainerPauseOptions) (client.ContainerPauseResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	value := e.containers[id]
	value.State.Paused = true
	e.containers[id] = value
	return client.ContainerPauseResult{}, nil
}
func (e *fakeEngine) ContainerUnpause(_ context.Context, id string, _ client.ContainerUnpauseOptions) (client.ContainerUnpauseResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	value := e.containers[id]
	value.State.Paused = false
	e.containers[id] = value
	return client.ContainerUnpauseResult{}, nil
}
func (e *fakeEngine) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.containers[id]; !ok {
		return client.ContainerRemoveResult{}, errdefs.ErrNotFound
	}
	delete(e.containers, id)
	return client.ContainerRemoveResult{}, nil
}

// ImageRemove refuses to remove the only tag of an image a container still
// uses, as Docker does without Force.
func (e *fakeEngine) ImageRemove(_ context.Context, reference string, options client.ImageRemoveOptions) (client.ImageRemoveResult, error) {
	id := reference
	if found, ok := e.images[reference]; ok {
		id = found.ID
	}
	for _, existing := range e.containers {
		if existing.Config != nil && existing.Config.Image == id && !options.Force {
			return client.ImageRemoveResult{}, errdefs.ErrConflict
		}
	}
	e.removedImages = append(e.removedImages, reference)
	return client.ImageRemoveResult{}, nil
}

func testProvider(t *testing.T, engine *fakeEngine) *Provider {
	t.Helper()
	provider, err := NewWithEngine(Config{
		StateDir: t.TempDir(), Image: "fixture:tag",
		OperationTimeout: time.Second, SetupTimeout: time.Second,
	}, engine)
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func TestContainerRequestIsHardenedAndLoopbackOnly(t *testing.T) {
	engine := newFakeEngine()
	provider := testProvider(t, engine)
	names := provider.resourceNames("capsule-1")
	labels := provider.labels("capsule-1", "capsule", engine.image.ID)
	options := provider.ContainerCreateOptions(names, engine.image.ID, "secret-token", labels)

	if options.Config.User == "" || options.Config.User == "0" {
		t.Fatalf("container user = %q", options.Config.User)
	}
	if !options.HostConfig.ReadonlyRootfs || options.HostConfig.Privileged {
		t.Fatal("root filesystem or privilege hardening missing")
	}
	if len(options.HostConfig.CapDrop) != 1 || options.HostConfig.CapDrop[0] != "ALL" {
		t.Fatalf("capability drop = %#v", options.HostConfig.CapDrop)
	}
	if len(options.HostConfig.SecurityOpt) != 1 ||
		options.HostConfig.SecurityOpt[0] != "no-new-privileges:true" {
		t.Fatalf("security options = %#v", options.HostConfig.SecurityOpt)
	}
	if options.HostConfig.Memory == 0 || options.HostConfig.NanoCPUs == 0 ||
		options.HostConfig.PidsLimit == nil {
		t.Fatal("resource limits are missing")
	}
	if len(options.HostConfig.Binds) != 0 || len(options.HostConfig.Mounts) != 2 {
		t.Fatalf("mounts = %#v, binds = %#v", options.HostConfig.Mounts, options.HostConfig.Binds)
	}
	if tmp := options.HostConfig.Tmpfs["/tmp"]; !strings.Contains(tmp, "noexec") {
		t.Fatalf("/tmp tmpfs is not noexec: %q", tmp)
	}
	if _, ok := options.HostConfig.Tmpfs["/home/capsule"]; ok {
		t.Fatal("/home/capsule must be a persistent volume, not tmpfs")
	}
	if session := options.HostConfig.Tmpfs["/run/meridian-session"]; !strings.Contains(session, "exec") ||
		strings.Contains(session, "noexec") {
		t.Fatalf("ephemeral session tmpfs cannot run git helpers: %q", session)
	}
	mounted := options.HostConfig.Mounts[0]
	if mounted.Source != names.volume || mounted.Target != workspace ||
		strings.HasPrefix(mounted.Source, "/") {
		t.Fatalf("workspace mount = %#v", mounted)
	}
	homeMount := options.HostConfig.Mounts[1]
	if homeMount.Source != names.homeVolume || homeMount.Target != "/home/capsule" ||
		strings.HasPrefix(homeMount.Source, "/") {
		t.Fatalf("home mount = %#v", homeMount)
	}
	port := network.MustParsePort(protocolPort)
	bindings := options.HostConfig.PortBindings[port]
	if len(bindings) != 1 || bindings[0].HostIP != netip.MustParseAddr("127.0.0.1") ||
		bindings[0].HostPort != "" {
		t.Fatalf("port bindings = %#v", bindings)
	}
	if options.HostConfig.PidMode != "" || options.HostConfig.IpcMode != "" ||
		options.HostConfig.UTSMode != "" || len(options.HostConfig.Devices) != 0 {
		t.Fatal("host namespaces or devices were enabled")
	}
	for key, value := range options.Config.Labels {
		if strings.Contains(key, "token") || strings.Contains(value, "secret-token") {
			t.Fatalf("token leaked into label %q", key)
		}
	}
}

func TestCapsuleSpecOmitsClaudeLogin(t *testing.T) {
	const login = "sk-ant-claude-login-canary"
	engine := newFakeEngine()
	provider := testProvider(t, engine)
	names := provider.resourceNames("capsule-1")
	options := provider.ContainerCreateOptions(names, engine.image.ID, "supervisor-token", provider.labels("capsule-1", "capsule", engine.image.ID))
	raw, err := json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{login, "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("capsule spec contains %s", forbidden)
		}
	}
	if len(options.Config.Env) != 2 {
		t.Fatalf("env = %#v", options.Config.Env)
	}
	for _, env := range options.Config.Env {
		name, value, _ := strings.Cut(env, "=")
		switch name {
		case "MERIDIAN_CAPSULE_TOKEN":
			if value != "supervisor-token" {
				t.Fatalf("supervisor token = %q", value)
			}
		case "HOME":
			if value != "/home/capsule" {
				t.Fatalf("HOME = %q", value)
			}
		default:
			t.Fatalf("unexpected capsule env %s", name)
		}
	}
	if len(options.HostConfig.Mounts) != 2 ||
		options.HostConfig.Mounts[0].Type != "volume" || options.HostConfig.Mounts[0].Target != workspace ||
		options.HostConfig.Mounts[1].Type != "volume" || options.HostConfig.Mounts[1].Target != "/home/capsule" {
		t.Fatalf("mounts = %#v", options.HostConfig.Mounts)
	}
}

func TestImageResolutionRecordsImmutableIdentity(t *testing.T) {
	engine := newFakeEngine()
	provider := testProvider(t, engine)
	resolved, err := provider.resolveImage(context.Background(), "mutable:tag", nil)
	if err != nil || resolved != engine.image.ID {
		t.Fatalf("resolve = %q, %v", resolved, err)
	}
	engine.image.ID = "mutable:tag"
	if _, err := provider.resolveImage(context.Background(), "mutable:tag", nil); err == nil {
		t.Fatal("expected unresolved mutable image rejection")
	}
}

func TestRegistryImageIsPulledWhenMissing(t *testing.T) {
	engine := newFakeEngine()
	engine.missing = true
	provider := testProvider(t, engine)
	reference := "ghcr.io/orlojhq/meridian-capsule-opencode:v1.2.3"
	resolved, err := provider.resolveImage(context.Background(), reference, nil)
	if err != nil || resolved != engine.image.ID {
		t.Fatalf("resolve = %q, %v", resolved, err)
	}
	if len(engine.pulled) != 1 || engine.pulled[0] != reference {
		t.Fatalf("pulled = %#v", engine.pulled)
	}
}

func TestLocalImageIsNotPulledFromDockerHub(t *testing.T) {
	engine := newFakeEngine()
	engine.missing = true
	provider := testProvider(t, engine)
	_, err := provider.resolveImage(context.Background(), "meridian-capsule-opencode:dev", nil)
	var failure *domain.StartupFailure
	if !errors.As(err, &failure) || failure.Code != domain.PullImageNotFound || err.Error() != domain.PullImageNotFound.Message() {
		t.Fatalf("expected a classified missing local image, got %v", err)
	}
	if len(engine.pulled) != 0 {
		t.Fatalf("pulled = %#v", engine.pulled)
	}
}

func TestProviderLossIsBoundedByOperationTimeout(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.imageWait = make(chan struct{})
	provider, err := NewWithEngine(Config{
		StateDir: t.TempDir(), Image: "fixture:tag",
		OperationTimeout: 20 * time.Millisecond, SetupTimeout: time.Second,
	}, engine)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = provider.Create(context.Background(), ports.CreateCapsuleRequest{CapsuleID: "capsule-timeout"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Create error = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("provider timeout was not bounded: %s", elapsed)
	}
}

func TestTokenFilePermissionsAndRestartRecovery(t *testing.T) {
	directory := t.TempDir()
	first, err := newTokenStore(directory)
	if err != nil {
		t.Fatal(err)
	}
	token, err := first.loadOrCreate("capsule-1")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(first.path("capsule-1"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token permissions = %v, %v", info, err)
	}
	second, err := newTokenStore(directory)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := second.loadOrCreate("capsule-1")
	if err != nil || recovered != token {
		t.Fatalf("recovered token differs: %v", err)
	}
	if err := os.Remove(second.path("capsule-1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(directory, "elsewhere"), second.path("capsule-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := second.load("capsule-1"); err == nil {
		t.Fatal("expected token symlink rejection")
	}
}

func TestAdoptionOwnershipAndRetryablePartialCleanup(t *testing.T) {
	engine := newFakeEngine()
	provider := testProvider(t, engine)
	capsuleID := domain.CapsuleID("capsule-1")
	names := provider.resourceNames(capsuleID)
	containerLabels := provider.labels(capsuleID, "capsule", engine.image.ID)
	engine.containers[names.container] = container.InspectResponse{
		Config: &container.Config{Labels: containerLabels},
		State:  &container.State{Running: true},
	}
	engine.networks[names.network] = network.Inspect{
		Network: network.Network{Labels: provider.labels(capsuleID, "network", "")},
	}
	engine.volumes[names.volume] = volume.Volume{
		Name: names.volume, Labels: provider.labels(capsuleID, "workspace", ""),
	}
	engine.volumes["unrelated"] = volume.Volume{Name: "unrelated", Labels: map[string]string{"other": "true"}}
	if _, err := provider.tokens.loadOrCreate(capsuleID); err != nil {
		t.Fatal(err)
	}

	if err := provider.ensureVolume(context.Background(), names.volume, capsuleID, "workspace"); err != nil {
		t.Fatalf("owned volume adoption: %v", err)
	}
	engine.volumes[names.volume].Labels[provider.label(labelCapsule)] = "other-capsule"
	if err := provider.ensureVolume(context.Background(), names.volume, capsuleID, "workspace"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("mismatched adoption error = %v", err)
	}
	engine.volumes[names.volume].Labels[provider.label(labelCapsule)] = string(capsuleID)

	engine.volumeFails = 1
	if err := provider.Delete(context.Background(), names.container); err == nil {
		t.Fatal("expected partial cleanup failure")
	}
	if _, ok := engine.containers[names.container]; ok {
		t.Fatal("container survived partial cleanup")
	}
	if _, ok := engine.networks[names.network]; ok {
		t.Fatal("network survived partial cleanup")
	}
	if _, ok := engine.volumes[names.volume]; !ok {
		t.Fatal("failed volume cleanup was not retryable")
	}
	if err := provider.Delete(context.Background(), names.container); err != nil {
		t.Fatal(err)
	}
	if _, ok := engine.volumes[names.volume]; ok {
		t.Fatal("owned volume survived retry")
	}
	if _, ok := engine.volumes["unrelated"]; !ok {
		t.Fatal("unrelated resource was removed")
	}
	if _, err := provider.tokens.load(capsuleID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("token survived completed cleanup: %v", err)
	}
}

func TestRuntimeUsesProtectedLoopbackTransport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set(capsuleproto.VersionHeader, capsuleproto.Version)
		switch request.URL.Path {
		case "/v1/runs/native/events":
			query := request.URL.Query()
			switch {
			case query.Get("summary") != "1":
				http.Error(writer, "expected summary", http.StatusBadRequest)
			case query.Get("after") == "0":
				_, _ = writer.Write([]byte(`{"events":[{"sequence":2,"type":"output"}],"nextCursor":2,"gap":true,"more":true}`))
			case query.Get("after") == "2":
				_, _ = writer.Write([]byte(`{"events":[{"sequence":3,"type":"run.succeeded"}],"nextCursor":3}`))
			default:
				http.Error(writer, "invalid cursor", http.StatusBadRequest)
			}
		case "/v1/structured/sessions":
			_, _ = writer.Write([]byte(`{"runId":"structured-run","state":"Running","startedAt":"2026-01-01T00:00:00Z","pty":false,"cursor":0,"protocol":"meridian.adapter.v1","restartCount":0}`))
		case "/v1/structured/sessions/structured-run/events":
			_, _ = writer.Write([]byte(`{"events":[{"sequence":1,"frame":{"protocol":"meridian.adapter.v1","type":"status","status":"running","cursor":1}}],"nextCursor":1}`))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	engine := newFakeEngine()
	provider := testProvider(t, engine)
	capsuleID := domain.CapsuleID("capsule-structured")
	names := provider.resourceNames(capsuleID)
	engine.containers[names.container] = container.InspectResponse{
		Config: &container.Config{Labels: provider.labels(capsuleID, "capsule", engine.image.ID)},
		State:  &container.State{Running: true},
		NetworkSettings: &container.NetworkSettings{Ports: network.PortMap{
			network.MustParsePort(protocolPort): {{
				HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: endpoint.Port(),
			}},
		}},
	}
	if _, err := provider.tokens.loadOrCreate(capsuleID); err != nil {
		t.Fatal(err)
	}
	capabilities, err := provider.Capabilities(context.Background())
	if err != nil || !capabilities.Structured || !capabilities.Browse || !capabilities.Delivery {
		t.Fatalf("capabilities = %#v, %v", capabilities, err)
	}
	if capabilities.Isolation != domain.IsolationContainer {
		t.Fatalf("Docker isolation class = %q, want container", capabilities.Isolation)
	}
	native, err := provider.RunEvents(t.Context(), names.container, "native", 0)
	if err != nil || !native.Gap || native.NextCursor != 3 || len(native.Items) != 2 ||
		native.Items[0].Sequence != 2 || native.Items[1].Type != "run.succeeded" {
		t.Fatalf("native events = %#v, %v", native, err)
	}
	run, err := provider.StartStructured(context.Background(), ports.RuntimeStructuredStartRequest{
		ResourceID: names.container, RunID: "structured-run", Harness: "structured",
		Frame: adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindStart,
			ID: "start-1", SessionID: "session-1",
		},
	})
	if err != nil || !run.Structured || run.PTY {
		t.Fatalf("structured start = %#v, %v", run, err)
	}
	events, err := provider.StructuredEvents(
		context.Background(), names.container, "structured-run", 0,
	)
	if err != nil || len(events.Items) != 1 ||
		events.Items[0].Frame.Status != adapterproto.StatusRunning {
		t.Fatalf("structured events = %#v, %v", events, err)
	}
}

func TestDeleteByResourceIDRemovesResourcesOfAFailedCreate(t *testing.T) {
	engine := newFakeEngine()
	engine.startExits = true
	provider := testProvider(t, engine)
	capsuleID := domain.CapsuleID("capsule-failed-setup")
	if _, err := provider.Create(
		context.Background(), ports.CreateCapsuleRequest{CapsuleID: capsuleID},
	); err == nil {
		t.Fatal("expected Create to fail when the Capsule exits on start")
	}
	names := provider.resourceNames(capsuleID)
	if _, ok := engine.containers[names.container]; !ok {
		t.Fatal("failed Create left no container to clean up")
	}
	if err := provider.Delete(context.Background(), provider.ResourceID(capsuleID)); err != nil {
		t.Fatal(err)
	}
	if _, ok := engine.containers[names.container]; ok {
		t.Fatal("container survived delete")
	}
	if _, ok := engine.networks[names.network]; ok {
		t.Fatal("network survived delete")
	}
	if _, ok := engine.volumes[names.volume]; ok {
		t.Fatal("volume survived delete")
	}
	if _, err := provider.tokens.load(capsuleID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("token survived delete: %v", err)
	}
}

// The desktop app's explain_exit (desktop/src-tauri/src/sidecar.rs) matches
// this wording to tell the operator Docker isn't running; keep them in step.
func TestNewExplainsUnreachableDocker(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	host := "unix:///nonexistent/meridian-docker.sock"
	provider, err := New(Config{Host: host, StateDir: t.TempDir()})
	if err == nil {
		_ = provider.Close()
		t.Fatal("New succeeded against a missing Docker socket")
	}
	want := "cannot reach Docker at " + host + " (is Docker running? set --docker-host or DOCKER_HOST to override): "
	if !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("error = %q, want prefix %q", err, want)
	}
}

func TestDockerRuntimeClientCacheReuseAndInvalidation(t *testing.T) {
	ctx := context.Background()
	engine := newFakeEngine()
	provider := testProvider(t, engine)
	newStub := func(statusText string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(capsuleproto.VersionHeader, capsuleproto.Version)
			if r.URL.Path == capsuleproto.GitStatusPath {
				_ = json.NewEncoder(w).Encode(capsuleproto.GitResponse{Content: statusText})
				return
			}
			http.NotFound(w, r)
		}))
	}
	first := newStub("first-port")
	firstURL, _ := url.Parse(first.URL)
	capsuleID := domain.CapsuleID("capsule-cache")
	names := provider.resourceNames(capsuleID)
	if _, err := provider.tokens.loadOrCreate(capsuleID); err != nil {
		t.Fatal(err)
	}
	engine.containers[names.container] = container.InspectResponse{
		ID:     names.container,
		Config: &container.Config{Labels: provider.labels(capsuleID, "capsule", engine.image.ID)},
		State:  &container.State{Running: true, Status: container.StateRunning},
		NetworkSettings: &container.NetworkSettings{Ports: network.PortMap{
			network.MustParsePort(protocolPort): {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: firstURL.Port()}},
		}},
	}

	// First call misses cache -> 1 ContainerInspect.
	res, err := provider.GitStatus(ctx, names.container)
	if err != nil || res.Content != "first-port" {
		t.Fatalf("first GitStatus = %#v, %v", res, err)
	}
	if engine.inspectCalls != 1 {
		t.Fatalf("inspectCalls after first call = %d, want 1", engine.inspectCalls)
	}
	// Second call hits cache -> 0 additional ContainerInspect calls.
	res, err = provider.GitStatus(ctx, names.container)
	if err != nil || res.Content != "first-port" {
		t.Fatalf("second GitStatus = %#v, %v", res, err)
	}
	if engine.inspectCalls != 1 {
		t.Fatalf("inspectCalls after cached call = %d, want 1", engine.inspectCalls)
	}

	// Simulate container restart on a new host port: old listener closes,
	// transport error triggers cache invalidation + transparent refresh+retry.
	first.Close()
	second := newStub("second-port")
	defer second.Close()
	secondURL, _ := url.Parse(second.URL)
	c := engine.containers[names.container]
	c.NetworkSettings = &container.NetworkSettings{Ports: network.PortMap{
		network.MustParsePort(protocolPort): {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: secondURL.Port()}},
	}}
	engine.containers[names.container] = c

	res, err = provider.GitStatus(ctx, names.container)
	if err != nil || res.Content != "second-port" {
		t.Fatalf("post-restart GitStatus = %#v, %v", res, err)
	}
	if engine.inspectCalls != 2 {
		t.Fatalf("inspectCalls after transport refresh = %d, want 2", engine.inspectCalls)
	}

	// Pause invalidates cached runtimeClient immediately.
	if _, err := provider.Pause(ctx, names.container); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.GitStatus(ctx, names.container); !errors.Is(err, domain.ErrIllegalTransition) {
		t.Fatalf("paused GitStatus = %v, want ErrIllegalTransition", err)
	}
}
