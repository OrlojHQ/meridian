package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/screentunnel"
	"github.com/coder/websocket"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const (
	screenKind        = "screen"
	screenDefaultMem  = int64(1536 << 20) // 1.5 GiB
	screenDefaultCPU  = int64(2_000_000_000)
	screenDefaultPIDs = int64(256)
	screenStderrLimit = 8 << 10
)

// ForwardScreenPreviewHTTP implements ports.ScreenPreviewRuntime on Docker.
func (p *Provider) ForwardScreenPreviewHTTP(
	ctx context.Context,
	resourceID string,
	port uint16,
	request *http.Request,
) (ports.PreviewResponse, error) {
	var (
		status int
		header http.Header
		body   []byte
	)
	err := p.callRuntime(ctx, resourceID, false, func(supervisor *capsuleproto.Client) error {
		var callErr error
		status, header, body, callErr = supervisor.ForwardScreenPreviewHTTP(ctx, port, request)
		return callErr
	})
	if err != nil {
		return ports.PreviewResponse{}, err
	}
	return ports.PreviewResponse{StatusCode: status, Header: header, Body: body}, nil
}

// AttachScreenPreview implements ports.ScreenPreviewRuntime on Docker.
func (p *Provider) AttachScreenPreview(
	ctx context.Context,
	resourceID string,
	port uint16,
	path string,
	header http.Header,
) (ports.RuntimeAttachment, string, error) {
	connection, err := p.attachRuntime(ctx, resourceID, func(supervisor *capsuleproto.Client) (*websocket.Conn, error) {
		return supervisor.AttachScreenPreview(ctx, port, path, header)
	})
	if err != nil {
		return nil, "", err
	}
	return &attachment{connection: connection}, connection.Subprotocol(), nil
}

// screenEngine is the Docker surface a screen container needs.
type screenEngine interface {
	serviceEngine
	ContainerAttach(context.Context, string, client.ContainerAttachOptions) (client.ContainerAttachResult, error)
}

// ScreenRuntime implements ports.ScreenRuntime with Docker Engine (ADR 0078).
// A screen container has no network interface: meridiand attaches to its
// stdio before starting it, and the screen tunnel runs over that attach.
type ScreenRuntime struct {
	engine screenEngine
	config Config
}

// ScreenRuntime returns the Docker implementation of ports.ScreenRuntime.
func (p *Provider) ScreenRuntime() ports.ScreenRuntime {
	if p == nil || p.engine == nil {
		return nil
	}
	se, ok := p.engine.(screenEngine)
	if !ok {
		return nil
	}
	return &ScreenRuntime{engine: se, config: p.config}
}

func NewScreenRuntime(engine screenEngine, config Config) (*ScreenRuntime, error) {
	resolved, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	if engine == nil {
		return nil, fmt.Errorf("%w: Docker engine is required", domain.ErrInvalid)
	}
	return &ScreenRuntime{engine: engine, config: resolved}, nil
}

func (r *ScreenRuntime) ResolveImage(ctx context.Context, ref string, forcePull bool) (string, error) {
	return resolveDockerImageDigest(ctx, r.engine, r.config.SetupTimeout, ref, forcePull)
}

// ContainerCreateOptions builds hardened Docker options for meridian-screen (exported for tests).
func (r *ScreenRuntime) ContainerCreateOptions(launch ports.ScreenLaunch) client.ContainerCreateOptions {
	mem := launch.MemoryBytes
	if mem <= 0 {
		mem = screenDefaultMem
	}
	cpus := launch.NanoCPUs
	if cpus <= 0 {
		cpus = screenDefaultCPU
	}
	pids := launch.PIDs
	if pids <= 0 {
		pids = screenDefaultPIDs
	}
	init := true
	egress := launch.EgressMode
	if !egress.Valid() {
		egress = domain.ScreenEgressCapsuleOnly
	}

	labels := map[string]string{
		r.label(mcpLabelManaged): "true",
		r.label(mcpLabelKind):    screenKind,
		r.label(labelOwned):      "true",
		r.label(labelCapsule):    string(launch.CapsuleID),
		r.label("screen.owner"):  string(launch.OwnerUserID),
		r.label("screen.id"):     launch.InstanceID,
	}
	for k, v := range r.config.Labels {
		labels[k] = v
	}

	return client.ContainerCreateOptions{
		Name: r.containerName(launch.InstanceID),
		Config: &container.Config{
			User:         "10002:10002",
			Image:        launch.Image,
			Cmd:          []string{"serve", "--tunnel=stdio", "--egress=" + string(egress)},
			Env:          []string{"HOME=/home/screen"},
			Labels:       labels,
			OpenStdin:    true,
			StdinOnce:    false,
			AttachStdin:  true,
			AttachStdout: true,
			AttachStderr: true,
			Tty:          false,
		},
		HostConfig: &container.HostConfig{
			// No network interface at all: every byte in or out of the
			// screen, browser egress included, crosses the attached tunnel.
			NetworkMode:    container.NetworkMode("none"),
			ReadonlyRootfs: true,
			Privileged:     false,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			Init:           &init,
			Tmpfs: map[string]string{
				"/tmp":         "rw,noexec,nosuid,nodev,size=128m,mode=1777",
				"/home/screen": "rw,noexec,nosuid,nodev,size=64m,uid=10002,gid=10002,mode=0700",
				"/dev/shm":     "rw,noexec,nosuid,nodev,size=256m,mode=1777",
			},
			LogConfig: container.LogConfig{
				Type: "json-file", Config: map[string]string{"max-size": "1m", "max-file": "1"},
			},
			Resources: container.Resources{
				Memory: mem, MemorySwap: mem, NanoCPUs: cpus, PidsLimit: &pids,
			},
		},
	}
}

