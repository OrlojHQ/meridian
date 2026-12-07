// Package agentsandbox implements Meridian Capsules with the Kubernetes Agent
// Sandbox v1beta1 API.
package agentsandbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	snapshotclient "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxclient "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned"
	sandboxtyped "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/typed/api/v1beta1"
)

const (
	protocolPort = 7777
	workspace    = "/workspace"
	tokenPath    = "/var/run/meridian/token/token"

	labelOwned       = "app.kubernetes.io/managed-by"
	labelCapsuleHash = "meridian.orloj.io/capsule-hash"
	labelRole        = "meridian.orloj.io/role"
	annotationID     = "meridian.orloj.io/capsule-id"
	annotationImage  = "meridian.orloj.io/image-reference"
	annotationClass  = "meridian.orloj.io/class"

	// defaultLifetimeThrottle bounds how often activity or active-run heartbeats
	// update Sandbox.Spec.Lifecycle.ShutdownTime. Shorter TTLs clamp this to
	// TTL/4 so active runs are always extended well before expiry.
	defaultLifetimeThrottle = 5 * time.Minute
)

type Config struct {
	Kubeconfig        string
	Context           string
	InCluster         bool
	Namespace         string
	NamePrefix        string
	Class             string
	Template          string
	Image             string
	RuntimeClass      string
	IsolationClass    domain.IsolationClass
	IsolationHandlers []string
	StorageClass      string
	VolumeSize        string
	HomeVolumeSize    string
	TTL               time.Duration
	MemoryLimit       string
	CPULimit          string
	EphemeralLimit    string
	OperationTimeout  time.Duration
	StartTimeout      time.Duration
	SetupTimeout      time.Duration
	// MCPWarmPool is how many standby sandboxes to keep per MCP image so
	// the runtime class has already pulled it. Zero disables the pool.
	MCPWarmPool int
}

func (c Config) withDefaults() (Config, error) {
	if c.Namespace == "" {
		c.Namespace = "meridian"
	}
	if c.NamePrefix == "" {
		c.NamePrefix = "meridian"
	}
	if c.Image == "" {
		c.Image = domain.LocalCapsuleImage
	}
	if c.VolumeSize == "" {
		c.VolumeSize = "10Gi"
	}
	if c.HomeVolumeSize == "" {
		c.HomeVolumeSize = "2Gi"
	}
	if c.MemoryLimit == "" {
		c.MemoryLimit = "2Gi"
	}
	if c.CPULimit == "" {
		c.CPULimit = "2"
	}
	if c.EphemeralLimit == "" {
		c.EphemeralLimit = "2Gi"
	}
	if c.TTL == 0 {
		c.TTL = 24 * time.Hour
	}
	if c.OperationTimeout == 0 {
		c.OperationTimeout = 2 * time.Minute
	}
	if c.StartTimeout == 0 {
		c.StartTimeout = 10 * time.Minute
	}
	if c.SetupTimeout == 0 {
		c.SetupTimeout = 10 * time.Minute
	}
	for name, value := range map[string]string{
		"namespace": c.Namespace, "name prefix": c.NamePrefix, "class": c.Class,
		"template": c.Template, "image": c.Image, "runtime class": c.RuntimeClass,
		"storage class": c.StorageClass,
	} {
		if strings.ContainsAny(value, "\x00\r\n") {
			return Config{}, fmt.Errorf("%w: Agent Sandbox %s is invalid", domain.ErrInvalid, name)
		}
	}
	if c.InCluster && c.Kubeconfig != "" {
		return Config{}, fmt.Errorf("%w: in-cluster and kubeconfig are mutually exclusive", domain.ErrInvalid)
	}
	if c.Context != "" && c.InCluster {
		return Config{}, fmt.Errorf("%w: context cannot be used with in-cluster configuration", domain.ErrInvalid)
	}
	if c.Template != "" {
		return Config{}, fmt.Errorf(
			"%w: agents.x-k8s.io/v1beta1 Sandbox has no templateRef; direct SandboxTemplate adoption is unsupported",
			domain.ErrUnsupported,
		)
	}
	if len(c.NamePrefix) > 46 || len(validation.IsDNS1123Label(c.NamePrefix)) > 0 ||
		len(validation.IsDNS1123Label(c.Namespace)) > 0 {
		return Config{}, fmt.Errorf("%w: namespace or name prefix is not DNS-1123", domain.ErrInvalid)
	}
	if c.RuntimeClass != "" && len(validation.IsDNS1123Subdomain(c.RuntimeClass)) > 0 {
		return Config{}, fmt.Errorf("%w: runtime class is not DNS-1123", domain.ErrInvalid)
	}
	handlers, err := isolationHandlersFromValues(c.IsolationHandlers)
	if err != nil {
		return Config{}, err
	}
	c.IsolationHandlers = handlers
	if c.IsolationClass != "" {
		if c.IsolationClass != domain.IsolationSandbox && c.IsolationClass != domain.IsolationMicroVM {
			return Config{}, fmt.Errorf(
				"%w: declared isolation class must be sandbox or microvm (leave it empty for container), got %q",
				domain.ErrInvalid, c.IsolationClass,
			)
		}
		if c.RuntimeClass == "" {
			return Config{}, fmt.Errorf(
				"%w: isolation class %s requires a runtime class to verify",
				domain.ErrInvalid, c.IsolationClass.Label(),
			)
		}
	}
	if c.IsolationClass == "" && len(c.IsolationHandlers) > 0 {
		return Config{}, fmt.Errorf(
			"%w: isolation handlers require a sandbox or microvm isolation class",
			domain.ErrInvalid,
		)
	}
	for _, handler := range c.IsolationHandlers {
		if builtinHandlers[domain.IsolationSandbox][handler] ||
			builtinHandlers[domain.IsolationMicroVM][handler] {
			return Config{}, fmt.Errorf(
				"%w: isolation handler %q already belongs to a built-in class",
				domain.ErrInvalid, handler,
			)
		}
	}
	if c.StorageClass != "" && len(validation.IsDNS1123Subdomain(c.StorageClass)) > 0 {
		return Config{}, fmt.Errorf("%w: storage class is not DNS-1123", domain.ErrInvalid)
	}
	if len(c.Class) > 256 || len(c.Image) > 1024 || len(c.Kubeconfig) > 4096 {
		return Config{}, fmt.Errorf("%w: Agent Sandbox configuration exceeds limits", domain.ErrInvalid)
	}
	if c.TTL < time.Minute || c.TTL > 30*24*time.Hour ||
		c.OperationTimeout <= 0 || c.StartTimeout <= 0 || c.SetupTimeout <= 0 {
		return Config{}, fmt.Errorf("%w: invalid Agent Sandbox duration", domain.ErrInvalid)
	}
	if c.OperationTimeout+c.StartTimeout+c.SetupTimeout >= c.TTL {
		return Config{}, fmt.Errorf(
			"%w: Agent Sandbox TTL must exceed operation, start, and setup timeouts",
			domain.ErrInvalid,
		)
	}
	if c.MCPWarmPool < 0 || c.MCPWarmPool > maxMCPWarmPool {
		return Config{}, fmt.Errorf("%w: MCP warm pool must be between 0 and %d", domain.ErrInvalid, maxMCPWarmPool)
	}
	for name, value := range map[string]string{
		"volume size": c.VolumeSize, "home volume size": c.HomeVolumeSize, "memory limit": c.MemoryLimit,
		"CPU limit": c.CPULimit, "ephemeral storage limit": c.EphemeralLimit,
	} {
		quantity, err := resource.ParseQuantity(value)
		if err != nil || quantity.Sign() <= 0 {
			return Config{}, fmt.Errorf("%w: Agent Sandbox %s is invalid", domain.ErrInvalid, name)
		}
	}
	return c, nil
}

