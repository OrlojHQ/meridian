package docker

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/containerd/errdefs"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type fakeServiceEngine struct {
	*fakeEngine
	connected map[string][]string
	listed    []container.Summary
	netListed []network.Summary
}

func newFakeServiceEngine() *fakeServiceEngine {
	return &fakeServiceEngine{
		fakeEngine: newFakeEngine(),
		connected:  make(map[string][]string),
	}
}

func (f *fakeServiceEngine) NetworkConnect(_ context.Context, networkID string, options client.NetworkConnectOptions) (client.NetworkConnectResult, error) {
	f.connected[networkID] = append(f.connected[networkID], options.Container)
	return client.NetworkConnectResult{}, nil
}

func (f *fakeServiceEngine) NetworkList(_ context.Context, _ client.NetworkListOptions) (client.NetworkListResult, error) {
	return client.NetworkListResult{Items: f.netListed}, nil
}

func (f *fakeServiceEngine) ContainerList(_ context.Context, _ client.ContainerListOptions) (client.ContainerListResult, error) {
	var items []container.Summary
	for name, c := range f.containers {
		items = append(items, container.Summary{
			ID:     name,
			Names:  []string{"/" + name},
			Labels: c.Config.Labels,
		})
	}
	return client.ContainerListResult{Items: items}, nil
}

func (f *fakeServiceEngine) ContainerLogs(_ context.Context, _ string, _ client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func TestDockerServiceContainerHardeningPresets(t *testing.T) {
	eng := newFakeServiceEngine()
	provider, err := NewWithEngine(Config{StateDir: t.TempDir()}, eng)
	if err != nil {
		t.Fatal(err)
	}
	pinnedPG := "postgres@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	pgOpts, err := provider.ServiceContainerCreateOptions(context.Background(), "cap-1", ports.CapsuleServiceLaunch{
		Name:     "postgres",
		Preset:   domain.ServicePresetPostgres,
		Image:    pinnedPG,
		Port:     5432,
		MemoryMB: 512,
		Env:      map[string]string{"POSTGRES_USER": "meridian", "POSTGRES_DB": "meridian", "POSTGRES_PASSWORD": "pw"},
		InitSQL:  "CREATE EXTENSION IF NOT EXISTS pgcrypto;",
	})
	if err != nil {
		t.Fatalf("postgres opts: %v", err)
	}
	if pgOpts.Config.User != "70:70" {
		t.Fatalf("postgres user = %q, want 70:70", pgOpts.Config.User)
	}
	if !pgOpts.HostConfig.ReadonlyRootfs || pgOpts.HostConfig.Privileged || !slices.Contains(pgOpts.HostConfig.CapDrop, "ALL") {
		t.Fatalf("postgres container not hardened: %+v", pgOpts.HostConfig)
	}
	if len(pgOpts.HostConfig.PortBindings) != 0 {
		t.Fatalf("expected zero host port bindings, got %+v", pgOpts.HostConfig.PortBindings)
	}
	if _, ok := pgOpts.HostConfig.Tmpfs["/var/lib/postgresql/data"]; !ok {
		t.Fatalf("missing PGDATA tmpfs: %+v", pgOpts.HostConfig.Tmpfs)
	}
	if len(pgOpts.HostConfig.Mounts) != 1 || pgOpts.HostConfig.Mounts[0].Target != serviceInitMountTarget || !pgOpts.HostConfig.Mounts[0].ReadOnly {
		t.Fatalf("expected read-only init sql mount, got %+v", pgOpts.HostConfig.Mounts)
	}
	if _, statErr := os.Stat(pgOpts.HostConfig.Mounts[0].Source); statErr != nil {
		t.Fatalf("staged init sql missing: %v", statErr)
	}
	ep := pgOpts.NetworkingConfig.EndpointsConfig[provider.resourceNames("cap-1").servicesNetwork]
	if ep == nil || !slices.Contains(ep.Aliases, "postgres") {
		t.Fatalf("expected postgres network alias on internal services network, got %+v", pgOpts.NetworkingConfig)
	}

	pinnedRedis := "redis@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	redisOpts, err := provider.ServiceContainerCreateOptions(context.Background(), "cap-1", ports.CapsuleServiceLaunch{
		Name:   "redis",
		Preset: domain.ServicePresetRedis,
		Image:  pinnedRedis,
		Port:   6379,
	})
	if err != nil {
		t.Fatalf("redis opts: %v", err)
	}
	if redisOpts.Config.User != "999:999" || !slices.Contains(redisOpts.Config.Cmd, "redis-server") {
		t.Fatalf("unexpected redis launch: user=%q cmd=%v", redisOpts.Config.User, redisOpts.Config.Cmd)
	}
}

