package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

const (
	serviceKind            = "service"
	serviceRole            = "service"
	servicesNetworkRole    = "services-network"
	serviceDefaultCPU      = int64(1_000_000_000)
	serviceDefaultPIDs     = int64(256)
	serviceReadyTimeout    = 45 * time.Second
	serviceStderrLimit     = 8 << 10
	serviceInitMountTarget = "/docker-entrypoint-initdb.d/01-init.sql"
)

// serviceEngine is the Docker surface companion service management uses beyond
// the core Capsule Engine. *client.Client satisfies it.
type serviceEngine interface {
	Engine
	NetworkConnect(context.Context, string, client.NetworkConnectOptions) (client.NetworkConnectResult, error)
	NetworkList(context.Context, client.NetworkListOptions) (client.NetworkListResult, error)
	ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error)
	ContainerLogs(context.Context, string, client.ContainerLogsOptions) (client.ContainerLogsResult, error)
}

// ServiceRuntime implements ports.ServiceRuntime using Docker Engine (ADR 0077).
type ServiceRuntime struct {
	provider *Provider
	engine   serviceEngine
	config   Config
}

// ServiceRuntime returns the Docker companion service runtime, or nil if the
// provider has no engine implementing the service surface.
func (p *Provider) ServiceRuntime(maxCompanions int) ports.ServiceRuntime {
	if p == nil || p.engine == nil {
		return nil
	}
	se, ok := p.engine.(serviceEngine)
	if !ok {
		return nil
	}
	if maxCompanions <= 0 {
		maxCompanions = domain.DefaultMaxCompanionContainers
	}
	p.companionMu.Lock()
	p.maxCompanions = maxCompanions
	p.companionMu.Unlock()
	return &ServiceRuntime{
		provider: p,
		engine:   se,
		config:   p.config,
	}
}

// NewServiceRuntime creates a ServiceRuntime for tests with a fake engine.
func NewServiceRuntime(provider *Provider, engine serviceEngine, config Config, maxCompanions int) (*ServiceRuntime, error) {
	resolved, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	if engine == nil {
		return nil, fmt.Errorf("%w: Docker engine is required", domain.ErrInvalid)
	}
	if maxCompanions <= 0 {
		maxCompanions = domain.DefaultMaxCompanionContainers
	}
	if provider != nil {
		provider.companionMu.Lock()
		provider.maxCompanions = maxCompanions
		provider.companionMu.Unlock()
	}
	return &ServiceRuntime{
		provider: provider,
		engine:   engine,
		config:   resolved,
	}, nil
}

// dockerImageSource is the Engine surface digest resolution needs. The
// Capsule service engine and the MCP engine both satisfy it, so both pulls
// read the full progress stream.
type dockerImageSource interface {
	ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error)
	ImagePull(context.Context, string, client.ImagePullOptions) (client.ImagePullResponse, error)
}

// ResolveImage turns a tag into an immutable name@sha256:… digest using the
// shared Docker image resolution pipeline (ADR 0075, ADR 0077).
func (r *ServiceRuntime) ResolveImage(ctx context.Context, ref string, forcePull bool) (string, error) {
	return resolveDockerImageDigest(ctx, r.engine, r.config.SetupTimeout, ref, forcePull, "service")
}