type Provider struct {
	config     Config
	restConfig *rest.Config
	sandboxes  sandboxtyped.SandboxInterface
	core       kubernetes.Interface
	discovery  discovery.DiscoveryInterface
	snapshots  snapshotclient.Interface
	forwarder  Forwarder
	// podAddress resolves capsuled's pod-network address (ADR 0065); tests
	// point it at a local TLS listener.
	podAddress func(*corev1.Pod) (string, error)
	// now returns the current UTC time; tests override it to drive idle-TTL
	// and throttle behavior deterministically.
	now      func() time.Time
	throttle time.Duration

	isolationMu sync.Mutex
	isolation   verifiedRuntimeClass

	apiDiscoveredMu sync.Mutex
	apiDiscovered   bool

	podClientMu sync.RWMutex
	podClients  map[string]*cachedPodClient

	lifetimeMu   sync.Mutex
	lastExtended map[string]time.Time
	knownExpiry  map[string]time.Time
}

func New(config Config) (*Provider, error) {
	resolved, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	restConfig, err := buildRESTConfig(resolved)
	if err != nil {
		return nil, err
	}
	agentClient, err := sandboxclient.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create Agent Sandbox client: %w", err)
	}
	coreClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes client: %w", err)
	}
	snapshotClient, err := snapshotclient.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create VolumeSnapshot client: %w", err)
	}
	return NewWithClients(
		resolved, restConfig, agentClient.AgentsV1beta1().Sandboxes(resolved.Namespace),
		coreClient, coreClient.Discovery(), snapshotClient, NewPortForwarder(restConfig),
	)
}

func NewWithClients(
	config Config,
	restConfig *rest.Config,
	sandboxes sandboxtyped.SandboxInterface,
	core kubernetes.Interface,
	discoveryClient discovery.DiscoveryInterface,
	snapshots snapshotclient.Interface,
	forwarder Forwarder,
) (*Provider, error) {
	resolved, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	if sandboxes == nil || core == nil {
		return nil, fmt.Errorf("%w: Kubernetes clients are required", domain.ErrInvalid)
	}
	return &Provider{
		config: resolved, restConfig: restConfig, sandboxes: sandboxes, core: core,
		discovery: discoveryClient, snapshots: snapshots, forwarder: forwarder,
		podAddress:   defaultPodAddress,
		now:          func() time.Time { return time.Now().UTC() },
		throttle:     defaultLifetimeThrottle,
		podClients:   make(map[string]*cachedPodClient),
		lastExtended: make(map[string]time.Time),
		knownExpiry:  make(map[string]time.Time),
	}, nil
}

func buildRESTConfig(config Config) (*rest.Config, error) {
	if config.InCluster {
		value, err := rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("load in-cluster Kubernetes configuration: %w", err)
		}
		value.Timeout = config.OperationTimeout
		return value, nil
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if config.Kubeconfig != "" {
		rules.ExplicitPath = config.Kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{CurrentContext: config.Context}
	value, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load Kubernetes configuration: %w", err)
	}
	value.Timeout = config.OperationTimeout
	return value, nil
}

func (p *Provider) Close() error {
	p.podClientMu.Lock()
	clients := p.podClients
	p.podClients = nil
	p.podClientMu.Unlock()
	for _, entry := range clients {
		entry.client.CloseIdleConnections()
	}
	return nil
}

func (p *Provider) Capabilities(ctx context.Context) (ports.ProviderCapabilities, error) {
	if p.discovery != nil {
		p.apiDiscoveredMu.Lock()
		discovered := p.apiDiscovered
		p.apiDiscoveredMu.Unlock()
		if !discovered {
			resources, err := p.discovery.ServerResourcesForGroupVersion(
				sandboxv1beta1.GroupVersion.String(),
			)
			if err != nil {
				return ports.ProviderCapabilities{}, fmt.Errorf(
					"discover Agent Sandbox %s API: %w", sandboxv1beta1.GroupVersion, err,
				)
			}
			found := false
			for _, resource := range resources.APIResources {
				if resource.Name == "sandboxes" && resource.Kind == "Sandbox" && resource.Namespaced {
					found = true
					break
				}
			}
			if !found {
				return ports.ProviderCapabilities{}, fmt.Errorf(
					"%w: Agent Sandbox %s does not expose a namespaced Sandbox resource",
					domain.ErrUnsupported, sandboxv1beta1.GroupVersion,
				)
			}
			p.apiDiscoveredMu.Lock()
			p.apiDiscovered = true
			p.apiDiscoveredMu.Unlock()
		}
	}
	// New Capsules get the pod transport in-cluster and port-forward
	// otherwise (ADR 0065).
	transportAvailable := p.newSandboxTransport() == transportPodMTLS || p.forwarder != nil
	verified, err := p.verifyIsolation(ctx)
	if err != nil {
		return ports.ProviderCapabilities{}, err
	}
	p.isolationMu.Lock()
	p.isolation = verified
	p.isolationMu.Unlock()
	class := verified.class
	if class == "" {
		// An empty declaration is legal and reported as container: the
		// operator must opt in to a stronger claim (ADR 0050).
		class = domain.IsolationContainer
	}
	return ports.ProviderCapabilities{
		Version: "agentsandbox/v1beta1@v0.5.6",
		Pause:   true, Run: transportAvailable, Git: transportAvailable,
		Attach: transportAvailable, Structured: transportAvailable,
		Snapshot: transportAvailable, Clone: transportAvailable,
		Preview: transportAvailable, Browse: transportAvailable,
		Delivery: transportAvailable, Coordination: transportAvailable,
		UpgradeImage: true,
		// Only the class the RuntimeClass handler verified, never the
		// declared text (ADR 0050).
		Isolation: class,
	}, nil
}

type SnapshotSupport struct {
	VolumeSnapshotAPI     bool
	StorageClass          bool
	VolumeSnapshotClass   bool
	ApplicationCompatible bool
	Reason                string
}

func (p *Provider) SnapshotSupport(ctx context.Context) SnapshotSupport {
	result := SnapshotSupport{
		ApplicationCompatible: false,
		Reason:                "Meridian Moment v1 requires portable archive metadata and cannot represent a provider-native CSI artifact",
	}
	if p.discovery == nil || p.snapshots == nil || p.config.StorageClass == "" {
		return result
	}
	ctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	if _, err := p.discovery.ServerResourcesForGroupVersion("snapshot.storage.k8s.io/v1"); err == nil {
		result.VolumeSnapshotAPI = true
	}
	storageClass, err := p.core.StorageV1().StorageClasses().Get(
		ctx, p.config.StorageClass, metav1.GetOptions{},
	)
	if err == nil {
		result.StorageClass = true
	}
	if classes, err := p.snapshots.SnapshotV1().VolumeSnapshotClasses().List(
		ctx, metav1.ListOptions{},
	); err == nil && storageClass != nil {
		for _, class := range classes.Items {
			if class.Driver == storageClass.Provisioner {
				result.VolumeSnapshotClass = true
				break
			}
		}
	}
	return result
}

