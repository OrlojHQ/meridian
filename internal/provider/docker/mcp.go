package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

const (
	mcpLabelManaged = "managed"
	mcpLabelKind    = "kind"
	mcpKind         = "mcp"
	mcpStderrLimit  = 8 << 10
	mcpDefaultMem   = 512 << 20
	mcpDefaultCPU   = int64(1_000_000_000)
	mcpDefaultPIDs  = int64(256)
)

// mcpEngine is the Docker surface an ephemeral MCP container needs.
// *client.Client implements it. Tests substitute a fake.
type mcpEngine interface {
	ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error)
	ImagePull(context.Context, string, client.ImagePullOptions) (client.ImagePullResponse, error)
	ContainerCreate(context.Context, client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error)
	ContainerAttach(context.Context, string, client.ContainerAttachOptions) (client.ContainerAttachResult, error)
	ContainerStop(context.Context, string, client.ContainerStopOptions) (client.ContainerStopResult, error)
	ContainerRemove(context.Context, string, client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error)
}

// MCPRuntime implements ports.MCPRuntime with the Docker engine.
type MCPRuntime struct {
	engine mcpEngine
	config Config
}

// NewMCPRuntime wraps a Docker client. StateDir is where secret files live.
func NewMCPRuntime(engine mcpEngine, config Config) (*MCPRuntime, error) {
	resolved, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	if engine == nil {
		return nil, fmt.Errorf("%w: Docker engine is required", domain.ErrInvalid)
	}
	return &MCPRuntime{engine: engine, config: resolved}, nil
}

// MCPRuntime returns the Docker implementation, or nil when this provider was
// built without a real Docker client.
func (p *Provider) MCPRuntime() ports.MCPRuntime {
	if p == nil || p.owned == nil {
		return nil
	}
	runtime, err := NewMCPRuntime(p.owned, p.config)
	if err != nil {
		return nil
	}
	return runtime
}

// ResolveImage turns a tag into name@sha256:…. forcePull pulls a tagged
// reference before inspecting it, so a cached tag cannot hide a new digest.
// An already pinned reference is checked and returned unchanged.
func (r *MCPRuntime) ResolveImage(ctx context.Context, ref string, forcePull bool) (string, error) {
	ref = strings.TrimSpace(ref)
	if !domain.ValidMCPImageReference(ref) {
		return "", fmt.Errorf("%w: image reference is invalid", domain.ErrInvalid)
	}
	if forcePull && !domain.ValidPinnedImage(ref) {
		if err := r.pull(ctx, ref); err != nil {
			return "", err
		}
	}
	inspection, err := r.engine.ImageInspect(ctx, ref)
	if err != nil && errdefs.IsNotFound(err) && !forcePull {
		if err := r.pull(ctx, ref); err != nil {
			return "", err
		}
		inspection, err = r.engine.ImageInspect(ctx, ref)
	}
	if err != nil {
		return "", fmt.Errorf("resolve MCP image: %w", err)
	}
	if domain.ValidPinnedImage(ref) {
		for _, digest := range inspection.RepoDigests {
			if digest == ref {
				return ref, nil
			}
		}
		return "", fmt.Errorf("%w: image digest is not present locally", domain.ErrNotFound)
	}
	pinned, err := selectDigest(ref, inspection.RepoDigests)
	if err != nil {
		return "", err
	}
	return pinned, nil
}