func resolveDockerImageDigest(ctx context.Context, engine dockerImageSource, pullTimeout time.Duration, ref string, forcePull bool, kind string) (string, error) {
	ref = strings.TrimSpace(ref)
	if !domain.ValidMCPImageReference(ref) {
		return "", fmt.Errorf("%w: image reference is invalid", domain.ErrInvalid)
	}
	pull := func() error {
		pullCtx, cancel := context.WithTimeout(ctx, pullTimeout)
		defer cancel()
		response, err := engine.ImagePull(pullCtx, ref, client.ImagePullOptions{})
		if err != nil {
			return fmt.Errorf("%w: pull %s image", domain.ErrInvalid, kind)
		}
		defer response.Close()
		// Read the whole bounded progress stream: an error object in it
		// fails the pull, and stopping early would truncate the pull.
		if err := readPullProgress(pullCtx, response, nil); err != nil {
			return fmt.Errorf("%w: pull %s image", domain.ErrInvalid, kind)
		}
		return nil
	}
	if forcePull && !domain.ValidPinnedImage(ref) {
		if err := pull(); err != nil {
			return "", err
		}
	}
	inspection, err := engine.ImageInspect(ctx, ref)
	if err != nil && errdefs.IsNotFound(err) && !forcePull {
		if err := pull(); err != nil {
			return "", err
		}
		inspection, err = engine.ImageInspect(ctx, ref)
	}
	if err != nil {
		return "", fmt.Errorf("resolve %s image: %w", kind, err)
	}
	if domain.ValidPinnedImage(ref) {
		for _, digest := range inspection.RepoDigests {
			if digest == ref {
				return ref, nil
			}
		}
		return "", fmt.Errorf("%w: image digest is not present locally", domain.ErrNotFound)
	}
	return selectDigest(ref, inspection.RepoDigests)
}

func (r *ServiceRuntime) StartCapsuleServices(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	resourceID string,
	services []ports.CapsuleServiceLaunch,
	capsuleEnv map[string]string,
) ([]ports.CapsuleServiceResult, error) {
	if len(services) == 0 {
		return nil, nil
	}
	if r.provider == nil {
		return nil, fmt.Errorf("%w: Docker provider is unavailable", domain.ErrUnsupported)
	}
	names := r.provider.resourceNames(capsuleID)
	if resourceID != "" && resourceID != names.container {
		names = resourceNamesForID(resourceID)
	}
	sup, err := r.provider.supervisorForResource(ctx, names.container, capsuleID)
	if err != nil {
		return nil, fmt.Errorf("reach Capsule supervisor: %w", err)
	}
	if err := r.provider.ensureServicesNetwork(ctx, names.servicesNetwork, capsuleID); err != nil {
		return nil, err
	}
	if err := r.provider.connectServicesNetwork(ctx, names.container, names.servicesNetwork); err != nil {
		return nil, err
	}
	if err := sup.ConfigureServices(ctx, capsuleproto.ServicesConfigRequest{
		Env:                  capsuleEnv,
		ExcludedPreviewPorts: excludedPortsFromServices(services),
	}); err != nil {
		return nil, fmt.Errorf("configure Capsule service environment: %w", err)
	}
	if err := r.provider.startCompanionsWithinCapacity(ctx, names, capsuleID, services); err != nil {
		return nil, err
	}
	return r.provider.waitForCompanionServices(ctx, sup, names, capsuleID, services)
}

func (r *ServiceRuntime) StopCapsuleServices(ctx context.Context, capsuleID domain.CapsuleID, resourceID string) error {
	if r.provider == nil {
		return nil
	}
	names := r.provider.resourceNames(capsuleID)
	if resourceID != "" {
		names = resourceNamesForID(resourceID)
	}
	return r.provider.stopCapsuleServiceContainers(ctx, names, capsuleID)
}

func (r *ServiceRuntime) ResetCapsuleService(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	resourceID string,
	service ports.CapsuleServiceLaunch,
	capsuleEnv map[string]string,
	excludedPorts []uint16,
) (ports.CapsuleServiceResult, error) {
	if r.provider == nil {
		return ports.CapsuleServiceResult{}, fmt.Errorf("%w: Docker provider is unavailable", domain.ErrUnsupported)
	}
	failed := func(err error) (ports.CapsuleServiceResult, error) {
		return ports.CapsuleServiceResult{
			Name:           service.Name,
			State:          domain.CapsuleServiceFailed,
			FailureMessage: domain.BoundServiceFailure(err.Error()),
		}, err
	}
	names := r.provider.resourceNames(capsuleID)
	if resourceID != "" {
		names = resourceNamesForID(resourceID)
	}
	sup, err := r.provider.supervisorForResource(ctx, names.container, capsuleID)
	if err != nil {
		return failed(fmt.Errorf("reach Capsule supervisor: %w", err))
	}
	if err := r.provider.ensureServicesNetwork(ctx, names.servicesNetwork, capsuleID); err != nil {
		return failed(err)
	}
	if err := r.provider.connectServicesNetwork(ctx, names.container, names.servicesNetwork); err != nil {
		return failed(err)
	}
	containerName := serviceContainerName(names.container, service.Name)
	if err := r.provider.removeServiceContainer(ctx, containerName, capsuleID); err != nil {
		return failed(err)
	}
	if err := r.provider.startCompanionsWithinCapacity(ctx, names, capsuleID, []ports.CapsuleServiceLaunch{service}); err != nil {
		return failed(err)
	}
	if err := sup.ConfigureServices(ctx, capsuleproto.ServicesConfigRequest{
		Env:                  capsuleEnv,
		ExcludedPreviewPorts: excludedPorts,
	}); err != nil {
		return failed(fmt.Errorf("configure Capsule service environment: %w", err))
	}
	results, err := r.provider.waitForCompanionServices(ctx, sup, names, capsuleID, []ports.CapsuleServiceLaunch{service})
	if len(results) > 0 {
		return results[0], err
	}
	if err == nil {
		err = errors.New("companion service reported no readiness result")
	}
	return failed(err)
}