func (p *Provider) Create(
	ctx context.Context,
	request ports.CreateCapsuleRequest,
) (ports.ProviderResource, error) {
	if request.CapsuleID == "" {
		return ports.ProviderResource{}, fmt.Errorf("%w: Capsule ID is required", domain.ErrInvalid)
	}
	name := p.resourceName(request.CapsuleID)
	image := request.ImageReference
	if image == "" {
		image = p.config.Image
	}
	if strings.TrimSpace(image) == "" || strings.ContainsAny(image, "\x00\r\n") {
		return ports.ProviderResource{}, fmt.Errorf("%w: image reference is invalid", domain.ErrInvalid)
	}
	// One publisher for the whole create, wrapped so a start timeout can
	// name the last phase reported. A second publisher would keep its own
	// phase list, and the Connecting report would drop the pull phases.
	lastPhase := domain.PhaseCreatingCapsule
	plan := &ports.StartupPublisher{Report: func(report ports.StartupReport) {
		lastPhase = report.Phase
		if request.ReportStartup != nil {
			request.ReportStartup(report)
		}
	}}
	plan.SetPhases([]domain.StartupPhase{domain.PhaseCreatingCapsule, domain.PhaseConnecting})
	plan.Progress(domain.PhaseCreatingCapsule, 0, 0)
	if err := p.supportsIsolationTransport(); err != nil {
		return ports.ProviderResource{}, err
	}
	opctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	if err := p.recheckIsolation(opctx); err != nil {
		return ports.ProviderResource{}, err
	}
	if err := validateCompanionLaunches(request.Services); err != nil {
		return ports.ProviderResource{}, err
	}
	sandbox, err := p.sandboxes.Get(opctx, name, metav1.GetOptions{})
	if err == nil {
		// If a previous Sandbox for this Capsule is already marked Expired and
		// waiting for controller GC, remove it before creating a fresh one.
		if state, stateErr := sandboxState(sandbox); stateErr == nil && state == ports.ProviderDeleted {
			if _, verifyErr := p.verifySandboxIdentity(sandbox, request.CapsuleID); verifyErr != nil {
				return ports.ProviderResource{}, verifyErr
			}
			if deleteErr := p.Delete(opctx, name); deleteErr != nil {
				return ports.ProviderResource{}, deleteErr
			}
			sandbox, err = p.sandboxes.Create(opctx, p.sandboxWithServices(request.CapsuleID, name, image, request.Services, request.ExcludedPreviewPorts), metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				sandbox, err = p.sandboxes.Get(opctx, name, metav1.GetOptions{})
			}
		}
	} else if apierrors.IsNotFound(err) {
		sandbox, err = p.sandboxes.Create(opctx, p.sandboxWithServices(request.CapsuleID, name, image, request.Services, request.ExcludedPreviewPorts), metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			sandbox, err = p.sandboxes.Get(opctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return ports.ProviderResource{}, mapKubernetesError("create Sandbox", err)
	}
	if err := p.verifySandbox(sandbox, request.CapsuleID, image); err != nil {
		return ports.ProviderResource{}, err
	}
	if sandbox.Spec.Lifecycle.ShutdownTime != nil {
		p.recordLifetime(sandbox.Name, p.clockNow(), sandbox.Spec.Lifecycle.ShutdownTime.Time)
	}
	transport, err := sandboxTransport(sandbox)
	if err != nil {
		return ports.ProviderResource{}, err
	}
	var (
		token    string
		tokenErr error
		tlsErr   error
	)
	if transport == transportPodMTLS {
		// Create token and pod TLS Secrets in parallel so the Pod can mount
		// both projections without serial API round-trips.
		var secretGroup sync.WaitGroup
		secretGroup.Add(2)
		go func() {
			defer secretGroup.Done()
			token, tokenErr = p.ensureTokenSecret(opctx, sandbox, request.CapsuleID)
		}()
		go func() {
			defer secretGroup.Done()
			_, tlsErr = p.ensurePodTLSSecret(opctx, sandbox, request.CapsuleID)
		}()
		secretGroup.Wait()
		if tokenErr != nil {
			return ports.ProviderResource{}, tokenErr
		}
		if tlsErr != nil {
			return ports.ProviderResource{}, tlsErr
		}
	} else {
		token, err = p.ensureTokenSecret(opctx, sandbox, request.CapsuleID)
		if err != nil {
			return ports.ProviderResource{}, err
		}
	}
	if len(request.Services) > 0 {
		plan.Progress(domain.PhaseStartingServices, 0, 0)
		if err := p.ensureServicesSecret(opctx, sandbox, request.CapsuleID, request.Services); err != nil {
			return ports.ProviderResource{}, err
		}
	}
	startCtx, startCancel := context.WithTimeout(ctx, p.config.StartTimeout)
	defer startCancel()
	ready, err := p.waitForStateHook(startCtx, name, ports.ProviderReady, func(hookCtx context.Context, sandbox *sandboxv1beta1.Sandbox) error {
		return p.observeSandboxStartup(hookCtx, sandbox, plan)
	})
	if err != nil {
		var pull *domain.StartupFailure
		if errors.As(err, &pull) {
			return ports.ProviderResource{}, pull
		}
		if startCtx.Err() != nil && ctx.Err() == nil {
			return ports.ProviderResource{}, fmt.Errorf(
				"%w: Capsule did not become ready within %s (last phase: %s)",
				domain.ErrStartTimeout, p.config.StartTimeout, lastPhase.Label(),
			)
		}
		return ports.ProviderResource{}, err
	}
	plan.Progress(domain.PhaseConnecting, 0, 0)
	setupContext, setupCancel := context.WithTimeout(ctx, p.config.SetupTimeout)
	defer setupCancel()
	client, session, err := p.runtimeClient(setupContext, name)
	if err != nil {
		return ports.ProviderResource{}, err
	}
	defer session.Close()
	if len(request.Services) > 0 || len(request.ServiceEnv) > 0 || len(request.ExcludedPreviewPorts) > 0 {
		excluded := request.ExcludedPreviewPorts
		if len(excluded) == 0 && len(request.Services) > 0 {
			for _, svc := range request.Services {
				excluded = append(excluded, svc.Port)
			}
		}
		if err := client.ConfigureServices(setupContext, capsuleproto.ServicesConfigRequest{
			Env:                  request.ServiceEnv,
			ExcludedPreviewPorts: excluded,
		}); err != nil {
			return ports.ProviderResource{}, fmt.Errorf("configure Capsule service environment: %w", err)
		}
	}
	repositoryURL, setup := request.RepositoryURL, append([]string(nil), request.Setup...)
	if request.Restore {
		repositoryURL, setup = "", nil
	}
	_ = token // token is consumed by runtimeClient from the Secret after restart, too.
	prepareRequest := capsuleproto.PrepareRequest{
		Force:         request.ForcePreparation,
		RepositoryURL: repositoryURL, Destination: workspace, Setup: setup,
	}
	if request.GitCredential != nil && !request.Restore {
		prepareRequest.GitCredential = &capsuleproto.GitHTTPSCredential{
			Username: request.GitCredential.Username, Password: request.GitCredential.Password,
		}
	}
	_, err = client.Prepare(setupContext, prepareRequest)
	if prepareRequest.GitCredential != nil {
		prepareRequest.GitCredential.Username = ""
		prepareRequest.GitCredential.Password = ""
	}
	if err != nil {
		if repositoryAccess(err) {
			return ports.ProviderResource{}, domain.RepositoryAccessFromURL(request.RepositoryURL)
		}
		return ports.ProviderResource{}, fmt.Errorf("prepare Capsule workspace: %s", domain.RedactFailureText(mapRuntimeError(err).Error()))
	}
	// opctx covered the calls before the Ready wait and has usually expired
	// by now (a cold pull outlasts it), so this lookup gets its own budget.
	imageCtx, imageCancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer imageCancel()
	ready.ImageDigest = p.imageIdentity(imageCtx, sandbox)
	return ready, nil
}

func (p *Provider) Get(ctx context.Context, id string) (ports.ProviderResource, error) {
	if !p.validResourceID(id) {
		return ports.ProviderResource{}, domain.ErrNotFound
	}
	opctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	sandbox, err := p.sandboxes.Get(opctx, id, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		p.invalidatePodClient(id)
		p.forgetLifetime(id)
		return ports.ProviderResource{ID: id, State: ports.ProviderDeleted}, nil
	}
	if err != nil {
		return ports.ProviderResource{}, mapKubernetesError("get Sandbox", err)
	}
	if _, err := p.verifySandboxIdentity(sandbox, ""); err != nil {
		p.invalidatePodClient(id)
		return ports.ProviderResource{}, err
	}
	res, err := p.resource(opctx, sandbox)
	if err != nil || res.State != ports.ProviderReady {
		p.invalidatePodClient(id)
	}
	if err == nil {
		if res.State == ports.ProviderDeleted {
			p.forgetLifetime(id)
		} else if sandbox.Spec.Lifecycle.ShutdownTime != nil {
			p.recordKnownExpiry(sandbox.Name, sandbox.Spec.Lifecycle.ShutdownTime.Time)
		}
	}
	return res, err
}

func (p *Provider) Pause(ctx context.Context, id string) (ports.ProviderResource, error) {
	return p.setOperatingMode(ctx, id, sandboxv1beta1.SandboxOperatingModeSuspended, false)
}

func (p *Provider) Resume(ctx context.Context, id string) (ports.ProviderResource, error) {
	return p.setOperatingMode(ctx, id, sandboxv1beta1.SandboxOperatingModeRunning, true)
}

func (p *Provider) setOperatingMode(
	ctx context.Context,
	id string,
	mode sandboxv1beta1.SandboxOperatingMode,
	extendTTL bool,
) (ports.ProviderResource, error) {
	if !p.validResourceID(id) {
		return ports.ProviderResource{}, domain.ErrNotFound
	}
	p.invalidatePodClient(id)
	opctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	// Resuming runs the Capsule again, so the node's runtime must still prove
	// the declared class. Pausing and deleting intentionally skip the recheck
	// so a paused Capsule survives a RuntimeClass change.
	if mode == sandboxv1beta1.SandboxOperatingModeRunning {
		if err := p.recheckIsolation(opctx); err != nil {
			return ports.ProviderResource{}, err
		}
	}
	err := wait.ExponentialBackoffWithContext(opctx, wait.Backoff{
		Duration: 50 * time.Millisecond, Factor: 1.5, Steps: 8, Cap: time.Second,
	}, func(ctx context.Context) (bool, error) {
		sandbox, err := p.sandboxes.Get(ctx, id, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				p.forgetLifetime(id)
				return false, domain.ErrRuntimeDeleted
			}
			if retryableKubernetesError(err) {
				return false, nil
			}
			return false, mapKubernetesError("get Sandbox", err)
		}
		if _, err := p.verifySandboxIdentity(sandbox, ""); err != nil {
			return false, err
		}
		if state, stateErr := sandboxState(sandbox); stateErr == nil && state == ports.ProviderDeleted {
			p.forgetLifetime(id)
			return false, domain.ErrRuntimeDeleted
		}
		now := p.clockNow()
		target := now.Add(p.config.TTL)
		needsTTL := extendTTL && (sandbox.Spec.Lifecycle.ShutdownTime == nil ||
			sandbox.Spec.Lifecycle.ShutdownTime.Time.Before(target) ||
			sandbox.Spec.Lifecycle.ShutdownPolicy == nil ||
			*sandbox.Spec.Lifecycle.ShutdownPolicy != sandboxv1beta1.ShutdownPolicyDelete)
		if sandbox.Spec.OperatingMode == mode && !needsTTL {
			if extendTTL && sandbox.Spec.Lifecycle.ShutdownTime != nil {
				p.recordLifetime(id, now, sandbox.Spec.Lifecycle.ShutdownTime.Time)
			}
			return true, nil
		}
		copy := sandbox.DeepCopy()
		copy.Spec.OperatingMode = mode
		if needsTTL {
			shutdown := metav1.NewTime(target)
			policy := sandboxv1beta1.ShutdownPolicyDelete
			copy.Spec.Lifecycle.ShutdownTime = &shutdown
			copy.Spec.Lifecycle.ShutdownPolicy = &policy
		}
		_, err = p.sandboxes.Update(ctx, copy, metav1.UpdateOptions{})
		if retryableKubernetesError(err) {
			return false, nil
		}
		if err != nil {
			return false, mapKubernetesError("update Sandbox operating mode", err)
		}
		if needsTTL {
			p.recordLifetime(id, now, target)
		}
		return true, nil
	})
	if err != nil {
		return ports.ProviderResource{}, err
	}
	target := ports.ProviderReady
	if mode == sandboxv1beta1.SandboxOperatingModeSuspended {
		target = ports.ProviderPaused
	}
	return p.waitForState(opctx, id, target)
}

// IdleTTL reports the configured idle lifetime before the Agent Sandbox
// controller deletes an inactive Sandbox and its workspace/home PVCs.
func (p *Provider) IdleTTL() time.Duration {
	return p.config.TTL
}

// RuntimeExpiresAt returns the last observed or written ShutdownTime for id.
func (p *Provider) RuntimeExpiresAt(id string) (time.Time, bool) {
	p.lifetimeMu.Lock()
	defer p.lifetimeMu.Unlock()
	expiry, ok := p.knownExpiry[id]
	return expiry, ok
}

// ExtendLifetime pushes the Sandbox's Lifecycle.ShutdownTime forward to
// now + TTL while keeping ShutdownPolicyDelete. Repeated calls for the same
// Sandbox are throttled unless the Sandbox is nearing expiry.
func (p *Provider) ExtendLifetime(ctx context.Context, id string) error {
	if !p.validResourceID(id) {
		return domain.ErrNotFound
	}
	now := p.clockNow()
	p.lifetimeMu.Lock()
	last, hasLast := p.lastExtended[id]
	known, hasKnown := p.knownExpiry[id]
	p.lifetimeMu.Unlock()
	nearExpiry := hasKnown && !known.IsZero() && known.Sub(now) <= p.extendLead()
	if hasLast && !nearExpiry && !now.Before(last) && now.Sub(last) < p.extendThrottle() {
		return nil
	}
	opctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	return wait.ExponentialBackoffWithContext(opctx, wait.Backoff{
		Duration: 50 * time.Millisecond, Factor: 1.5, Steps: 8, Cap: time.Second,
	}, func(ctx context.Context) (bool, error) {
		sandbox, err := p.sandboxes.Get(ctx, id, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				p.invalidatePodClient(id)
				p.forgetLifetime(id)
				return false, domain.ErrRuntimeDeleted
			}
			if retryableKubernetesError(err) {
				return false, nil
			}
			return false, mapKubernetesError("get Sandbox for lifetime extension", err)
		}
		if _, err := p.verifySandboxIdentity(sandbox, ""); err != nil {
			return false, err
		}
		if state, stateErr := sandboxState(sandbox); stateErr == nil && state == ports.ProviderDeleted {
			p.invalidatePodClient(id)
			p.forgetLifetime(id)
			return false, domain.ErrRuntimeDeleted
		}
		now := p.clockNow()
		target := now.Add(p.config.TTL)
		if sandbox.Spec.Lifecycle.ShutdownTime != nil &&
			!sandbox.Spec.Lifecycle.ShutdownTime.Time.Before(target) &&
			sandbox.Spec.Lifecycle.ShutdownPolicy != nil &&
			*sandbox.Spec.Lifecycle.ShutdownPolicy == sandboxv1beta1.ShutdownPolicyDelete {
			p.recordLifetime(id, now, sandbox.Spec.Lifecycle.ShutdownTime.Time)
			return true, nil
		}
		updated := sandbox.DeepCopy()
		shutdown := metav1.NewTime(target)
		policy := sandboxv1beta1.ShutdownPolicyDelete
		updated.Spec.Lifecycle.ShutdownTime = &shutdown
		updated.Spec.Lifecycle.ShutdownPolicy = &policy
		_, err = p.sandboxes.Update(ctx, updated, metav1.UpdateOptions{})
		if retryableKubernetesError(err) {
			return false, nil
		}
		if err != nil {
			return false, mapKubernetesError("extend Sandbox lifetime", err)
		}
		p.recordLifetime(id, now, target)
		return true, nil
	})
}