// Start launches a hardened container from a pinned image. Secret files are
// removed if start fails.
func (r *MCPRuntime) Start(ctx context.Context, launch ports.MCPLaunch) (ports.MCPProcess, error) {
	if !domain.ValidPinnedImage(launch.Image) {
		return nil, fmt.Errorf("%w: MCP container image must be digest-pinned", domain.ErrInvalid)
	}
	if !validInstanceID(launch.InstanceID) {
		return nil, fmt.Errorf("%w: MCP instance id is invalid", domain.ErrInvalid)
	}
	secretsDir, mounts, err := r.materializeSecrets(launch)
	if err != nil {
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(secretsDir)
		}
	}()
	user := "65534:65534"
	inspection, err := r.engine.ImageInspect(ctx, launch.Image)
	if err != nil {
		return nil, fmt.Errorf("inspect MCP image: %w", err)
	}
	if inspection.Config != nil {
		switch inspection.Config.User {
		case "", "root", "0", "0:0":
		default:
			user = inspection.Config.User
		}
	}
	memory := launch.MemoryBytes
	if memory <= 0 {
		memory = mcpDefaultMem
	}
	cpus := launch.NanoCPUs
	if cpus <= 0 {
		cpus = mcpDefaultCPU
	}
	pids := launch.PIDs
	if pids <= 0 {
		pids = mcpDefaultPIDs
	}
	init := true
	env := make([]string, 0, len(launch.Env))
	for key, value := range launch.Env {
		env = append(env, key+"="+value)
	}
	cfg := &container.Config{
		User:         user,
		Image:        launch.Image,
		Env:          env,
		OpenStdin:    true,
		StdinOnce:    false,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          false,
		Labels:       r.labels(launch),
	}
	if len(launch.Command) > 0 {
		cfg.Entrypoint = append([]string(nil), launch.Command...)
	}
	if len(launch.Args) > 0 {
		cfg.Cmd = append([]string(nil), launch.Args...)
	}
	name := r.config.NamePrefix + "-mcp-" + launch.InstanceID
	created, err := r.engine.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:   name,
		Config: cfg,
		HostConfig: &container.HostConfig{
			ReadonlyRootfs: true,
			Privileged:     false,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			Init:           &init,
			Mounts:         mounts,
			Tmpfs: map[string]string{
				"/tmp": "rw,noexec,nosuid,nodev,size=64m,mode=1777",
			},
			Resources: container.Resources{
				Memory: memory, MemorySwap: memory, NanoCPUs: cpus, PidsLimit: &pids,
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create MCP container: %w", err)
	}
	attached, err := r.engine.ContainerAttach(ctx, created.ID, client.ContainerAttachOptions{
		Stream: true, Stdin: true, Stdout: true, Stderr: true,
	})
	if err != nil {
		_ = r.remove(context.Background(), created.ID)
		return nil, fmt.Errorf("attach MCP container: %w", err)
	}
	if _, err := r.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		attached.Close()
		_ = r.remove(context.Background(), created.ID)
		return nil, fmt.Errorf("start MCP container: %w", err)
	}
	reader, writer := io.Pipe()
	stderrRing := &ringWriter{max: mcpStderrLimit}
	go func() {
		_, _ = stdcopy.StdCopy(writer, stderrRing, attached.Reader)
		_ = writer.Close()
	}()
	cleanup = false
	return &mcpProcess{
		engine: r.engine, id: created.ID, secretsDir: secretsDir,
		stdin: attached.Conn, stdout: reader, attach: attached, stderr: stderrRing,
	}, nil
}

// Stop removes one container by the instance id used at launch.
func (r *MCPRuntime) Stop(ctx context.Context, instanceID string) error {
	if !validInstanceID(instanceID) {
		return fmt.Errorf("%w: MCP instance id is invalid", domain.ErrInvalid)
	}
	name := r.config.NamePrefix + "-mcp-" + instanceID
	if err := r.remove(ctx, name); err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	return os.RemoveAll(filepath.Join(r.config.StateDir, "mcp-secrets", instanceID))
}