func (r *ScreenRuntime) Start(ctx context.Context, launch ports.ScreenLaunch) (ports.ScreenInstance, error) {
	if !validInstanceID(launch.InstanceID) {
		return ports.ScreenInstance{}, fmt.Errorf("%w: screen instance id is invalid", domain.ErrInvalid)
	}
	if !domain.ValidPinnedImage(launch.Image) {
		return ports.ScreenInstance{}, fmt.Errorf("%w: screen image must be digest-pinned", domain.ErrInvalid)
	}
	opts := r.ContainerCreateOptions(launch)

	cleanup := true
	defer func() {
		if cleanup {
			_ = r.Stop(context.Background(), launch.InstanceID)
		}
	}()

	created, err := r.engine.ContainerCreate(ctx, opts)
	if err != nil {
		return ports.ScreenInstance{}, fmt.Errorf("create screen container: %w", err)
	}
	attached, err := r.engine.ContainerAttach(ctx, created.ID, client.ContainerAttachOptions{
		Stream: true, Stdin: true, Stdout: true, Stderr: true,
	})
	if err != nil {
		return ports.ScreenInstance{}, fmt.Errorf("attach screen container: %w", err)
	}
	if _, err := r.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		attached.Close()
		diag := r.readStderr(context.Background(), opts.Name)
		if diag != "" {
			return ports.ScreenInstance{}, fmt.Errorf("start screen container: %w: %s", err, diag)
		}
		return ports.ScreenInstance{}, fmt.Errorf("start screen container: %w", err)
	}

	// Demultiplex the attach: stdout is the tunnel, stderr is diagnostics.
	tunnelReader, tunnelWriter := io.Pipe()
	go func() {
		_, err := stdcopy.StdCopy(tunnelWriter, io.Discard, attached.Reader)
		if err == nil {
			err = io.EOF
		}
		_ = tunnelWriter.CloseWithError(err)
	}()
	conn := &screentunnel.StreamConn{
		Reader: tunnelReader,
		Writer: attached.Conn,
		Closer: func() error {
			attached.Close()
			return tunnelReader.Close()
		},
	}

	cleanup = false
	return ports.ScreenInstance{
		InstanceID: launch.InstanceID,
		Conn:       conn,
		Close: func() error {
			_ = conn.Close()
			return r.Stop(context.Background(), launch.InstanceID)
		},
	}, nil
}

func (r *ScreenRuntime) Stop(ctx context.Context, instanceID string) error {
	if !validInstanceID(instanceID) {
		return fmt.Errorf("%w: screen instance id is invalid", domain.ErrInvalid)
	}
	cName := r.containerName(instanceID)
	timeout := 2
	_, _ = r.engine.ContainerStop(ctx, cName, client.ContainerStopOptions{Timeout: &timeout})
	_, rmErr := r.engine.ContainerRemove(ctx, cName, client.ContainerRemoveOptions{Force: true})
	if rmErr != nil && !errdefs.IsNotFound(rmErr) {
		return rmErr
	}
	return nil
}

// CleanupOrphans removes screen containers left by an earlier daemon, and
// the per-screen networks older releases created.
func (r *ScreenRuntime) CleanupOrphans(ctx context.Context) error {
	filters := make(client.Filters).
		Add("label", r.label(mcpLabelManaged)+"=true").
		Add("label", r.label(mcpLabelKind)+"="+screenKind)
	var errs []error
	listed, err := r.engine.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		errs = append(errs, fmt.Errorf("list screen containers: %w", err))
	} else {
		for _, item := range listed.Items {
			timeout := 2
			_, _ = r.engine.ContainerStop(ctx, item.ID, client.ContainerStopOptions{Timeout: &timeout})
			if _, rmErr := r.engine.ContainerRemove(ctx, item.ID, client.ContainerRemoveOptions{Force: true}); rmErr != nil && !errdefs.IsNotFound(rmErr) {
				errs = append(errs, rmErr)
			}
		}
	}
	nets, err := r.engine.NetworkList(ctx, client.NetworkListOptions{Filters: filters})
	if err != nil {
		errs = append(errs, fmt.Errorf("list screen networks: %w", err))
	} else {
		for _, item := range nets.Items {
			if _, rmErr := r.engine.NetworkRemove(ctx, item.ID, client.NetworkRemoveOptions{}); rmErr != nil && !errdefs.IsNotFound(rmErr) {
				errs = append(errs, rmErr)
			}
		}
	}
	return errors.Join(errs...)
}

func (r *ScreenRuntime) readStderr(ctx context.Context, name string) string {
	rc, err := r.engine.ContainerLogs(ctx, name, client.ContainerLogsOptions{ShowStderr: true, Tail: "20"})
	if err != nil {
		return ""
	}
	defer rc.Close()
	ring := mcpgateway.NewByteRing(screenStderrLimit)
	_, _ = stdcopy.StdCopy(io.Discard, ring, rc)
	return domain.BoundServiceFailure(ring.Text())
}

func (r *ScreenRuntime) containerName(instanceID string) string {
	return r.config.NamePrefix + "-screen-" + instanceID
}

func (r *ScreenRuntime) label(name string) string {
	return r.config.LabelPrefix + "." + name
}