func (p *Provider) extendLifetimeBestEffort(ctx context.Context, id string) {
	if ctx.Err() != nil {
		return
	}
	_ = p.ExtendLifetime(ctx, id)
}

func (p *Provider) clockNow() time.Time {
	if p.now != nil {
		return p.now().UTC()
	}
	return time.Now().UTC()
}

func (p *Provider) extendThrottle() time.Duration {
	throttle := p.throttle
	if throttle <= 0 {
		throttle = defaultLifetimeThrottle
	}
	if quarter := p.config.TTL / 4; quarter > 0 && quarter < throttle {
		throttle = quarter
	}
	return throttle
}

func (p *Provider) extendLead() time.Duration {
	lead := 2 * p.extendThrottle()
	if half := p.config.TTL / 2; half > 0 && lead > half {
		lead = half
	}
	return lead
}

func (p *Provider) recordLifetime(id string, extendedAt, expiry time.Time) {
	p.lifetimeMu.Lock()
	if p.lastExtended == nil {
		p.lastExtended = make(map[string]time.Time)
	}
	if p.knownExpiry == nil {
		p.knownExpiry = make(map[string]time.Time)
	}
	p.lastExtended[id] = extendedAt.UTC()
	if !expiry.IsZero() {
		p.knownExpiry[id] = expiry.UTC()
	}
	p.lifetimeMu.Unlock()
}