// CleanupOrphans stops leftover MCP containers and deletes secret directories.
func (r *MCPRuntime) CleanupOrphans(ctx context.Context) error {
	filters := make(client.Filters).
		Add("label", r.config.LabelPrefix+"."+mcpLabelManaged+"=true").
		Add("label", r.config.LabelPrefix+"."+mcpLabelKind+"="+mcpKind)
	listed, err := r.engine.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return fmt.Errorf("list MCP containers: %w", err)
	}
	var errs []error
	for _, item := range listed.Items {
		if item.Labels[r.label(mcpLabelKind)] != mcpKind {
			continue
		}
		if err := r.remove(ctx, item.ID); err != nil && !errdefs.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	if err := os.RemoveAll(filepath.Join(r.config.StateDir, "mcp-secrets")); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (r *MCPRuntime) pull(ctx context.Context, ref string) error {
	pullCtx, cancel := context.WithTimeout(ctx, r.config.SetupTimeout)
	defer cancel()
	response, err := r.engine.ImagePull(pullCtx, ref, client.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("%w: pull MCP image", domain.ErrInvalid)
	}
	defer response.Close()
	// Registry progress text can echo a reference. Discard it.
	_, err = io.Copy(io.Discard, io.LimitReader(response, 8<<20))
	return err
}

func (r *MCPRuntime) materializeSecrets(launch ports.MCPLaunch) (string, []mount.Mount, error) {
	dir := filepath.Join(r.config.StateDir, "mcp-secrets", launch.InstanceID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	mounts := make([]mount.Mount, 0, len(launch.Files))
	index := 0
	for target, content := range launch.Files {
		if !domain.ValidMCPMountPath(target) {
			_ = os.RemoveAll(dir)
			return "", nil, fmt.Errorf("%w: MCP secret mount path is invalid", domain.ErrInvalid)
		}
		index++
		host := filepath.Join(dir, fmt.Sprintf("secret-%d", index))
		// 0444 so the container user (65534, or the image user) can read a
		// file the host daemon created. The directory stays 0700 and the
		// mount is read-only.
		if err := os.WriteFile(host, content, 0o444); err != nil {
			_ = os.RemoveAll(dir)
			return "", nil, err
		}
		if err := os.Chmod(host, 0o444); err != nil {
			_ = os.RemoveAll(dir)
			return "", nil, err
		}
		mounts = append(mounts, mount.Mount{
			Type: mount.TypeBind, Source: host, Target: target, ReadOnly: true,
		})
	}
	return dir, mounts, nil
}

func (r *MCPRuntime) labels(launch ports.MCPLaunch) map[string]string {
	labels := map[string]string{
		r.label(mcpLabelManaged): "true",
		r.label(mcpLabelKind):    mcpKind,
		r.label("mcp.owner"):     launch.Owner,
		r.label("mcp.server"):    launch.Server,
		r.label("mcp.instance"):  launch.InstanceID,
	}
	for key, value := range r.config.Labels {
		labels[key] = value
	}
	return labels
}

func (r *MCPRuntime) label(name string) string {
	return r.config.LabelPrefix + "." + name
}

func (r *MCPRuntime) remove(ctx context.Context, id string) error {
	timeout := 2
	_, stopErr := r.engine.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &timeout})
	_, removeErr := r.engine.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
	if removeErr != nil {
		return removeErr
	}
	if stopErr != nil && !errdefs.IsNotFound(stopErr) {
		return nil
	}
	return nil
}

func selectDigest(ref string, digests []string) (string, error) {
	want := imageRepo(ref)
	var fallback string
	for _, digest := range digests {
		if !domain.ValidPinnedImage(digest) {
			continue
		}
		if imageRepo(digest) == want {
			return digest, nil
		}
		if fallback == "" {
			fallback = digest
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("%w: image %q has no registry digest; pin it as name@sha256:…", domain.ErrInvalid, ref)
}

func imageRepo(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if slash := strings.LastIndex(ref, "/"); slash >= 0 {
		if colon := strings.Index(ref[slash:], ":"); colon >= 0 {
			return ref[:slash+colon]
		}
		return ref
	}
	if colon := strings.LastIndex(ref, ":"); colon > 0 {
		return ref[:colon]
	}
	return ref
}

func validInstanceID(id string) bool {
	if id == "" || len(id) > 40 {
		return false
	}
	for i, r := range id {
		if i == 0 && (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			continue
		}
		return false
	}
	return true
}

type mcpProcess struct {
	engine     mcpEngine
	id         string
	secretsDir string
	stdin      io.WriteCloser
	stdout     io.Reader
	stderr     *ringWriter
	attach     client.ContainerAttachResult
	once       sync.Once
	closeErr   error
}

func (p *mcpProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *mcpProcess) Stdout() io.Reader     { return p.stdout }

// Diagnostics is the container's recent stderr, for a failed start.
func (p *mcpProcess) Diagnostics() string {
	if p.stderr == nil {
		return ""
	}
	return p.stderr.text()
}

func (p *mcpProcess) Close() error {
	p.once.Do(func() {
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		timeout := 2
		_, _ = p.engine.ContainerStop(ctx, p.id, client.ContainerStopOptions{Timeout: &timeout})
		_, p.closeErr = p.engine.ContainerRemove(ctx, p.id, client.ContainerRemoveOptions{Force: true})
		p.attach.Close()
		if err := os.RemoveAll(p.secretsDir); err != nil && p.closeErr == nil {
			p.closeErr = err
		}
	})
	return p.closeErr
}

func stationMCPDelivery(in *ports.StationMCPDelivery) *capsuleproto.StationMCPDelivery {
	if in == nil {
		return nil
	}
	out := &capsuleproto.StationMCPDelivery{GatewayURL: in.GatewayURL, Lease: in.Lease, CA: in.CA}
	for _, server := range in.Servers {
		out.Servers = append(out.Servers, capsuleproto.StationMCPServer{Name: server.Name})
	}
	return out
}

type ringWriter struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (w *ringWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if len(w.buf) > w.max {
		w.buf = append([]byte(nil), w.buf[len(w.buf)-w.max:]...)
	}
	return len(p), nil
}

func (w *ringWriter) text() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.buf)
}
