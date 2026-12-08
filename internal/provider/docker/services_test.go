package docker

import (
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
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
	pgOpts, err := provider.ServiceContainerCreateOptions("cap-1", ports.CapsuleServiceLaunch{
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
	redisOpts, err := provider.ServiceContainerCreateOptions("cap-1", ports.CapsuleServiceLaunch{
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