func (p *Provider) recordKnownExpiry(id string, expiry time.Time) {
	if expiry.IsZero() {
		return
	}
	p.lifetimeMu.Lock()
	if p.knownExpiry == nil {
		p.knownExpiry = make(map[string]time.Time)
	}
	p.knownExpiry[id] = expiry.UTC()
	p.lifetimeMu.Unlock()
}

func (p *Provider) forgetLifetime(id string) {
	p.lifetimeMu.Lock()
	delete(p.lastExtended, id)
	delete(p.knownExpiry, id)
	p.lifetimeMu.Unlock()
}

// sessionDir is the memory-backed directory capsuled keeps short-lived
// session credentials and git helpers in (ADR 0064).
const sessionDir = "/run/meridian-session"

// UpgradeImage updates a Sandbox's container image while preserving the
// Sandbox object and its workspace/home PVCs (ADR 0064). Agent Sandbox v0.5.6
// does not replace an existing Pod on a PodTemplate image edit alone, so a
// running Sandbox cycles OperatingMode through Suspended → Running using only
// existing sandboxes:update RBAC; a paused Sandbox updates its image in place
// with zero Pod churn. Preparation is skipped completely. A Sandbox created
// before ADR 0064 also gains the session mount the new capsuled needs; its
// volumeClaimTemplates are immutable, so it keeps its EmptyDir home.
func (p *Provider) UpgradeImage(
	ctx context.Context,
	request ports.UpgradeCapsuleRequest,
) (ports.ProviderResource, error) {
	if !p.validResourceID(request.ResourceID) {
		return ports.ProviderResource{}, domain.ErrNotFound
	}
	p.invalidatePodClient(request.ResourceID)
	if strings.TrimSpace(request.ImageReference) == "" || strings.ContainsAny(request.ImageReference, "\x00\r\n") {
		return ports.ProviderResource{}, fmt.Errorf("%w: image reference is invalid", domain.ErrInvalid)
	}
	opctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	// Re-verify RuntimeClass isolation before running a replacement Pod (ADR 0050).
	if !request.Paused {
		if err := p.recheckIsolation(opctx); err != nil {
			return ports.ProviderResource{}, err
		}
	}
	migrate, err := p.preparePodMTLSMigration(opctx, request)
	if err != nil {
		return ports.ProviderResource{}, err
	}
	var previousSpec *corev1.PodSpec
	var previousAnnotation, previousTransport string
	var wasSuspended bool
	err = p.updateSandbox(opctx, request, func(sandbox *sandboxv1beta1.Sandbox) {
		if previousSpec == nil {
			previousSpec = sandbox.Spec.PodTemplate.Spec.DeepCopy()
			previousAnnotation = sandbox.Annotations[annotationImage]
			previousTransport = sandbox.Annotations[annotationTransport]
			wasSuspended = sandbox.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended
		}
		sandbox.Spec.PodTemplate.Spec.Containers[0].Image = request.ImageReference
		migrateSessionMount(&sandbox.Spec.PodTemplate.Spec)
		if sandbox.Annotations == nil {
			sandbox.Annotations = make(map[string]string)
		}
		sandbox.Annotations[annotationImage] = request.ImageReference
		if migrate {
			// The release image's capsuled has the pod listener, so the
			// upgrade is when a pre-ADR 0065 Sandbox moves off port-forward.
			applyPodMTLS(&sandbox.Spec.PodTemplate.Spec, sandbox.Name)
			sandbox.Annotations[annotationTransport] = transportPodMTLS
		}
	})
	if err != nil {
		return ports.ProviderResource{}, err
	}

	if request.Paused || wasSuspended {
		if !wasSuspended {
			if _, err := p.setOperatingMode(ctx, request.ResourceID, sandboxv1beta1.SandboxOperatingModeSuspended, false); err != nil {
				return ports.ProviderResource{}, err
			}
		}
		return ports.ProviderResource{
			ID: request.ResourceID, State: ports.ProviderPaused, ImageDigest: request.ImageReference,
		}, nil
	}

	// rollback restores the whole previous Pod template, not only the image,
	// and boots it again. Its own failure joins the upgrade error.
	rollback := func(upgradeErr error) (ports.ProviderResource, error) {
		rbCtx, rbCancel := context.WithTimeout(context.WithoutCancel(ctx), p.config.OperationTimeout)
		defer rbCancel()
		if err := p.updateSandbox(rbCtx, request, func(sandbox *sandboxv1beta1.Sandbox) {
			sandbox.Spec.PodTemplate.Spec = *previousSpec.DeepCopy()
			if sandbox.Annotations == nil {
				sandbox.Annotations = make(map[string]string)
			}
			sandbox.Annotations[annotationImage] = previousAnnotation
			if previousTransport == "" {
				delete(sandbox.Annotations, annotationTransport)
			} else {
				sandbox.Annotations[annotationTransport] = previousTransport
			}
		}); err != nil {
			return ports.ProviderResource{}, errors.Join(upgradeErr, fmt.Errorf("restore previous Sandbox image: %w", err))
		}
		if _, err := p.setOperatingMode(rbCtx, request.ResourceID, sandboxv1beta1.SandboxOperatingModeSuspended, false); err != nil {
			return ports.ProviderResource{}, errors.Join(upgradeErr, fmt.Errorf("suspend upgraded Sandbox: %w", err))
		}
		startCtx, startCancel := context.WithTimeout(context.WithoutCancel(ctx), p.config.StartTimeout)
		defer startCancel()
		if _, err := p.setOperatingMode(startCtx, request.ResourceID, sandboxv1beta1.SandboxOperatingModeRunning, false); err != nil {
			return ports.ProviderResource{}, errors.Join(upgradeErr, fmt.Errorf("restart previous Sandbox: %w", err))
		}
		return ports.ProviderResource{}, upgradeErr
	}

	if _, err := p.setOperatingMode(ctx, request.ResourceID, sandboxv1beta1.SandboxOperatingModeSuspended, false); err != nil {
		return rollback(err)
	}
	startCtx, startCancel := context.WithTimeout(ctx, p.config.StartTimeout)
	defer startCancel()
	ready, err := p.setOperatingMode(startCtx, request.ResourceID, sandboxv1beta1.SandboxOperatingModeRunning, false)
	if err != nil {
		return rollback(err)
	}
	imageCtx, imageCancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer imageCancel()
	if sandbox, getErr := p.sandboxes.Get(imageCtx, request.ResourceID, metav1.GetOptions{}); getErr == nil {
		ready.ImageDigest = p.imageIdentity(imageCtx, sandbox)
	}
	return ready, nil
}

// preparePodMTLSMigration reports whether an upgrade moves the Sandbox to the
// pod transport, and creates its TLS Secret first so the replacement Pod can
// mount it. Only an in-cluster daemon migrates; the Secret is owned by the
// Sandbox, so a rolled-back upgrade leaves nothing unowned behind.
func (p *Provider) preparePodMTLSMigration(
	ctx context.Context,
	request ports.UpgradeCapsuleRequest,
) (bool, error) {
	if p.newSandboxTransport() != transportPodMTLS {
		return false, nil
	}
	sandbox, err := p.sandboxes.Get(ctx, request.ResourceID, metav1.GetOptions{})
	if err != nil {
		return false, mapKubernetesError("get Sandbox for upgrade", err)
	}
	capsuleID, err := p.verifySandboxIdentity(sandbox, request.CapsuleID)
	if err != nil {
		return false, err
	}
	transport, err := sandboxTransport(sandbox)
	if err != nil || transport == transportPodMTLS {
		return false, err
	}
	if _, err := p.ensurePodTLSSecret(ctx, sandbox, domain.CapsuleID(capsuleID)); err != nil {
		return false, err
	}
	return true, nil
}

