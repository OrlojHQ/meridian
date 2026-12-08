package docker

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

func TestDockerScreenContainerHardeningAndOrphanCleanup(t *testing.T) {
	eng := newFakeServiceEngine()
	rt, err := NewScreenRuntime(eng, Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	opts, netName := rt.ContainerCreateOptions(ports.ScreenLaunch{
		InstanceID:       "scr1",
		CapsuleID:        "cap-1",
		OwnerUserID:      domain.BootstrapOwnerID,
		Image:            "meridian-screen@sha256:" + strings.Repeat("a", 64),
		BearerToken:      strings.Repeat("t", 32),
		PreviewBridgeURL: "http://host.docker.internal:8080/screen-preview-bridge",
		PreviewToken:     strings.Repeat("p", 32),
		EgressMode:       domain.ScreenEgressPublic,
		EgressProxyURL:   "http://host.docker.internal:8082",
	})

	if opts.Config.User != "10002:10002" {
		t.Fatalf("expected non-root screen user 10002:10002, got %q", opts.Config.User)
	}
	if !opts.HostConfig.ReadonlyRootfs || opts.HostConfig.Privileged || !slices.Contains(opts.HostConfig.CapDrop, "ALL") {
		t.Fatalf("screen container not hardened: %+v", opts.HostConfig)
	}
	if _, ok := opts.HostConfig.Tmpfs["/dev/shm"]; !ok {
		t.Fatalf("expected bounded /dev/shm tmpfs, got %+v", opts.HostConfig.Tmpfs)
	}
	if string(opts.HostConfig.NetworkMode) != netName {
		t.Fatalf("expected internal screen network %q, got %q", netName, opts.HostConfig.NetworkMode)
	}
	if err := rt.CleanupOrphans(context.Background()); err != nil {
		t.Fatalf("CleanupOrphans: %v", err)
	}
}