func (r *ServiceRuntime) CleanupOrphanServices(ctx context.Context) error {
	filters := make(client.Filters).
		Add("label", r.config.LabelPrefix+"."+mcpLabelManaged+"=true").
		Add("label", r.config.LabelPrefix+"."+mcpLabelKind+"="+serviceKind)
	listed, err := r.engine.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return fmt.Errorf("list companion service containers: %w", err)
	}
	var errs []error
	for _, item := range listed.Items {
		capsuleID := item.Labels[r.config.LabelPrefix+"."+labelCapsule]
		if capsuleID == "" {
			continue
		}
		parent := r.provider.resourceNames(domain.CapsuleID(capsuleID)).container
		if _, inspectErr := r.engine.ContainerInspect(ctx, parent, client.ContainerInspectOptions{}); inspectErr == nil {
			continue
		} else if !errdefs.IsNotFound(inspectErr) {
			continue
		}
		timeout := 2
		_, _ = r.engine.ContainerStop(ctx, item.ID, client.ContainerStopOptions{Timeout: &timeout})
		if _, rmErr := r.engine.ContainerRemove(ctx, item.ID, client.ContainerRemoveOptions{Force: true}); rmErr != nil && !errdefs.IsNotFound(rmErr) {
			errs = append(errs, rmErr)
		}
	}
	netFilters := make(client.Filters).
		Add("label", r.config.LabelPrefix+"."+labelOwned+"=true").
		Add("label", r.config.LabelPrefix+"."+labelRole+"="+servicesNetworkRole)
	if nets, err := r.engine.NetworkList(ctx, client.NetworkListOptions{Filters: netFilters}); err == nil {
		for _, item := range nets.Items {
			capsuleID := item.Labels[r.config.LabelPrefix+"."+labelCapsule]
			if capsuleID == "" {
				continue
			}
			parent := r.provider.resourceNames(domain.CapsuleID(capsuleID)).container
			if _, inspectErr := r.engine.ContainerInspect(ctx, parent, client.ContainerInspectOptions{}); inspectErr == nil {
				continue
			} else if !errdefs.IsNotFound(inspectErr) {
				continue
			}
			if _, rmErr := r.engine.NetworkRemove(ctx, item.ID, client.NetworkRemoveOptions{}); rmErr != nil && !errdefs.IsNotFound(rmErr) {
				errs = append(errs, rmErr)
			}
		}
	}
	// Init SQL staged for a Capsule whose container is gone is an orphan too.
	initRoot := filepath.Join(r.config.StateDir, "service-init")
	if entries, err := os.ReadDir(initRoot); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() || !r.provider.validResourceID(entry.Name()) {
				continue
			}
			if _, inspectErr := r.engine.ContainerInspect(ctx, entry.Name(), client.ContainerInspectOptions{}); !errdefs.IsNotFound(inspectErr) {
				continue
			}
			if rmErr := os.RemoveAll(filepath.Join(initRoot, entry.Name())); rmErr != nil {
				errs = append(errs, rmErr)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// startCompanionsWithinCapacity starts services for capsuleID unless that
// would take the Station past its companion container limit. The count and
// the starts happen under one lock, so concurrent Creates, Resumes, and
// Resets cannot each pass the check and together exceed the limit.
func (p *Provider) startCompanionsWithinCapacity(
	ctx context.Context,
	names resourceNames,
	capsuleID domain.CapsuleID,
	services []ports.CapsuleServiceLaunch,
) error {
	if len(services) == 0 {
		return nil
	}
	p.companionMu.Lock()
	defer p.companionMu.Unlock()
	if err := p.checkCompanionCapacity(ctx, capsuleID, services); err != nil {
		return err
	}
	return p.startCompanionContainers(ctx, names, capsuleID, services)
}

// checkCompanionCapacity counts every Station companion container except
// the ones this start would reuse or replace. Callers hold companionMu.
func (p *Provider) checkCompanionCapacity(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	services []ports.CapsuleServiceLaunch,
) error {
	if p.maxCompanions <= 0 {
		return nil
	}
	se, ok := p.engine.(serviceEngine)
	if !ok {
		return nil
	}
	filters := make(client.Filters).
		Add("label", p.label(mcpLabelManaged)+"=true").
		Add("label", p.label(mcpLabelKind)+"="+serviceKind)
	listed, err := se.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return fmt.Errorf("count companion containers: %w", err)
	}
	starting := make(map[string]bool, len(services))
	for _, svc := range services {
		starting[svc.Name] = true
	}
	count := len(services)
	for _, item := range listed.Items {
		if item.Labels[p.label(mcpLabelKind)] != serviceKind {
			continue
		}
		if item.Labels[p.label(labelCapsule)] == string(capsuleID) && starting[item.Labels[p.label("service.name")]] {
			continue
		}
		if item.State == container.StateExited || item.State == container.StateDead {
			continue
		}
		count++
	}
	if count > p.maxCompanions {
		return fmt.Errorf("%w: Station companion container limit (%d) reached", domain.ErrResourceExhausted, p.maxCompanions)
	}
	return nil
}

