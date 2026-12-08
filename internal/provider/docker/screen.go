package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/coder/websocket"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

const (
	screenKind        = "screen"
	screenPort        = "7790/tcp"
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

// ScreenRuntime implements ports.ScreenRuntime with Docker Engine (ADR 0078).
type ScreenRuntime struct {
	engine      serviceEngine
	config      Config
	gatewayHost string
}

// ScreenRuntime returns the Docker implementation of ports.ScreenRuntime.
func (p *Provider) ScreenRuntime() ports.ScreenRuntime {
	if p == nil || p.engine == nil {
		return nil
	}
	se, ok := p.engine.(serviceEngine)
	if !ok {
		return nil
	}
	return &ScreenRuntime{
		engine:      se,
		config:      p.config,
		gatewayHost: p.gatewayHost,
	}
}

func NewScreenRuntime(engine serviceEngine, config Config) (*ScreenRuntime, error) {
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
func (r *ScreenRuntime) ContainerCreateOptions(launch ports.ScreenLaunch) (client.ContainerCreateOptions, string) {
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
	port := network.MustParsePort(screenPort)
	netName := r.networkName(launch.InstanceID)
	containerName := r.containerName(launch.InstanceID)

	env := []string{
		"MERIDIAN_SCREEN_TOKEN=" + launch.BearerToken,
		"MERIDIAN_SCREEN_EGRESS=" + string(launch.EgressMode),
		"HOME=/home/screen",
	}
	if launch.PreviewBridgeURL != "" {
		env = append(env, "MERIDIAN_PREVIEW_BRIDGE_URL="+launch.PreviewBridgeURL)
	}
	if launch.PreviewToken != "" {
		env = append(env, "MERIDIAN_PREVIEW_BRIDGE_TOKEN="+launch.PreviewToken)
	}
	if launch.EgressMode != domain.ScreenEgressCapsuleOnly && launch.EgressProxyURL != "" {
		env = append(env, "MERIDIAN_SCREEN_EGRESS_PROXY="+launch.EgressProxyURL)
	}

	extraHosts := []string{"host.docker.internal:host-gateway"}
	if r.gatewayHost != "" {
		extraHosts = append(extraHosts, r.gatewayHost)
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

	opts := client.ContainerCreateOptions{
		Name: containerName,
		Config: &container.Config{
			User:         "10002:10002",
			Image:        launch.Image,
			Env:          env,
			ExposedPorts: network.PortSet{port: {}},
			Labels:       labels,
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    container.NetworkMode(netName),
			ExtraHosts:     extraHosts,
			PortBindings:   network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1")}}},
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
		NetworkingConfig: &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{netName: {}},
		},
	}
	return opts, netName
}

func (r *ScreenRuntime) Start(ctx context.Context, launch ports.ScreenLaunch) (ports.ScreenInstance, error) {
	if !validInstanceID(launch.InstanceID) {
		return ports.ScreenInstance{}, fmt.Errorf("%w: screen instance id is invalid", domain.ErrInvalid)
	}
	if strings.TrimSpace(launch.Image) == "" || len(launch.BearerToken) < 32 {
		return ports.ScreenInstance{}, fmt.Errorf("%w: screen launch config is invalid", domain.ErrInvalid)
	}
	opts, netName := r.ContainerCreateOptions(launch)
	netLabels := map[string]string{
		r.label(mcpLabelManaged): "true",
		r.label(mcpLabelKind):    screenKind,
		r.label(labelOwned):      "true",
		r.label(labelCapsule):    string(launch.CapsuleID),
	}
	if _, err := r.engine.NetworkCreate(ctx, netName, client.NetworkCreateOptions{
		Driver:   "bridge",
		Internal: true,
		Labels:   netLabels,
	}); err != nil && !strings.Contains(strings.ToLower(err.Error()), "already exists") {
		return ports.ScreenInstance{}, fmt.Errorf("create screen internal network: %w", err)
	}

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
	if _, err := r.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return ports.ScreenInstance{}, fmt.Errorf("start screen container: %w", err)
	}

	baseURL, err := r.waitForScreenHealth(ctx, opts.Name)
	if err != nil {
		diag := r.readStderr(context.Background(), opts.Name)
		if diag != "" {
			return ports.ScreenInstance{}, fmt.Errorf("screen container failed to become healthy: %s", diag)
		}
		return ports.ScreenInstance{}, err
	}

	cleanup = false
	httpClient := &http.Client{Timeout: 30 * time.Second}
	return ports.ScreenInstance{
		InstanceID: launch.InstanceID,
		BaseURL:    baseURL,
		Token:      launch.BearerToken,
		HTTPClient: httpClient,
		Close: func() error {
			return r.Stop(context.Background(), launch.InstanceID)
		},
	}, nil
}

func (r *ScreenRuntime) waitForScreenHealth(ctx context.Context, containerName string) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	hc := &http.Client{Timeout: 2 * time.Second}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		insp, err := r.engine.ContainerInspect(waitCtx, containerName, client.ContainerInspectOptions{})
		if err != nil {
			return "", err
		}
		if insp.Container.State != nil && !insp.Container.State.Running {
			return "", fmt.Errorf("screen container exited (%d)", insp.Container.State.ExitCode)
		}
		if insp.Container.NetworkSettings != nil {
			bindings := insp.Container.NetworkSettings.Ports[network.MustParsePort(screenPort)]
			if len(bindings) > 0 && bindings[0].HostPort != "" {
				baseURL := "http://127.0.0.1:" + bindings[0].HostPort
				req, _ := http.NewRequestWithContext(waitCtx, http.MethodGet, baseURL+"/healthz", nil)
				if resp, err := hc.Do(req); err == nil {
					_ = resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						return baseURL, nil
					}
				}
			}
		}
		select {
		case <-waitCtx.Done():
			return "", fmt.Errorf("screen supervisor did not become healthy: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (r *ScreenRuntime) Stop(ctx context.Context, instanceID string) error {
	if !validInstanceID(instanceID) {
		return fmt.Errorf("%w: screen instance id is invalid", domain.ErrInvalid)
	}
	cName := r.containerName(instanceID)
	nName := r.networkName(instanceID)
	timeout := 2
	_, _ = r.engine.ContainerStop(ctx, cName, client.ContainerStopOptions{Timeout: &timeout})
	_, rmErr := r.engine.ContainerRemove(ctx, cName, client.ContainerRemoveOptions{Force: true})
	_, netErr := r.engine.NetworkRemove(ctx, nName, client.NetworkRemoveOptions{})
	var errs []error
	if rmErr != nil && !errdefs.IsNotFound(rmErr) {
		errs = append(errs, rmErr)
	}
	if netErr != nil && !errdefs.IsNotFound(netErr) {
		errs = append(errs, netErr)
	}
	return errors.Join(errs...)
}

func (r *ScreenRuntime) CleanupOrphans(ctx context.Context) error {
	filters := make(client.Filters).
		Add("label", r.label(mcpLabelManaged)+"=true").
		Add("label", r.label(mcpLabelKind)+"="+screenKind)
	var errs []error
	if listed, err := r.engine.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters}); err == nil {
		for _, item := range listed.Items {
			timeout := 2
			_, _ = r.engine.ContainerStop(ctx, item.ID, client.ContainerStopOptions{Timeout: &timeout})
			if _, rmErr := r.engine.ContainerRemove(ctx, item.ID, client.ContainerRemoveOptions{Force: true}); rmErr != nil && !errdefs.IsNotFound(rmErr) {
				errs = append(errs, rmErr)
			}
		}
	}
	if nets, err := r.engine.NetworkList(ctx, client.NetworkListOptions{Filters: filters}); err == nil {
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

func (r *ScreenRuntime) networkName(instanceID string) string {
	return r.config.NamePrefix + "-screen-" + instanceID + "-net"
}

func (r *ScreenRuntime) label(name string) string {
	return r.config.LabelPrefix + "." + name
}