// RecoverUpgrade reports whether a Sandbox whose upgrade a daemon restart
// interrupted runs request.ImageReference (ADR 0064). The Sandbox object is the
// only runtime record, so nothing needs removing; the reconciler brings a
// Suspended Sandbox of a Ready Capsule back up.
func (p *Provider) RecoverUpgrade(
	ctx context.Context,
	request ports.UpgradeCapsuleRequest,
) (ports.ProviderResource, bool, error) {
	if !p.validResourceID(request.ResourceID) {
		return ports.ProviderResource{}, false, domain.ErrNotFound
	}
	opctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	sandbox, err := p.sandboxes.Get(opctx, request.ResourceID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ports.ProviderResource{ID: request.ResourceID, State: ports.ProviderDeleted}, false, nil
	}
	if err != nil {
		return ports.ProviderResource{}, false, mapKubernetesError("get Sandbox for upgrade recovery", err)
	}
	if _, err := p.verifySandboxIdentity(sandbox, request.CapsuleID); err != nil {
		return ports.ProviderResource{}, false, err
	}
	if len(sandbox.Spec.PodTemplate.Spec.Containers) == 0 {
		return ports.ProviderResource{}, false, errors.New("Sandbox pod template has no container")
	}
	resource := ports.ProviderResource{ID: request.ResourceID, ImageDigest: p.imageIdentity(opctx, sandbox)}
	running := request.ImageReference != "" && sandbox.Spec.PodTemplate.Spec.Containers[0].Image == request.ImageReference
	return resource, running, nil
}

// updateSandbox applies mutate to a fresh copy of the Capsule's Sandbox and
// retries conflicts and transient API errors.
func (p *Provider) updateSandbox(
	ctx context.Context,
	request ports.UpgradeCapsuleRequest,
	mutate func(*sandboxv1beta1.Sandbox),
) error {
	return wait.ExponentialBackoffWithContext(ctx, wait.Backoff{
		Duration: 50 * time.Millisecond, Factor: 1.5, Steps: 8, Cap: time.Second,
	}, func(ctx context.Context) (bool, error) {
		sandbox, err := p.sandboxes.Get(ctx, request.ResourceID, metav1.GetOptions{})
		if err != nil {
			if retryableKubernetesError(err) && !apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, mapKubernetesError("get Sandbox for upgrade", err)
		}
		if _, err := p.verifySandboxIdentity(sandbox, request.CapsuleID); err != nil {
			return false, err
		}
		if len(sandbox.Spec.PodTemplate.Spec.Containers) == 0 {
			return false, errors.New("Sandbox pod template has no container")
		}
		updated := sandbox.DeepCopy()
		mutate(updated)
		_, err = p.sandboxes.Update(ctx, updated, metav1.UpdateOptions{})
		if retryableKubernetesError(err) {
			return false, nil
		}
		return err == nil, mapKubernetesError("update Sandbox", err)
	})
}

// migrateSessionMount gives a Pod template written before ADR 0064 the
// memory-backed session directory and the --session-dir flag, without which
// the new capsuled has no writable place for short-lived credentials on a
// read-only root filesystem. It is idempotent.
func migrateSessionMount(spec *corev1.PodSpec) {
	if !slices.ContainsFunc(spec.Volumes, func(volume corev1.Volume) bool { return volume.Name == "session" }) {
		spec.Volumes = append(spec.Volumes, sessionVolume())
	}
	container := &spec.Containers[0]
	if !slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool { return mount.MountPath == sessionDir }) {
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "session", MountPath: sessionDir})
	}
	if !slices.ContainsFunc(container.Args, func(arg string) bool { return strings.HasPrefix(arg, "--session-dir=") }) {
		container.Args = append(container.Args, "--session-dir="+sessionDir)
	}
}

func sessionVolume() corev1.Volume {
	return corev1.Volume{Name: "session", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
		Medium: corev1.StorageMediumMemory, SizeLimit: quantityPointer("16Mi"),
	}}}
}

func (p *Provider) Delete(ctx context.Context, id string) error {
	if !p.validResourceID(id) {
		return domain.ErrNotFound
	}
	p.invalidatePodClient(id)
	p.forgetLifetime(id)
	opctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	sandbox, err := p.sandboxes.Get(opctx, id, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return mapKubernetesError("get Sandbox before delete", err)
	}
	capsuleID, err := p.verifySandboxIdentity(sandbox, "")
	if err != nil {
		return err
	}
	propagation := metav1.DeletePropagationForeground
	if err := p.sandboxes.Delete(opctx, id, metav1.DeleteOptions{
		Preconditions:     &metav1.Preconditions{UID: &sandbox.UID},
		PropagationPolicy: &propagation,
	}); err != nil && !apierrors.IsNotFound(err) {
		return mapKubernetesError("delete Sandbox", err)
	}
	err = wait.PollUntilContextCancel(opctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		current, err := p.sandboxes.Get(ctx, id, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if err != nil {
			if retryableKubernetesError(err) {
				return false, nil
			}
			return false, mapKubernetesError("wait for Sandbox deletion", err)
		}
		if _, err := p.verifySandboxIdentity(current, domain.CapsuleID(capsuleID)); err != nil {
			return false, err
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("wait for Sandbox finalizers: %w", err)
	}
	if err := p.deleteOwnedSecret(opctx, sandbox, domain.CapsuleID(capsuleID), sandbox.Name+"-token", "token"); err != nil {
		return err
	}
	if err := p.deleteOwnedSecret(opctx, sandbox, domain.CapsuleID(capsuleID), servicesSecretName(sandbox.Name), servicesSecretRole); err != nil {
		return err
	}
	return p.deleteOwnedSecret(opctx, sandbox, domain.CapsuleID(capsuleID), podTLSSecretName(sandbox.Name), podTLSRole)
}

func (p *Provider) sandbox(capsuleID domain.CapsuleID, name, image string) *sandboxv1beta1.Sandbox {
	return p.sandboxWithServices(capsuleID, name, image, nil, nil)
}

func (p *Provider) sandboxWithServices(
	capsuleID domain.CapsuleID,
	name, image string,
	services []ports.CapsuleServiceLaunch,
	excludedPreviewPorts []uint16,
) *sandboxv1beta1.Sandbox {
	labels := p.labels(capsuleID, "sandbox")
	transport := p.newSandboxTransport()
	annotations := map[string]string{
		annotationID: string(capsuleID), annotationImage: image, annotationTransport: transport,
	}
	if p.config.Class != "" {
		annotations[annotationClass] = p.config.Class
	}
	runAsNonRoot := true
	allowPrivilegeEscalation := false
	readOnlyRootFilesystem := true
	uid, gid := int64(10001), int64(10001)
	defaultMode := int32(0o400)
	shutdown := metav1.NewTime(p.clockNow().Add(p.config.TTL))
	policy := sandboxv1beta1.ShutdownPolicyDelete
	storageClass := p.config.StorageClass
	sandbox := &sandboxv1beta1.Sandbox{
		TypeMeta: metav1.TypeMeta{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox"},
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: p.config.Namespace, Labels: labels, Annotations: annotations,
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				Service: pointer(false),
				PodTemplate: sandboxv1beta1.PodTemplate{
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: p.labels(capsuleID, "pod")},
					Spec: corev1.PodSpec{
						AutomountServiceAccountToken: pointer(false),
						RuntimeClassName:             optionalPointer(p.config.RuntimeClass),
						SecurityContext: &corev1.PodSecurityContext{
							RunAsNonRoot: &runAsNonRoot, RunAsUser: &uid, RunAsGroup: &gid,
							FSGroup: &gid, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
						},
						Containers: []corev1.Container{{
							Name: "capsule", Image: image, ImagePullPolicy: corev1.PullIfNotPresent,
							Command: []string{"/usr/local/bin/capsuled"},
							Args: []string{"serve", "--listen=127.0.0.1:7777", "--workspace=" + workspace,
								"--session-dir=" + sessionDir,
								"--token-file=" + tokenPath, "--setup-timeout=" + p.config.SetupTimeout.String()},
							WorkingDir: workspace,
							Env:        []corev1.EnvVar{{Name: "HOME", Value: "/home/capsule"}},
							Ports:      []corev1.ContainerPort{{Name: "capsuled", ContainerPort: protocolPort, Protocol: corev1.ProtocolTCP}},
							SecurityContext: &corev1.SecurityContext{
								AllowPrivilegeEscalation: &allowPrivilegeEscalation,
								ReadOnlyRootFilesystem:   &readOnlyRootFilesystem,
								RunAsNonRoot:             &runAsNonRoot,
								Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
								SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
							},
							Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
								corev1.ResourceCPU:              resource.MustParse(p.config.CPULimit),
								corev1.ResourceMemory:           resource.MustParse(p.config.MemoryLimit),
								corev1.ResourceEphemeralStorage: resource.MustParse(p.config.EphemeralLimit),
							}},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "workspace", MountPath: workspace},
								{Name: "home", MountPath: "/home/capsule"},
								{Name: "token", MountPath: "/var/run/meridian/token", ReadOnly: true},
								{Name: "tmp", MountPath: "/tmp"},
								{Name: "session", MountPath: sessionDir},
							},
							StartupProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{
									"/usr/local/bin/capsuled", "healthcheck",
								}}},
								PeriodSeconds: 1, TimeoutSeconds: 2, FailureThreshold: 30,
							},
							ReadinessProbe: &corev1.Probe{
								// capsuled deliberately listens only on Pod loopback. Kubernetes
								// HTTP probes target the Pod IP, so use the image's bounded local
								// healthcheck command instead of widening protocol ingress.
								ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{
									"/usr/local/bin/capsuled", "healthcheck",
								}}},
								PeriodSeconds: 5, TimeoutSeconds: 2, FailureThreshold: 6,
							},
						}},
						Volumes: []corev1.Volume{
							{Name: "token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName: name + "-token", DefaultMode: &defaultMode,
							}}},
							{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
								Medium: corev1.StorageMediumMemory, SizeLimit: quantityPointer("64Mi"),
							}}},
							sessionVolume(),
						},
					},
				},
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{
					{
						EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{
							Name: "workspace", Labels: p.labels(capsuleID, "workspace"),
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							StorageClassName: optionalPointer(storageClass),
							Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse(p.config.VolumeSize),
							}},
						},
					},
					{
						EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{
							Name: "home", Labels: p.labels(capsuleID, "home"),
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							StorageClassName: optionalPointer(storageClass),
							Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse(p.config.HomeVolumeSize),
							}},
						},
					},
				},
			},
			Lifecycle:     sandboxv1beta1.Lifecycle{ShutdownTime: &shutdown, ShutdownPolicy: &policy},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
	if transport == transportPodMTLS {
		applyPodMTLS(&sandbox.Spec.PodTemplate.Spec, name)
	}
	if len(services) > 0 || len(excludedPreviewPorts) > 0 {
		applyCompanionServicesToPodSpec(&sandbox.Spec.PodTemplate.Spec, name, services, excludedPreviewPorts)
	}
	return sandbox
}