func TestServiceRuntimeResolveImageFailsWhenPullStreamReportsAnError(t *testing.T) {
	eng := newFakeServiceEngine()
	eng.missing = true
	eng.pullBody = pullStream{strings.NewReader(
		`{"errorDetail":{"message":"manifest unknown"},"error":"manifest unknown"}` + "\n",
	)}
	provider, err := NewWithEngine(Config{StateDir: t.TempDir()}, eng)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewServiceRuntime(provider, eng, provider.config, 4)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rt.ResolveImage(context.Background(), "ghcr.io/example/svc:1.0", false)
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("resolve = %v, want the pull stream error to fail the resolve", err)
	}
}

func TestDeleteRetryRemovesLeftoverServicesNetworkAndCompanions(t *testing.T) {
	eng := newFakeServiceEngine()
	provider, err := NewWithEngine(Config{StateDir: t.TempDir()}, eng)
	if err != nil {
		t.Fatal(err)
	}
	capsuleID := domain.CapsuleID("capsule-partial-delete")
	names := provider.resourceNames(capsuleID)
	// A failed Delete already removed the container, network, and volumes.
	// The services network and a companion are all that is left.
	eng.networks[names.servicesNetwork] = network.Inspect{Network: network.Network{
		Name:   names.servicesNetwork,
		ID:     names.servicesNetwork,
		Labels: provider.labels(capsuleID, servicesNetworkRole, ""),
	}}
	companion := serviceContainerName(names.container, "postgres")
	labels := provider.labels(capsuleID, serviceRole, "")
	labels[provider.label("service.name")] = "postgres"
	eng.containers[companion] = container.InspectResponse{
		ID:     companion,
		Name:   "/" + companion,
		Config: &container.Config{Labels: labels},
		State:  &container.State{Running: true, Status: container.StateRunning},
	}
	if err := provider.Delete(context.Background(), names.container); err != nil {
		t.Fatal(err)
	}
	if _, ok := eng.networks[names.servicesNetwork]; ok {
		t.Fatal("services network survived a delete retry")
	}
	if _, ok := eng.containers[companion]; ok {
		t.Fatal("companion container survived a delete retry")
	}
}

func TestDockerServicesNetworkIsInternalAndCleanedOnStopAndOrphanReap(t *testing.T) {
	eng := newFakeServiceEngine()
	provider, err := NewWithEngine(Config{StateDir: t.TempDir()}, eng)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewServiceRuntime(provider, eng, provider.config, 4)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	names := provider.resourceNames("cap-svc")
	if err := provider.ensureServicesNetwork(ctx, names.servicesNetwork, "cap-svc"); err != nil {
		t.Fatal(err)
	}
	netObj, err := eng.NetworkInspect(ctx, names.servicesNetwork, client.NetworkInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !netObj.Network.Internal {
		t.Fatal("expected services network to be internal=true (zero internet egress)")
	}

	pinned := "redis@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := provider.startSingleCompanion(ctx, names, "cap-svc", ports.CapsuleServiceLaunch{
		Name:   "redis",
		Preset: domain.ServicePresetRedis,
		Image:  pinned,
		Port:   6379,
	}); err != nil {
		t.Fatal(err)
	}
	svcName := serviceContainerName(names.container, "redis")
	if _, err := eng.ContainerInspect(ctx, svcName, client.ContainerInspectOptions{}); err != nil {
		t.Fatalf("expected companion container %s to exist: %v", svcName, err)
	}

	// Orphan cleanup should reap companion container because parent Capsule container does not exist.
	if err := rt.CleanupOrphanServices(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ContainerInspect(ctx, svcName, client.ContainerInspectOptions{}); !errdefs.IsNotFound(err) {
		t.Fatalf("expected orphan companion container to be removed, got %v", err)
	}
}

func TestCompanionUserRefusesRoot(t *testing.T) {
	for configured, want := range map[string]string{
		"":           nobodyUser,
		"root":       nobodyUser,
		"0":          nobodyUser,
		"0:0":        nobodyUser,
		"root:root":  nobodyUser,
		"0:1000":     nobodyUser,
		"1000:0":     nobodyUser,
		" 0 ":        nobodyUser,
		"admin":      nobodyUser,
		"1000:admin": nobodyUser,
		"00":         nobodyUser,
		"-1":         nobodyUser,
		"1000":       "1000",
		" 1000:1000": "1000:1000",
		"101:101":    "101:101",
	} {
		if got := companionUser(configured); got != want {
			t.Errorf("companionUser(%q) = %q, want %q", configured, got, want)
		}
	}
}