func resourceNamesForID(id string) resourceNames {
	return resourceNames{
		container:       id,
		network:         id + "-network",
		servicesNetwork: id + "-services",
		volume:          id + "-workspace",
		homeVolume:      id + "-home",
	}
}

func serviceContainerName(capsuleResourceID, serviceName string) string {
	return capsuleResourceID + "-svc-" + serviceName
}

func excludedPortsFromServices(services []ports.CapsuleServiceLaunch) []uint16 {
	out := make([]uint16, 0, len(services))
	for _, svc := range services {
		if svc.Port >= 1024 {
			out = append(out, svc.Port)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (p *Provider) ensureServicesNetwork(ctx context.Context, name string, capsuleID domain.CapsuleID) error {
	inspection, err := p.engine.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err == nil {
		_, err = p.verifyLabels(inspection.Network.Labels, capsuleID, servicesNetworkRole)
		return err
	}
	if !errdefs.IsNotFound(err) {
		return fmt.Errorf("inspect Capsule services network: %w", err)
	}
	_, err = p.engine.NetworkCreate(ctx, name, client.NetworkCreateOptions{
		Driver:   "bridge",
		Internal: true,
		Labels:   p.labels(capsuleID, servicesNetworkRole, ""),
	})
	if err != nil {
		return fmt.Errorf("create Capsule services network: %w", err)
	}
	return nil
}

func (p *Provider) connectServicesNetwork(ctx context.Context, containerName, networkName string) error {
	se, ok := p.engine.(serviceEngine)
	if !ok {
		return nil
	}
	_, err := se.NetworkConnect(ctx, networkName, client.NetworkConnectOptions{
		Container: containerName,
	})
	if err != nil && !strings.Contains(strings.ToLower(err.Error()), "already exists") {
		return fmt.Errorf("connect Capsule to services network: %w", err)
	}
	return nil
}

func (p *Provider) startCompanionContainers(
	ctx context.Context,
	names resourceNames,
	capsuleID domain.CapsuleID,
	services []ports.CapsuleServiceLaunch,
) error {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, svc := range services {
		svc := svc
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.startSingleCompanion(ctx, names, capsuleID, svc); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("service %s: %w", svc.Name, err))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (p *Provider) startSingleCompanion(
	ctx context.Context,
	names resourceNames,
	capsuleID domain.CapsuleID,
	svc ports.CapsuleServiceLaunch,
) error {
	if !domain.ValidPinnedImage(svc.Image) {
		return fmt.Errorf("%w: companion service image must be digest-pinned", domain.ErrInvalid)
	}
	if !domain.ValidServiceName(svc.Name) || !domain.ValidServicePort(svc.Port) {
		return fmt.Errorf("%w: invalid companion service specification", domain.ErrInvalid)
	}
	cName := serviceContainerName(names.container, svc.Name)
	if inspection, err := p.engine.ContainerInspect(ctx, cName, client.ContainerInspectOptions{}); err == nil {
		if _, verifyErr := p.verifyLabels(inspection.Container.Config.Labels, capsuleID, serviceRole); verifyErr != nil {
			return verifyErr
		}
		if inspection.Container.State != nil && inspection.Container.State.Running {
			return nil
		}
		_ = p.removeServiceContainer(ctx, cName, capsuleID)
	} else if !errdefs.IsNotFound(err) {
		return fmt.Errorf("inspect companion container: %w", err)
	}

	opts, initDir, err := p.serviceContainerCreateOptions(ctx, names, capsuleID, svc)
	if err != nil {
		return err
	}
	cleanupInit := initDir != ""
	defer func() {
		if cleanupInit {
			_ = os.RemoveAll(initDir)
		}
	}()

	if _, err := p.engine.ContainerCreate(ctx, opts); err != nil {
		return fmt.Errorf("create companion container: %w", err)
	}
	if _, err := p.engine.ContainerStart(ctx, cName, client.ContainerStartOptions{}); err != nil {
		_, _ = p.engine.ContainerRemove(context.Background(), cName, client.ContainerRemoveOptions{Force: true})
		return fmt.Errorf("start companion container: %w", err)
	}
	cleanupInit = false
	return nil
}

// ServiceContainerCreateOptions builds the hardened Docker container options for
// one companion service (exported for tests and audits).
func (p *Provider) ServiceContainerCreateOptions(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	svc ports.CapsuleServiceLaunch,
) (client.ContainerCreateOptions, error) {
	opts, _, err := p.serviceContainerCreateOptions(ctx, p.resourceNames(capsuleID), capsuleID, svc)
	return opts, err
}

// nobodyUser is the companion user when an image names no usable non-root one.
const nobodyUser = "65534:65534"

// companionUser returns the user a custom companion image runs as. Only a
// numeric, non-root UID (and, when given, a non-root GID) from the image is
// kept: a user name could map to UID 0 in the image's /etc/passwd, and any
// "0" UID or GID is root. Everything else runs as nobody.
func companionUser(configured string) string {
	configured = strings.TrimSpace(configured)
	uidText, gidText, hasGID := strings.Cut(configured, ":")
	uid, err := strconv.ParseUint(uidText, 10, 32)
	if err != nil || uid == 0 || uidText != strconv.FormatUint(uid, 10) {
		return nobodyUser
	}
	if !hasGID {
		return uidText
	}
	gid, err := strconv.ParseUint(gidText, 10, 32)
	if err != nil || gid == 0 || gidText != strconv.FormatUint(gid, 10) {
		return nobodyUser
	}
	return uidText + ":" + gidText
}

func (p *Provider) serviceContainerCreateOptions(
	ctx context.Context,
	names resourceNames,
	capsuleID domain.CapsuleID,
	svc ports.CapsuleServiceLaunch,
) (client.ContainerCreateOptions, string, error) {
	memoryMB := svc.MemoryMB
	if memoryMB <= 0 {
		memoryMB = domain.DefaultServiceMemoryMB
	}
	memoryBytes := int64(memoryMB) << 20
	pids := serviceDefaultPIDs
	init := true

	user := nobodyUser
	port := strconv.Itoa(int(svc.Port))
	var cmd []string
	tmpfs := map[string]string{
		"/tmp": "rw,noexec,nosuid,nodev,size=64m,mode=1777",
	}
	envMap := make(map[string]string, len(svc.Env)+4)
	for k, v := range svc.Env {
		envMap[k] = v
	}

	var mounts []mount.Mount
	var initDir string

	switch svc.Preset {
	case domain.ServicePresetPostgres:
		user = "70:70"
		envMap["PGDATA"] = "/var/lib/postgresql/data/pgdata"
		envMap["PGPORT"] = port
		cmd = []string{"postgres", "-c", "unix_socket_directories=/tmp", "-c", "port=" + port}
		tmpfs["/var/lib/postgresql/data"] = "rw,noexec,nosuid,nodev,size=512m,uid=70,gid=70,mode=0700"
		if svc.InitSQL != "" {
			dir, hostFile, err := p.stageInitSQL(names.container, svc.Name, svc.InitSQL)
			if err != nil {
				return client.ContainerCreateOptions{}, "", err
			}
			initDir = dir
			mounts = append(mounts, mount.Mount{
				Type:     mount.TypeBind,
				Source:   hostFile,
				Target:   serviceInitMountTarget,
				ReadOnly: true,
			})
		}
	case domain.ServicePresetRedis:
		user = "999:999"
		cmd = []string{"redis-server", "--port", port, "--save", "", "--appendonly", "no", "--dir", "/tmp"}
		tmpfs["/tmp"] = "rw,noexec,nosuid,nodev,size=128m,mode=1777"
	case domain.ServicePresetMinIO:
		user = "65534:65534"
		cmd = []string{"server", "--address", ":" + port, "/data"}
		tmpfs["/data"] = "rw,noexec,nosuid,nodev,size=512m,uid=65534,gid=65534,mode=0700"
	default:
		inspectCtx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
		inspection, err := p.engine.ImageInspect(inspectCtx, svc.Image)
		cancel()
		if err != nil {
			return client.ContainerCreateOptions{}, "", fmt.Errorf("inspect companion image: %w", err)
		}
		if inspection.Config != nil {
			user = companionUser(inspection.Config.User)
		}
		for _, path := range svc.TmpfsPaths {
			tmpfs[path] = "rw,noexec,nosuid,nodev,size=256m,mode=1777"
		}
	}

	envKeys := make([]string, 0, len(envMap))
	for k := range envMap {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	env := make([]string, 0, len(envKeys))
	for _, k := range envKeys {
		env = append(env, k+"="+envMap[k])
	}

	labels := p.labels(capsuleID, serviceRole, svc.Image)
	labels[p.label(mcpLabelManaged)] = "true"
	labels[p.label(mcpLabelKind)] = serviceKind
	labels[p.label("service.name")] = svc.Name
	labels[p.label("service.preset")] = string(svc.Preset)

	cName := serviceContainerName(names.container, svc.Name)
	return client.ContainerCreateOptions{
		Name: cName,
		Config: &container.Config{
			User:   user,
			Image:  svc.Image,
			Env:    env,
			Cmd:    cmd,
			Labels: labels,
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    container.NetworkMode(names.servicesNetwork),
			ReadonlyRootfs: true,
			Privileged:     false,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			Init:           &init,
			Mounts:         mounts,
			Tmpfs:          tmpfs,
			LogConfig: container.LogConfig{
				Type: "json-file", Config: map[string]string{"max-size": "1m", "max-file": "1"},
			},
			Resources: container.Resources{
				Memory:     memoryBytes,
				MemorySwap: memoryBytes,
				NanoCPUs:   serviceDefaultCPU,
				PidsLimit:  &pids,
			},
		},
		NetworkingConfig: &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{
				names.servicesNetwork: {
					Aliases: []string{svc.Name},
				},
			},
		},
	}, initDir, nil
}

func (p *Provider) serviceInitDir(capsuleResourceID, serviceName string) string {
	return filepath.Join(p.config.StateDir, "service-init", capsuleResourceID, serviceName)
}

// stageInitSQL writes a service's init SQL for a read-only bind mount. A
// Reset or retry stages it again over an earlier copy, so the file is written
// to a temporary name and renamed into place: replacing a read-only file
// needs only write access to its 0700 directory, which meridiand owns.
func (p *Provider) stageInitSQL(capsuleResourceID, serviceName, sqlText string) (string, string, error) {
	dir := p.serviceInitDir(capsuleResourceID, serviceName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("create init sql directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", "", err
	}
	temp, err := os.CreateTemp(dir, ".01-init-*.sql")
	if err != nil {
		return "", "", fmt.Errorf("write init sql file: %w", err)
	}
	tempPath := temp.Name()
	cleanup := func() { _ = os.Remove(tempPath) }
	if _, err := temp.WriteString(sqlText); err != nil {
		_ = temp.Close()
		cleanup()
		return "", "", fmt.Errorf("write init sql file: %w", err)
	}
	if err := temp.Close(); err != nil {
		cleanup()
		return "", "", fmt.Errorf("write init sql file: %w", err)
	}
	// 0444 inside a 0700 host dir lets container uid 70 read the mounted SQL file read-only.
	if err := os.Chmod(tempPath, 0o444); err != nil {
		cleanup()
		return "", "", err
	}
	filePath := filepath.Join(dir, "01-init.sql")
	if err := os.Rename(tempPath, filePath); err != nil {
		cleanup()
		return "", "", fmt.Errorf("write init sql file: %w", err)
	}
	return dir, filePath, nil
}

func (p *Provider) waitForCompanionServices(
	ctx context.Context,
	supervisor *capsuleproto.Client,
	names resourceNames,
	capsuleID domain.CapsuleID,
	services []ports.CapsuleServiceLaunch,
) ([]ports.CapsuleServiceResult, error) {
	waitCtx, cancel := context.WithTimeout(ctx, serviceReadyTimeout)
	defer cancel()

	targets := make([]capsuleproto.ServiceProbeTarget, len(services))
	for i, svc := range services {
		targets[i] = capsuleproto.ServiceProbeTarget{
			Name:   svc.Name,
			Preset: string(svc.Preset),
			Port:   svc.Port,
		}
	}

	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()

	lastResults := make([]ports.CapsuleServiceResult, len(services))
	for i, svc := range services {
		lastResults[i] = ports.CapsuleServiceResult{Name: svc.Name, State: domain.CapsuleServiceStarting}
	}

	for {
		// Fail fast if any companion container has already exited.
		for i, svc := range services {
			cName := serviceContainerName(names.container, svc.Name)
			insp, err := p.engine.ContainerInspect(waitCtx, cName, client.ContainerInspectOptions{})
			if err == nil && insp.Container.State != nil && !insp.Container.State.Running && insp.Container.State.Status != container.StateCreated {
				diag := p.readRedactedServiceStderr(context.Background(), cName)
				msg := fmt.Sprintf("container exited (%d)", insp.Container.State.ExitCode)
				if diag != "" {
					msg += ": " + diag
				}
				msg = domain.BoundServiceFailure(msg)
				lastResults[i] = ports.CapsuleServiceResult{
					Name:           svc.Name,
					State:          domain.CapsuleServiceFailed,
					FailureMessage: msg,
				}
				return lastResults, fmt.Errorf("companion service %s failed: %s", svc.Name, msg)
			}
		}

		resp, err := supervisor.CheckServices(waitCtx, capsuleproto.ServiceProbeRequest{Targets: targets})
		if err == nil && len(resp.Results) == len(services) {
			allReady := true
			for i, res := range resp.Results {
				if res.Ready {
					lastResults[i] = ports.CapsuleServiceResult{Name: res.Name, State: domain.CapsuleServiceReady}
				} else {
					allReady = false
					lastResults[i] = ports.CapsuleServiceResult{
						Name:           res.Name,
						State:          domain.CapsuleServiceStarting,
						FailureMessage: domain.BoundServiceFailure(res.Error),
					}
				}
			}
			if allReady {
				return lastResults, nil
			}
		}

		select {
		case <-waitCtx.Done():
			for i := range lastResults {
				if lastResults[i].State != domain.CapsuleServiceReady {
					lastResults[i].State = domain.CapsuleServiceFailed
					if lastResults[i].FailureMessage == "" {
						lastResults[i].FailureMessage = "readiness timed out"
					}
				}
			}
			return lastResults, fmt.Errorf("companion services did not become ready within %s", serviceReadyTimeout)
		case <-ticker.C:
		}
	}
}

func (p *Provider) readRedactedServiceStderr(ctx context.Context, containerName string) string {
	se, ok := p.engine.(serviceEngine)
	if !ok {
		return ""
	}
	logCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rc, err := se.ContainerLogs(logCtx, containerName, client.ContainerLogsOptions{
		ShowStderr: true,
		Tail:       "20",
	})
	if err != nil {
		return ""
	}
	defer rc.Close()
	ring := mcpgateway.NewByteRing(serviceStderrLimit)
	_, _ = stdcopy.StdCopy(io.Discard, ring, rc)
	return domain.BoundServiceFailure(ring.Text())
}

func (p *Provider) stopCapsuleServiceContainers(ctx context.Context, names resourceNames, capsuleID domain.CapsuleID) error {
	se, ok := p.engine.(serviceEngine)
	if !ok {
		return nil
	}
	filters := make(client.Filters).
		Add("label", p.label(labelOwned)+"=true").
		Add("label", p.label(labelCapsule)+"="+string(capsuleID)).
		Add("label", p.label(labelRole)+"="+serviceRole)
	listed, err := se.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return fmt.Errorf("list Capsule companion containers: %w", err)
	}
	var errs []error
	for _, item := range listed.Items {
		if err := p.removeServiceContainer(ctx, item.ID, capsuleID); err != nil {
			errs = append(errs, err)
		}
	}
	_ = os.RemoveAll(filepath.Join(p.config.StateDir, "service-init", names.container))
	return errors.Join(errs...)
}

func (p *Provider) removeServiceContainer(ctx context.Context, idOrName string, capsuleID domain.CapsuleID) error {
	insp, err := p.engine.ContainerInspect(ctx, idOrName, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect companion container: %w", err)
	}
	if _, err := p.verifyLabels(insp.Container.Config.Labels, capsuleID, serviceRole); err != nil {
		return err
	}
	timeout := 2
	_, _ = p.engine.ContainerStop(ctx, idOrName, client.ContainerStopOptions{Timeout: &timeout})
	if _, err := p.engine.ContainerRemove(ctx, idOrName, client.ContainerRemoveOptions{Force: true}); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("remove companion container: %w", err)
	}
	// The container's init SQL goes with it; the next start stages it again.
	name := strings.TrimPrefix(insp.Container.Name, "/")
	service := insp.Container.Config.Labels[p.label("service.name")]
	if domain.ValidServiceName(service) && strings.HasSuffix(name, "-svc-"+service) {
		_ = os.RemoveAll(p.serviceInitDir(strings.TrimSuffix(name, "-svc-"+service), service))
	}
	return nil
}

func (p *Provider) removeServicesNetwork(ctx context.Context, name string, capsuleID domain.CapsuleID) error {
	inspection, err := p.engine.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect Capsule services network: %w", err)
	}
	if _, err := p.verifyLabels(inspection.Network.Labels, capsuleID, servicesNetworkRole); err != nil {
		return err
	}
	if _, err := p.engine.NetworkRemove(ctx, name, client.NetworkRemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("remove Capsule services network: %w", err)
	}
	return nil
}

func (p *Provider) supervisorForResource(ctx context.Context, resourceID string, capsuleID domain.CapsuleID) (*capsuleproto.Client, error) {
	p.runtimeMu.RLock()
	cached := p.runtimeClients[resourceID]
	p.runtimeMu.RUnlock()
	if cached != nil {
		return cached, nil
	}
	insp, err := p.engine.ContainerInspect(ctx, resourceID, client.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}
	if insp.Container.Config == nil {
		return nil, fmt.Errorf("%w: Docker returned no container configuration", domain.ErrConflict)
	}
	if _, err := p.verifyLabels(insp.Container.Config.Labels, capsuleID, "capsule"); err != nil {
		return nil, err
	}
	token, err := p.tokens.load(capsuleID)
	if err != nil {
		return nil, err
	}
	sup, err := p.supervisorClient(insp.Container, token)
	if err != nil {
		return nil, err
	}
	p.cacheRuntimeClient(resourceID, sup)
	return sup, nil
}