func (p *Provider) ensureTokenSecret(
	ctx context.Context,
	sandbox *sandboxv1beta1.Sandbox,
	capsuleID domain.CapsuleID,
) (string, error) {
	name := sandbox.Name + "-token"
	secrets := p.core.CoreV1().Secrets(p.config.Namespace)
	existing, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		if err := p.verifyOwnedMeta(existing.ObjectMeta, capsuleID, "token"); err != nil {
			return "", err
		}
		if !metav1.IsControlledBy(existing, sandbox) {
			return "", fmt.Errorf("%w: token Secret owner does not match Sandbox", domain.ErrConflict)
		}
		token := existing.Data["token"]
		if len(token) < 32 || len(token) > 128 {
			return "", fmt.Errorf("%w: token Secret is invalid", domain.ErrCorrupt)
		}
		return string(token), nil
	}
	if !apierrors.IsNotFound(err) {
		return "", mapKubernetesError("get token Secret", err)
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate Capsule protocol token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(random)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: p.config.Namespace, Labels: p.labels(capsuleID, "token"),
			Annotations: map[string]string{annotationID: string(capsuleID)},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(
				sandbox, schema.GroupVersionKind{Group: sandboxv1beta1.GroupVersion.Group,
					Version: sandboxv1beta1.GroupVersion.Version, Kind: "Sandbox"},
			)},
		},
		Immutable: pointer(true), Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{"token": []byte(token)},
	}
	created, err := secrets.Create(ctx, secret, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return p.ensureTokenSecret(ctx, sandbox, capsuleID)
	}
	if err != nil {
		return "", mapKubernetesError("create token Secret", err)
	}
	return string(created.Data["token"]), nil
}

// deleteOwnedSecret removes one of a deleted Sandbox's Secrets (its token or
// its pod TLS material) after the same ownership checks as adoption.
func (p *Provider) deleteOwnedSecret(
	ctx context.Context,
	sandbox *sandboxv1beta1.Sandbox,
	capsuleID domain.CapsuleID,
	name, role string,
) error {
	secrets := p.core.CoreV1().Secrets(p.config.Namespace)
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return mapKubernetesError("get "+role+" Secret for cleanup", err)
	}
	if err := p.verifyOwnedMeta(secret.ObjectMeta, capsuleID, role); err != nil {
		return err
	}
	if !metav1.IsControlledBy(secret, sandbox) {
		return fmt.Errorf("%w: %s Secret owner does not match deleted Sandbox", domain.ErrConflict, role)
	}
	if err := secrets.Delete(ctx, secret.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &secret.UID},
	}); err != nil && !apierrors.IsNotFound(err) {
		return mapKubernetesError("delete "+role+" Secret", err)
	}
	return nil
}

func (p *Provider) waitForState(
	ctx context.Context,
	name string,
	target ports.ProviderState,
) (ports.ProviderResource, error) {
	return p.waitForStateHook(ctx, name, target, nil)
}

func (p *Provider) waitForStateHook(
	ctx context.Context,
	name string,
	target ports.ProviderState,
	hook func(context.Context, *sandboxv1beta1.Sandbox) error,
) (ports.ProviderResource, error) {
	var (
		matchedSandbox *sandboxv1beta1.Sandbox
		matchedState   ports.ProviderState
		lastError      error
	)
	err := wait.PollUntilContextCancel(ctx, 200*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		sandbox, err := p.sandboxes.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if retryableKubernetesError(err) {
				lastError = err
				return false, nil
			}
			return false, mapKubernetesError("poll Sandbox", err)
		}
		if _, err := p.verifySandboxIdentity(sandbox, ""); err != nil {
			return false, err
		}
		if hook != nil {
			if err := hook(ctx, sandbox); err != nil {
				return false, err
			}
		}
		state, err := sandboxState(sandbox)
		if err != nil {
			return false, err
		}
		if state == target {
			matchedSandbox = sandbox
			matchedState = state
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		if lastError != nil {
			return ports.ProviderResource{}, fmt.Errorf(
				"wait for Sandbox %s: %w (last API error: %v)", target, err, lastError,
			)
		}
		return ports.ProviderResource{}, fmt.Errorf("wait for Sandbox %s: %w", target, err)
	}
	result := ports.ProviderResource{ID: matchedSandbox.Name, State: matchedState}
	if matchedState == ports.ProviderReady {
		result.ImageDigest = p.imageIdentity(ctx, matchedSandbox)
	} else if matchedState != ports.ProviderDeleted {
		result.ImageDigest = matchedSandbox.Annotations[annotationImage]
	}
	return result, nil
}

func sandboxState(sandbox *sandboxv1beta1.Sandbox) (ports.ProviderState, error) {
	if sandbox.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended {
		condition := conditionFor(sandbox, sandboxv1beta1.SandboxConditionSuspended)
		if condition != nil && condition.ObservedGeneration >= sandbox.Generation &&
			condition.Status == metav1.ConditionTrue {
			return ports.ProviderPaused, nil
		}
		return ports.ProviderPreparing, nil
	}
	ready := conditionFor(sandbox, sandboxv1beta1.SandboxConditionReady)
	if ready == nil || ready.ObservedGeneration < sandbox.Generation ||
		ready.Status == metav1.ConditionUnknown {
		return ports.ProviderPreparing, nil
	}
	if ready.Status == metav1.ConditionTrue {
		return ports.ProviderReady, nil
	}
	switch ready.Reason {
	case sandboxv1beta1.SandboxReasonDependenciesNotReady,
		sandboxv1beta1.SandboxReasonSuspended:
		return ports.ProviderPreparing, nil
	case sandboxv1beta1.SandboxReasonExpired:
		return ports.ProviderDeleted, nil
	default:
		return "", fmt.Errorf("Sandbox failed readiness: %s", safeReason(ready.Reason))
	}
}

