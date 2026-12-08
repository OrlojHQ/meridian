package docker

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

// fakeScreenEngine adds a stdio attach to the service engine fake. The
// container side of the attach frames its output like Docker does.
type fakeScreenEngine struct {
	*fakeServiceEngine
	containerSide net.Conn
	attachedTo    string
}

func (f *fakeScreenEngine) ContainerAttach(_ context.Context, id string, _ client.ContainerAttachOptions) (client.ContainerAttachResult, error) {
	stationSide, containerSide := net.Pipe()
	f.containerSide = containerSide
	f.attachedTo = id
	return client.ContainerAttachResult{HijackedResponse: client.NewHijackedResponse(stationSide, "")}, nil
}

func screenLaunch() ports.ScreenLaunch {
	return ports.ScreenLaunch{
		InstanceID:  "scr1",
		CapsuleID:   "cap-1",
		OwnerUserID: domain.BootstrapOwnerID,
		Image:       "meridian-screen@sha256:" + strings.Repeat("a", 64),
		EgressMode:  domain.ScreenEgressPublic,
	}
}

func TestDockerScreenContainerHardeningAndOrphanCleanup(t *testing.T) {
	eng := &fakeScreenEngine{fakeServiceEngine: newFakeServiceEngine()}
	rt, err := NewScreenRuntime(eng, Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	opts := rt.ContainerCreateOptions(screenLaunch())

	if opts.Config.User != "10002:10002" {
		t.Fatalf("expected non-root screen user 10002:10002, got %q", opts.Config.User)
	}
	if !opts.HostConfig.ReadonlyRootfs || opts.HostConfig.Privileged || !slices.Contains(opts.HostConfig.CapDrop, "ALL") {
		t.Fatalf("screen container not hardened: %+v", opts.HostConfig)
	}
	if opts.HostConfig.Init == nil || !*opts.HostConfig.Init {
		t.Fatal("expected an init process to reap the browser's children")
	}
	if _, ok := opts.HostConfig.Tmpfs["/dev/shm"]; !ok {
		t.Fatalf("expected bounded /dev/shm tmpfs, got %+v", opts.HostConfig.Tmpfs)
	}
	// The screen has no network: the tunnel over its stdio is its only channel.
	if string(opts.HostConfig.NetworkMode) != "none" {
		t.Fatalf("expected network mode none, got %q", opts.HostConfig.NetworkMode)
	}
	if len(opts.HostConfig.PortBindings) != 0 || len(opts.HostConfig.ExtraHosts) != 0 {
		t.Fatalf("screen container must publish no ports and reach no host: %+v", opts.HostConfig)
	}
	for _, env := range opts.Config.Env {
		if strings.HasPrefix(env, "MERIDIAN_") {
			t.Fatalf("screen container must carry no Meridian secrets or settings in env: %q", env)
		}
	}
	if !slices.Equal(opts.Config.Cmd, []string{"serve", "--tunnel=stdio", "--egress=public"}) {
		t.Fatalf("unexpected screen command: %q", opts.Config.Cmd)
	}
	if !opts.Config.AttachStdin || !opts.Config.OpenStdin || opts.Config.Tty {
		t.Fatalf("expected an attached, non-TTY stdin: %+v", opts.Config)
	}

	// An unknown egress mode fails closed to Capsule-only.
	launch := screenLaunch()
	launch.EgressMode = "everything"
	if cmd := rt.ContainerCreateOptions(launch).Config.Cmd; !slices.Contains(cmd, "--egress=capsule_only") {
		t.Fatalf("expected capsule_only for an unknown egress mode, got %q", cmd)
	}

	if err := rt.CleanupOrphans(context.Background()); err != nil {
		t.Fatalf("CleanupOrphans: %v", err)
	}
}

func TestDockerScreenStartTunnelsOverDemultiplexedStdio(t *testing.T) {
	eng := &fakeScreenEngine{fakeServiceEngine: newFakeServiceEngine()}
	rt, err := NewScreenRuntime(eng, Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	unpinned := screenLaunch()
	unpinned.Image = "meridian-screen:latest"
	if _, err := rt.Start(context.Background(), unpinned); err == nil {
		t.Fatal("expected an unpinned screen image to be refused")
	}

	inst, err := rt.Start(context.Background(), screenLaunch())
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() { _ = inst.Close() }()
	if eng.attachedTo == "" {
		t.Fatal("expected the runtime to attach to the container")
	}
	container := eng.containerSide
	_ = container.SetDeadline(time.Now().Add(5 * time.Second))

	// meridiand -> screen: raw bytes on stdin.
	go func() { _, _ = inst.Conn.Write([]byte("ping\n")) }()
	line, err := bufio.NewReader(container).ReadString('\n')
	if err != nil || line != "ping\n" {
		t.Fatalf("expected stdin to carry the tunnel, got %q (%v)", line, err)
	}

	// screen -> meridiand: stdout is the tunnel, stderr is dropped.
	go func() {
		_, _ = container.Write(stdFrame(stdcopy.Stderr, "diagnostic noise\n"))
		_, _ = container.Write(stdFrame(stdcopy.Stdout, "pong\n"))
	}()
	got := make([]byte, len("pong\n"))
	if _, err := io.ReadFull(inst.Conn, got); err != nil || string(got) != "pong\n" {
		t.Fatalf("expected stdout to carry the tunnel, got %q (%v)", got, err)
	}
}

// stdFrame frames payload the way Docker multiplexes a non-TTY attach.
func stdFrame(stream stdcopy.StdType, payload string) []byte {
	frame := make([]byte, 8, 8+len(payload))
	frame[0] = byte(stream)
	binary.BigEndian.PutUint32(frame[4:], uint32(len(payload)))
	return append(frame, payload...)
}