func TestDockerServicePresetsListenOnConfiguredPort(t *testing.T) {
	eng := newFakeServiceEngine()
	provider, err := NewWithEngine(Config{StateDir: t.TempDir()}, eng)
	if err != nil {
		t.Fatal(err)
	}
	pinned := "img@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for preset, want := range map[domain.ServicePreset][]string{
		domain.ServicePresetPostgres: {"-c", "port=15432"},
		domain.ServicePresetRedis:    {"--port", "15432"},
		domain.ServicePresetMinIO:    {"--address", ":15432"},
	} {
		opts, err := provider.ServiceContainerCreateOptions(context.Background(), "cap-1", ports.CapsuleServiceLaunch{
			Name: "svc", Preset: preset, Image: pinned, Port: 15432,
		})
		if err != nil {
			t.Fatal(err)
		}
		at := slices.Index(opts.Config.Cmd, want[1])
		if at < 1 || opts.Config.Cmd[at-1] != want[0] {
			t.Fatalf("%s command %v does not set port %v", preset, opts.Config.Cmd, want)
		}
		for path, options := range opts.HostConfig.Tmpfs {
			if !strings.Contains(options, "noexec") {
				t.Fatalf("%s tmpfs %s is executable: %s", preset, path, options)
			}
		}
	}
	if opts, _ := provider.ServiceContainerCreateOptions(context.Background(), "cap-1", ports.CapsuleServiceLaunch{
		Name: "svc", Preset: domain.ServicePresetMinIO, Image: pinned, Port: 9000,
	}); opts.Config.Cmd[len(opts.Config.Cmd)-1] != "/data" {
		t.Fatalf("minio flags must precede the data directory: %v", opts.Config.Cmd)
	}
}

func TestDockerCustomServiceRunsImageUserOnlyWhenNonRoot(t *testing.T) {
	eng := newFakeServiceEngine()
	pinned := "custom@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	eng.images = map[string]image.InspectResponse{pinned: {Config: &dockerspec.DockerOCIImageConfig{
		ImageConfig: ocispec.ImageConfig{User: "root:root"},
	}}}
	provider, err := NewWithEngine(Config{StateDir: t.TempDir()}, eng)
	if err != nil {
		t.Fatal(err)
	}
	opts, err := provider.ServiceContainerCreateOptions(context.Background(), "cap-1", ports.CapsuleServiceLaunch{
		Name: "api", Preset: domain.ServicePresetCustom, Image: pinned, Port: 8080,
	})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Config.User != nobodyUser {
		t.Fatalf("custom user = %q, want %q", opts.Config.User, nobodyUser)
	}
}

func TestDockerInitSQLRestagesOverReadOnlyCopy(t *testing.T) {
	eng := newFakeServiceEngine()
	provider, err := NewWithEngine(Config{StateDir: t.TempDir()}, eng)
	if err != nil {
		t.Fatal(err)
	}
	_, first, err := provider.stageInitSQL("meridian-x", "postgres", "SELECT 1;")
	if err != nil {
		t.Fatal(err)
	}
	_, second, err := provider.stageInitSQL("meridian-x", "postgres", "SELECT 2;")
	if err != nil {
		t.Fatalf("restage over read-only init sql: %v", err)
	}
	data, err := os.ReadFile(second)
	if err != nil || first != second || string(data) != "SELECT 2;" {
		t.Fatalf("restaged init sql = %q, %v", data, err)
	}
	info, err := os.Stat(second)
	if err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("init sql mode = %v, %v", info.Mode(), err)
	}
}

func TestDockerCompanionCapacityIsStationWide(t *testing.T) {
	eng := newFakeServiceEngine()
	provider, err := NewWithEngine(Config{StateDir: t.TempDir()}, eng)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewServiceRuntime(provider, eng, provider.config, 2); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pinned := "redis@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	launch := func(name string) []ports.CapsuleServiceLaunch {
		return []ports.CapsuleServiceLaunch{{Name: name, Preset: domain.ServicePresetRedis, Image: pinned, Port: 6379}}
	}
	if err := provider.startCompanionsWithinCapacity(ctx, provider.resourceNames("cap-a"), "cap-a", launch("redis")); err != nil {
		t.Fatal(err)
	}
	if err := provider.startCompanionsWithinCapacity(ctx, provider.resourceNames("cap-b"), "cap-b", launch("redis")); err != nil {
		t.Fatal(err)
	}
	// Restarting a Capsule's own service does not count against the limit.
	if err := provider.startCompanionsWithinCapacity(ctx, provider.resourceNames("cap-a"), "cap-a", launch("redis")); err != nil {
		t.Fatalf("restart of an existing companion: %v", err)
	}
	if err := provider.startCompanionsWithinCapacity(ctx, provider.resourceNames("cap-c"), "cap-c", launch("redis")); !errors.Is(err, domain.ErrResourceExhausted) {
		t.Fatalf("third Capsule companion: got %v, want ErrResourceExhausted", err)
	}
}