func (p *Provider) resource(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) (ports.ProviderResource, error) {
	state, err := sandboxState(sandbox)
	if err != nil {
		return ports.ProviderResource{}, err
	}
	if state == ports.ProviderDeleted {
		return ports.ProviderResource{ID: sandbox.Name, State: ports.ProviderDeleted}, nil
	}
	digest := sandbox.Annotations[annotationImage]
	if state == ports.ProviderReady {
		digest = p.imageIdentity(ctx, sandbox)
	}
	return ports.ProviderResource{ID: sandbox.Name, State: state, ImageDigest: digest}, nil
}

// safeReason keeps a condition reason that is a short identifier and
// collapses everything else to Unknown: a reason may name a Kubernetes
// condition, but its message is controller and kubelet text that must
// never reach Capsule-facing errors (ADR 0050 vocabulary).
func safeReason(reason string) string {
	if len(reason) == 0 || len(reason) > 64 {
		return "Unknown"
	}
	for index := 0; index < len(reason); index++ {
		character := reason[index]
		letter := ('A' <= character && character <= 'Z') || ('a' <= character && character <= 'z')
		digit := '0' <= character && character <= '9'
		if !letter && (index == 0 || !digit) {
			return "Unknown"
		}
	}
	return reason
}

func conditionFor(sandbox *sandboxv1beta1.Sandbox, kind sandboxv1beta1.ConditionType) *metav1.Condition {
	for index := range sandbox.Status.Conditions {
		if sandbox.Status.Conditions[index].Type == string(kind) {
			return &sandbox.Status.Conditions[index]
		}
	}
	return nil
}

func (p *Provider) imageIdentity(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) string {
	pod, err := p.ownedPod(ctx, sandbox)
	if err == nil {
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == "capsule" && status.ImageID != "" {
				return status.ImageID
			}
		}
	}
	return sandbox.Annotations[annotationImage]
}

// ResourceID returns the Sandbox name Create uses for a Capsule.
func (p *Provider) ResourceID(capsuleID domain.CapsuleID) string {
	return p.resourceName(capsuleID)
}

func (p *Provider) resourceName(capsuleID domain.CapsuleID) string {
	hash := sha256.Sum256([]byte(capsuleID))
	suffix := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(hash[:10]))
	return p.config.NamePrefix + "-" + suffix
}

func (p *Provider) validResourceID(id string) bool {
	return strings.HasPrefix(id, p.config.NamePrefix+"-") &&
		len(id) <= 63 && !strings.ContainsAny(id, "/\\\x00\r\n")
}

func (p *Provider) labels(capsuleID domain.CapsuleID, role string) map[string]string {
	hash := sha256.Sum256([]byte(capsuleID))
	return map[string]string{
		labelOwned: "meridian",
		// Hex keeps the value inside the label-value alphabet: base64url can
		// start with "-" or "_", which Kubernetes rejects (1 in 32 Capsules).
		labelCapsuleHash: hex.EncodeToString(hash[:16]),
		labelRole:        role,
	}
}

func (p *Provider) verifySandbox(
	sandbox *sandboxv1beta1.Sandbox,
	capsuleID domain.CapsuleID,
	image string,
) error {
	if _, err := p.verifySandboxIdentity(sandbox, capsuleID); err != nil {
		return err
	}
	if err := p.adoptIsolation(sandbox); err != nil {
		return err
	}
	if sandbox.Annotations[annotationImage] != image {
		return fmt.Errorf("%w: adopted Sandbox image differs", domain.ErrConflict)
	}
	if _, err := sandboxTransport(sandbox); err != nil {
		return err
	}
	return nil
}

// supportsIsolationTransport refuses a microvm Capsule an out-of-cluster
// daemon could never reach: Kubernetes port-forward dials the pod's host
// network namespace, and a Kata guest is not there (ADR 0065).
func (p *Provider) supportsIsolationTransport() error {
	return CheckIsolationTransport(p.config)
}

// CheckIsolationTransport lets meridiand refuse to start a microvm
// installation it could not reach, before it creates anything.
func CheckIsolationTransport(config Config) error {
	if config.IsolationClass == domain.IsolationMicroVM && !config.InCluster {
		return fmt.Errorf(
			"%w: microvm Capsules need an in-cluster control plane; port-forward cannot reach a Kata guest (ADR 0065)",
			domain.ErrUnsupported,
		)
	}
	return nil
}

func (p *Provider) verifySandboxIdentity(
	sandbox *sandboxv1beta1.Sandbox,
	expected domain.CapsuleID,
) (string, error) {
	if sandbox == nil || sandbox.Namespace != p.config.Namespace {
		return "", fmt.Errorf("%w: Sandbox namespace does not match", domain.ErrConflict)
	}
	if sandbox.UID == "" {
		return "", fmt.Errorf("%w: Sandbox UID is missing", domain.ErrCorrupt)
	}
	actual := domain.CapsuleID(sandbox.Annotations[annotationID])
	if err := p.verifyOwnedMeta(sandbox.ObjectMeta, expected, "sandbox"); err != nil {
		return "", err
	}
	if actual == "" || p.resourceName(actual) != sandbox.Name {
		return "", fmt.Errorf("%w: Sandbox name and ownership identity disagree", domain.ErrConflict)
	}
	return string(actual), nil
}

func (p *Provider) verifyOwnedMeta(meta metav1.ObjectMeta, expected domain.CapsuleID, role string) error {
	if meta.Labels[labelOwned] != "meridian" || meta.Labels[labelRole] != role {
		return fmt.Errorf("%w: Kubernetes resource is not owned by Meridian", domain.ErrConflict)
	}
	actual := domain.CapsuleID(meta.Annotations[annotationID])
	if actual == "" {
		// Child resources use the collision-resistant label while the Secret's
		// full identity remains available through its controlling Sandbox.
		if expected == "" || meta.Labels[labelCapsuleHash] != p.labels(expected, role)[labelCapsuleHash] {
			return fmt.Errorf("%w: Kubernetes resource ownership identity is missing", domain.ErrConflict)
		}
		return nil
	}
	if expected != "" && actual != expected {
		return fmt.Errorf("%w: Kubernetes resource belongs to another Capsule", domain.ErrConflict)
	}
	if meta.Labels[labelCapsuleHash] != p.labels(actual, role)[labelCapsuleHash] {
		return fmt.Errorf("%w: Kubernetes resource ownership hash disagrees", domain.ErrConflict)
	}
	return nil
}

func mapKubernetesError(operation string, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case apierrors.IsNotFound(err):
		return domain.ErrNotFound
	case apierrors.IsConflict(err), apierrors.IsAlreadyExists(err):
		return fmt.Errorf("%w: %s: %v", domain.ErrConflict, operation, err)
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return fmt.Errorf("%w: %s: %v", domain.ErrInvalid, operation, err)
	default:
		return fmt.Errorf("%s: %w", operation, err)
	}
}

func retryableKubernetesError(err error) bool {
	return err != nil &&
		!apierrors.IsForbidden(err) &&
		!apierrors.IsUnauthorized(err) &&
		!apierrors.IsInvalid(err) &&
		!apierrors.IsBadRequest(err)
}

func pointer[T any](value T) *T { return &value }

func optionalPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func quantityPointer(value string) *resource.Quantity {
	quantity := resource.MustParse(value)
	return &quantity
}

func bounded(value string, limit int) string {
	value = strings.ReplaceAll(value, "\x00", "")
	if len(value) > limit {
		return value[:limit]
	}
	return value
}

var _ ports.CapsuleProvider = (*Provider)(nil)
var _ ports.CapsuleRuntime = (*Provider)(nil)
var _ ports.WorkspaceSnapshotter = (*Provider)(nil)
var _ ports.PreviewRuntime = (*Provider)(nil)
var _ ports.RuntimeLifetime = (*Provider)(nil)
