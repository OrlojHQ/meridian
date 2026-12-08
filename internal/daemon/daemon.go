// Package daemon composes the local Meridian control plane.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/apiauth"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/artifacts"
	"github.com/OrlojHQ/meridian/internal/datadir"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/gatewaytls"
	"github.com/OrlojHQ/meridian/internal/gitgateway"
	"github.com/OrlojHQ/meridian/internal/githubauth"
	"github.com/OrlojHQ/meridian/internal/githubci"
	"github.com/OrlojHQ/meridian/internal/httpapi"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/observability"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	agentsandboxprovider "github.com/OrlojHQ/meridian/internal/provider/agentsandbox"
	dockerprovider "github.com/OrlojHQ/meridian/internal/provider/docker"
	"github.com/OrlojHQ/meridian/internal/providergateway"
	"github.com/OrlojHQ/meridian/internal/screengateway"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	"github.com/OrlojHQ/meridian/internal/system"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

type Config struct {
	ProviderGatewayURL string
	Provider           string
	Listen             string
	PreviewListen      string
	DataDir            string
	// DataLease tunes the data directory lease; zero uses the defaults.
	DataLease              datadir.Options
	APITokenFile           string
	AllowNonLoopback       bool
	TranscriptKeyFile      string
	SecretKeyFile          string
	IdlePause              time.Duration
	IdleScanInterval       time.Duration
	RuntimeRefresh         time.Duration
	MaxLiveCapsules        int
	MaxWarmMCPs            int
	MaxCapsuleServices     int
	MaxCompanionContainers int
	ScreenImage            string
	MaxWarmScreens         int
	OfficialPackTag        string
	Logger                 *log.Logger
	Docker                 dockerprovider.Config
	DockerCPUs             float64
	AgentSandbox           agentsandboxprovider.Config
	Observability          observability.Config

	// AuditRetention deletes audit records older than this; zero keeps
	// every record (ADR 0046).
	AuditRetention time.Duration

	// OIDC configures team mode sign-in (ADR 0046). An empty issuer keeps
	// the installation in single-user mode.
	OIDC OIDCConfig

	// ProviderGatewayAllowPrivateHTTP lets custom provider connections opt in
	// to plaintext HTTP upstreams on private-network addresses.
	ProviderGatewayAllowPrivateHTTP bool
	// DeliveryPush is how an approved push leaves the Station (ADR 0054):
	// "gateway" (the default) pushes through the Station Git gateway and
	// keeps the source-host credential out of Capsules; "capsule" keeps the
	// ADR 0020 push for an installation with no gateway.
	DeliveryPush string
	// ProviderGatewayListen is the local provider gateway's listen address
	// (ADR 0037): empty chooses one from the Docker engine, "off" disables
	// it. It applies only to Docker without ProviderGatewayURL.
	ProviderGatewayListen string

	// RequireIsolation is an installation-wide floor (ADR 0050): when set,
	// the daemon refuses to start unless the provider's verified isolation
	// class is at least this strong.
	RequireIsolation domain.IsolationClass

	// GitHubOAuthClientID is the public client id for the GitHub device
	// flow (ADR 0051). Empty disables that flow. It is not a secret.
	GitHubOAuthClientID string
	// GitHubCLIPath is an absolute gh binary. Empty discovers one on PATH
	// and in the usual install locations. It is not a secret.
	GitHubCLIPath string
}

// testProvider replaces provider construction when tests call UseTestProvider.
// Production leaves it nil and builds Docker or Agent Sandbox from Config.
var testProvider func(context.Context, Config) (ports.CapsuleProvider, func() error, error)

// Run serves the local control plane until ctx ends. Stopping it, during
// startup or after, is a clean shutdown and returns nil.
func Run(ctx context.Context, config Config) error {
	err := run(ctx, config)
	// A stop during startup ends whichever step was running with the
	// context's error; that is the requested shutdown, not a failure.
	if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return nil
	}
	return err
}

func run(ctx context.Context, config Config) error {
	if config.Provider != "docker" && config.Provider != "agentsandbox" {
		return fmt.Errorf("unsupported provider %q (supported: docker, agentsandbox)", config.Provider)
	}
	if config.RequireIsolation != "" && !config.RequireIsolation.Valid() {
		return fmt.Errorf("%w: unknown isolation class %q", domain.ErrInvalid, config.RequireIsolation)
	}
	if config.Provider == "agentsandbox" {
		if err := agentsandboxprovider.CheckIsolationTransport(config.AgentSandbox); err != nil {
			return err
		}
	}
	if config.Listen == "" {
		return fmt.Errorf("listen address is required")
	}
	if err := ValidateProviderGatewayListen(config); err != nil {
		return err
	}
	switch config.DeliveryPush {
	case "", DeliveryPushGateway, DeliveryPushCapsule:
	default:
		return fmt.Errorf("--delivery-push must be %q or %q", DeliveryPushGateway, DeliveryPushCapsule)
	}
	// A fresh install has no data directory yet. Create it private, as the
	// store did before the lease ran first; an existing directory keeps its
	// mode, and the lease still refuses a symlink or a non-directory.
	if err := os.MkdirAll(config.DataDir, 0o700); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	// Take the data directory before anything writes to it. A second daemon
	// on the same directory, even across a VM boundary, corrupts SQLite.
	lease, err := datadir.Acquire(ctx, config.DataDir, "meridiand", config.DataLease)
	if err != nil {
		return fmt.Errorf("acquire data directory: %w", err)
	}
	defer lease.Release()
	apiTokenPath := config.APITokenFile
	if apiTokenPath == "" {
		apiTokenPath = apiauth.DefaultTokenPath(config.DataDir)
	}
	apiToken, err := apiauth.OpenOrCreateToken(apiTokenPath)
	if err != nil {
		return fmt.Errorf("initialize API authentication: %w", err)
	}
	if err := ValidateAPIListenAddress(config.Listen, config.AllowNonLoopback, apiToken != nil); err != nil {
		return err
	}
	if config.PreviewListen == "" {
		config.PreviewListen = "127.0.0.1:8081"
	}
	if err := ValidatePreviewListenAddress(config.PreviewListen); err != nil {
		return err
	}
	if config.Logger == nil {
		config.Logger = log.Default()
	}
	if config.Provider == "agentsandbox" && config.AgentSandbox.RuntimeClass != "" &&
		config.AgentSandbox.IsolationClass == "" {
		config.Logger.Printf(
			"WARNING: --agentsandbox-runtime-class is set without --agentsandbox-isolation-class; " +
				"meridiand reports the provider isolation as container (ADR 0050)",
		)
	}
	if err := observability.ValidateMetricsListen(
		config.Observability.MetricsListen,
		config.Observability.AllowUnsafeMetricsBind,
	); err != nil {
		return err
	}
	shutdownTracing, err := observability.SetupTracing(ctx, config.Observability)
	if err != nil {
		return err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(shutdownCtx); err != nil {
			config.Logger.Printf("trace shutdown failed: %v", err)
		}
	}()
	metrics := observability.NewMetrics()

	listener, err := net.Listen("tcp", config.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	previewListener, err := net.Listen("tcp", config.PreviewListen)
	if err != nil {
		_ = listener.Close()
		return fmt.Errorf("listen for previews: %w", err)
	}
	var metricsListener net.Listener
	if config.Observability.MetricsListen != "" {
		metricsListener, err = net.Listen("tcp", config.Observability.MetricsListen)
		if err != nil {
			_ = listener.Close()
			_ = previewListener.Close()
			return fmt.Errorf("listen for metrics: %w", err)
		}
	}
	handler := newSwitchHandler()
	previewHandler := newSwitchHandler()
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	httpServer := &http.Server{
		Handler:           handler,
		Protocols:         &protocols,
		ReadHeaderTimeout: 15 * time.Second,
		// Normal JSON routes apply bounded per-request read deadlines while
		// leaving attachment uploads room to finish over slower external links.
		ReadTimeout: 0,
		// SSE responses legitimately outlive ordinary request deadlines, and
		// WebSockets take over the connection after upgrade. Keep WriteTimeout
		// disabled globally while handlers retain explicit body/frame limits.
		WriteTimeout: 0,
		IdleTimeout:  60 * time.Second,
	}
	previewHTTPServer := &http.Server{
		Handler:           previewHandler,
		Protocols:         &protocols,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       0,
		WriteTimeout:      0,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	metricsHTTPServer := &http.Server{
		Handler:           metrics.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	serverErrors := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrors <- err
		}
		close(serverErrors)
	}()
	previewServerErrors := make(chan error, 1)
	go func() {
		err := previewHTTPServer.Serve(previewListener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			previewServerErrors <- err
		}
		close(previewServerErrors)
	}()
	metricsServerErrors := make(chan error, 1)
	if metricsListener != nil {
		go func() {
			err := metricsHTTPServer.Serve(metricsListener)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				metricsServerErrors <- err
			}
			close(metricsServerErrors)
		}()
	}
	defer httpServer.Close()
	defer previewHTTPServer.Close()
	defer metricsHTTPServer.Close()

	store, err := sqlite.Open(ctx, config.DataDir)
	if err != nil {
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return err
	}
	defer store.Close()
	secretKeyPath := config.SecretKeyFile
	if secretKeyPath == "" {
		secretKeyPath = secrets.DefaultKeyPath(config.DataDir)
	}
	allowSecretKeyCreate := true
	if err := store.View(ctx, func(reader ports.Reader) error {
		connections, connectionErr := reader.ListProviderConnections(ctx)
		if connectionErr != nil {
			return connectionErr
		}
		if len(connections) > 0 {
			allowSecretKeyCreate = false
		}
		setups, setupErr := reader.ListHarnessSetups(ctx)
		if setupErr != nil {
			return setupErr
		}
		if len(setups) > 0 {
			allowSecretKeyCreate = false
		}
		// Any owner's secret means the installation key already exists.
		items, _, err := reader.ListSecrets(ctx, "", ports.Page{Limit: 1})
		if err == nil && len(items) > 0 {
			allowSecretKeyCreate = false
		}
		return err
	}); err != nil {
		return fmt.Errorf("inspect stored credentials: %w", err)
	}
	// Sealed companion service secrets and credentials also mean the key
	// already exists (ADR 0077).
	if sealed, err := store.HasSealedServiceEnvelopes(ctx); err != nil {
		return fmt.Errorf("inspect stored credentials: %w", err)
	} else if sealed {
		allowSecretKeyCreate = false
	}
	secretKey, err := secrets.OpenOrCreateKey(secretKeyPath, allowSecretKeyCreate)
	if err != nil {
		return fmt.Errorf("initialize credential encryption: %w", err)
	}
	defer secretKey.Zero()
	// Bind each credential envelope sealed before owners existed to its
	// row's owner, before anything can open one (ADR 0046). This daemon
	// holds the data-directory lease, so no other writer races it.
	rewrapped, err := app.BindEnvelopeOwners(ctx, store, secretKey)
	if err != nil {
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return fmt.Errorf("bind credential envelopes to owners: %w", err)
	}
	if rewrapped.Secrets+rewrapped.Connections+rewrapped.SetupRevisions > 0 {
		config.Logger.Printf("bound %d secret, %d connection, and %d setup revision envelopes to their owners",
			rewrapped.Secrets, rewrapped.Connections, rewrapped.SetupRevisions)
	}
	if rewrapped.Unreadable > 0 {
		config.Logger.Printf("%d credential envelopes do not open with the installation key and were left unchanged",
			rewrapped.Unreadable)
	}
	transcriptKeyPath := config.TranscriptKeyFile
	if transcriptKeyPath == "" {
		transcriptKeyPath = transcripts.DefaultKeyPath(config.DataDir)
	}
	transcriptKey, err := transcripts.OpenOrCreateKey(transcriptKeyPath)
	if err != nil {
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return fmt.Errorf("initialize transcript encryption: %w", err)
	}
	defer transcriptKey.Zero()
	artifactStore, err := artifacts.Open(config.DataDir)
	if err != nil {
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return err
	}

	var provider ports.CapsuleProvider
	var closeProvider func() error
	var gatewayListener net.Listener
	var gatewayOrigin string
	if testProvider != nil {
		var err error
		provider, closeProvider, err = testProvider(ctx, config)
		if err != nil {
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return err
		}
		if closeProvider == nil {
			closeProvider = func() error { return nil }
		}
	} else {
		switch config.Provider {
		case "docker":
			if config.Docker.StateDir == "" {
				config.Docker.StateDir = filepath.Join(config.DataDir, "docker-provider")
			}
			if config.DockerCPUs > 0 {
				config.Docker.NanoCPUs = int64(config.DockerCPUs * 1_000_000_000)
			}
			dockerProvider, err := dockerprovider.New(config.Docker)
			if err != nil {
				_ = httpServer.Close()
				_ = previewHTTPServer.Close()
				return fmt.Errorf("initialize Docker provider: %w", err)
			}
			provider = dockerProvider
			closeProvider = dockerProvider.Close
			if config.ProviderGatewayURL == "" && config.ProviderGatewayListen != LocalGatewayOff {
				gatewayListener, gatewayOrigin, err = openLocalGateway(ctx, config.ProviderGatewayListen, dockerProvider)
				switch {
				case err != nil && config.ProviderGatewayListen != "":
					_ = dockerProvider.Close()
					_ = httpServer.Close()
					_ = previewHTTPServer.Close()
					return err
				case err != nil:
					config.Logger.Printf(
						"WARNING: provider connections are unavailable: no local provider gateway (%v); "+
							"set --provider-gateway-listen or --provider-gateway-url", err,
					)
				default:
					defer gatewayListener.Close()
				}
			}
		case "agentsandbox":
			agentSandboxProvider, err := agentsandboxprovider.New(config.AgentSandbox)
			if err != nil {
				_ = httpServer.Close()
				_ = previewHTTPServer.Close()
				return fmt.Errorf("initialize Agent Sandbox provider: %w", err)
			}
			provider = agentSandboxProvider
			closeProvider = agentSandboxProvider.Close
		}
	}
	defer closeProvider()
	providerStarted := time.Now()
	capabilities, err := provider.Capabilities(ctx)
	metrics.ProviderOperation(config.Provider, "capabilities", daemonOperationResult(err), time.Since(providerStarted))
	if err != nil {
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return fmt.Errorf("initialize provider: %w", err)
	}
	config.Logger.Printf("provider %s isolation: %s", config.Provider, capabilities.Isolation.Label())
	if err := checkIsolationFloor(config.RequireIsolation, capabilities.Isolation); err != nil {
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return err
	}
	clock := system.Clock{}
	ids := system.IDs{}
	reconciler := app.NewReconciler(store, provider, clock, ids)
	reconciler.ConfigureSecrets(secretKey)
	reconciler.ConfigureObserver(metrics, config.Provider)
	// ADR 0050: Capsules are created only behind the isolation class the
	// provider verified, which checkIsolationFloor already accepted.
	reconciler.ConfigureIsolation(capabilities.Isolation)
	var snapshotter ports.WorkspaceSnapshotter
	if capabilities.Snapshot {
		snapshotter, _ = provider.(ports.WorkspaceSnapshotter)
		if snapshotter == nil {
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return errors.New("provider advertises Snapshot without implementing it")
		}
		reconciler.ConfigureTemporal(snapshotter, artifactStore)
	}
	var runtime ports.CapsuleRuntime
	if capabilities.Run || capabilities.Git || capabilities.Attach {
		runtime, _ = provider.(ports.CapsuleRuntime)
	}
	service := app.NewService(store, clock, ids, reconciler, runtime)
	service.ConfigureSecrets(secretKey)
	if checks, ok := provider.(ports.CheckRuntime); ok {
		service.ConfigureChecks(checks)
	}
	githubClient := githubauth.New(nil)
	service.ConfigureGitHub(config.GitHubOAuthClientID, githubauth.HostCommands{Path: config.GitHubCLIPath}, githubClient)
	service.ConfigureGitHubApp(config.OIDC.PublicURL, nil)
	service.ConfigureMCPOAuthPublicURL(config.OIDC.PublicURL)
	reconciler.UseInstallationClone(service.CloneInstallationToken)
	reconciler.OnGitHubRefreshStop(service.StopGitHubRefresh)
	reconciler.OnGitHubRefreshStart(service.EnsureGitHubRefresh)
	service.ConfigureGitHubRefreshLog(config.Logger)
	reconciler.ConfigureRepositoryProbe(githubClient)
	reconciler.ConfigureRuntimeRecovery(service.FailStoppedRuntimeRuns)
	reconciler.OnCapsuleSettled(func(ctx context.Context, capsule domain.Capsule) {
		_ = service.AdvanceProjectDeletion(ctx, capsule.ProjectID)
	})
	var gatewayServer *http.Server
	pushInCapsule := config.DeliveryPush == DeliveryPushCapsule
	service.ConfigureDeliveryPushInCapsule(pushInCapsule)
	var mcpRuntime ports.MCPRuntime
	if source, ok := provider.(interface{ MCPRuntime() ports.MCPRuntime }); ok {
		mcpRuntime = source.MCPRuntime()
	}
	mcpBroker := mcpgateway.NewBroker(store, mcpRuntime, config.MaxWarmMCPs)
	go mcpBroker.RunReaper(ctx, time.Second)
	mcpGW := mcpgateway.NewGateway(mcpBroker)
	if mcpRuntime != nil {
		if err := mcpRuntime.CleanupOrphans(ctx); err != nil {
			config.Logger.Printf("WARNING: leftover MCP containers could not be removed: %v", err)
		}
	}
	var serviceRuntime ports.ServiceRuntime
	if source, ok := provider.(interface {
		ServiceRuntime(int) ports.ServiceRuntime
	}); ok {
		serviceRuntime = source.ServiceRuntime(config.MaxCompanionContainers)
	} else if source, ok := provider.(interface{ ServiceRuntime() ports.ServiceRuntime }); ok {
		serviceRuntime = source.ServiceRuntime()
	}
	if serviceRuntime != nil {
		service.ConfigureServices(serviceRuntime, config.MaxCapsuleServices)
		reconciler.ConfigureServices(serviceRuntime)
		if err := serviceRuntime.CleanupOrphanServices(ctx); err != nil {
			config.Logger.Printf("WARNING: leftover companion service resources could not be removed: %v", err)
		}
		defer func() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = serviceRuntime.CleanupOrphanServices(cleanCtx)
		}()
	}
	if gatewayListener != nil {
		authority, err := gatewaytls.NewAuthority(nil, providergateway.LeaseLifetime)
		if err != nil {
			return fmt.Errorf("create provider gateway CA: %w", err)
		}
		if err := service.ConfigureLocalProviderGateway(gatewayOrigin, authority.Trust, config.ProviderGatewayAllowPrivateHTTP); err != nil {
			return err
		}
		if !pushInCapsule {
			if err := service.ConfigureGitGateway(gitgateway.New(nil), gatewayOrigin, authority.Trust); err != nil {
				return err
			}
		}
		if err := service.ConfigureMCPGateway(mcpGW, mcpRuntime, gatewayOrigin, authority.Trust); err != nil {
			return err
		}
		gatewayServer = gatewaytls.Server(authority, service.ProviderGateway(),
			gatewaytls.Route{Prefix: gitgateway.Prefix, Handler: service.GitGatewayHandler()},
			gatewaytls.Route{Prefix: mcpgateway.Prefix, Handler: mcpGW})
	} else {
		if err := service.ConfigureProviderGateway(config.ProviderGatewayURL, config.ProviderGatewayAllowPrivateHTTP); err != nil {
			return err
		}
		if config.ProviderGatewayURL != "" && !pushInCapsule {
			if err := service.ConfigureGitGateway(gitgateway.New(nil), config.ProviderGatewayURL, nil); err != nil {
				return err
			}
		}
		if config.ProviderGatewayURL != "" {
			if err := service.ConfigureMCPGateway(mcpGW, mcpRuntime, config.ProviderGatewayURL, nil); err != nil {
				return err
			}
		}
	}
	defer service.CloseGitGateway()
	defer service.CloseMCPGateway()
	reconciler.SetMCPRevoker(service.RevokeCapsuleMCP)
	var screenBridgeServer *http.Server
	var screenEgressProxy *screengateway.EgressProxy
	if strings.TrimSpace(config.ScreenImage) != "" {
		var screenRuntime ports.ScreenRuntime
		if source, ok := provider.(interface{ ScreenRuntime() ports.ScreenRuntime }); ok {
			screenRuntime = source.ScreenRuntime()
		}
		screenPreview, _ := provider.(ports.ScreenPreviewRuntime)
		if screenRuntime != nil {
			if err := screenRuntime.CleanupOrphans(ctx); err != nil {
				config.Logger.Printf("WARNING: leftover screen workloads could not be removed: %v", err)
			}
			egressBindHost := "127.0.0.1"
			bridgeHost := "host.docker.internal"
			if gatewayListener != nil {
				if h, _, err := net.SplitHostPort(gatewayListener.Addr().String()); err == nil && h != "" {
					egressBindHost = h
				}
				if uHost := strings.TrimPrefix(strings.TrimPrefix(gatewayOrigin, "https://"), "http://"); uHost != "" {
					if h, _, err := net.SplitHostPort(uHost); err == nil && h != "" {
						bridgeHost = h
					}
				}
			}
			var egressProxyURL string
			if config.Provider == "docker" {
				screenEgressProxy = screengateway.NewEgressProxy(nil)
				if addr, err := screenEgressProxy.Start(net.JoinHostPort(egressBindHost, "0")); err != nil {
					config.Logger.Printf("WARNING: screen egress proxy failed to start: %v", err)
				} else if _, port, err := net.SplitHostPort(addr); err == nil {
					egressProxyURL = "http://" + net.JoinHostPort(bridgeHost, port)
				}
			}
			previewBridgeURL := ""
			if config.ProviderGatewayURL != "" {
				previewBridgeURL = strings.TrimRight(config.ProviderGatewayURL, "/") + "/screen-preview-bridge"
			}
			var screenBridgeLn net.Listener
			if previewBridgeURL == "" && screenPreview != nil {
				if ln, err := net.Listen("tcp", net.JoinHostPort(egressBindHost, "0")); err == nil {
					screenBridgeLn = ln
					if _, port, err := net.SplitHostPort(ln.Addr().String()); err == nil {
						previewBridgeURL = "http://" + net.JoinHostPort(bridgeHost, port) + "/screen-preview-bridge"
					}
				}
			}
			screenMgr := screengateway.NewManager(screengateway.ManagerConfig{
				Runtime:          screenRuntime,
				ImageRef:         config.ScreenImage,
				MaxWarmScreens:   config.MaxWarmScreens,
				IdleTimeout:      domain.DefaultScreenIdleTimeout,
				PreviewBridgeURL: previewBridgeURL,
				EgressProxyURL:   egressProxyURL,
				Lookup: func(lookupCtx context.Context, id domain.CapsuleID) (screengateway.CapsuleContext, error) {
					return service.ScreenCapsuleContext(principal.WithSystem(lookupCtx), id)
				},
			})
			service.ConfigureScreen(screenMgr, screenPreview)
			reconciler.SetScreenStopper(service.RevokeCapsuleScreen)
			mcpBroker.RegisterVirtual(screengateway.NewMCPAdapter(screenMgr, func(saveCtx context.Context, in screengateway.MediaSaveInput) (domain.CapsuleMediaArtifact, error) {
				return service.SaveAgentMediaArtifact(principal.WithSystem(saveCtx), in)
			}))
			go screenMgr.RunReaper(ctx, time.Second)
			if screenBridgeLn != nil {
				screenBridgeServer = &http.Server{
					Handler:           service.ScreenPreviewBridge(),
					ReadHeaderTimeout: 10 * time.Second,
				}
				go func() {
					_ = screenBridgeServer.Serve(screenBridgeLn)
				}()
			}
		}
	}
	defer func() {
		service.CloseScreen()
		if screenBridgeServer != nil {
			_ = screenBridgeServer.Close()
		}
		if screenEgressProxy != nil {
			_ = screenEgressProxy.Close()
		}
	}()
	switch {
	case pushInCapsule:
		config.Logger.Printf("WARNING: --delivery-push=capsule sends each push credential into its Capsule; " +
			"a process in the Capsule can read it during the push (ADR 0054)")
	case service.GitGatewayHandler() == nil:
		config.Logger.Printf("WARNING: pushes are unavailable: no Station Git gateway; " +
			"set --provider-gateway-url, or --delivery-push=capsule to push from inside the Capsule")
	}
	defer service.CloseProviderGateway()
	gatewayServerErrors := make(chan error, 1)
	if gatewayServer != nil {
		go func() {
			err := gatewayServer.ServeTLS(gatewayListener, "", "")
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				gatewayServerErrors <- err
			}
			close(gatewayServerErrors)
		}()
		defer gatewayServer.Close()
		config.Logger.Printf(
			"provider gateway for Capsules at %s (listening on %s)",
			gatewayOrigin, gatewayListener.Addr(),
		)
	}
	service.ConfigureChatGPT(config.DataDir, nil)
	defer service.CloseChatGPT()
	service.ConfigureGrok(nil)
	defer service.CloseGrok()
	service.ConfigureCursor(nil)
	defer service.CloseCursor()
	service.ConfigureObserver(metrics, config.Provider)
	harnessPacks := domain.InstallationHarnessImages(installationDefaultImage(config), config.OfficialPackTag)
	service.ConfigureHarnessPacks(harnessPacks)
	// Sign in with Google for agy runs agy's own login in a sign-in Capsule
	// (ADR 0062), which needs the provider's Capsule supervisor.
	antigravitySignIn, _ := provider.(ports.HarnessSignInRuntime)
	if antigravitySignIn != nil && capabilities.Run {
		service.ConfigureAntigravity(provider, antigravitySignIn)
	}
	service.ConfigureIsolation(capabilities.Isolation)
	if capabilities.Run {
		if runtime == nil {
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return errors.New("provider advertises Run without implementing it")
		}
		profiles, _ := provider.(ports.HarnessProfileRuntime)
		if profiles == nil {
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return errors.New("provider advertises Run without harness profile discovery")
		}
		service.ConfigureHarnessProfiles(profiles)
		reconciler.ConfigureLauncher(service.ReconcileCapsuleLauncher)
	}
	if capabilities.Structured {
		structuredRuntime, _ := provider.(ports.StructuredRuntime)
		if structuredRuntime == nil {
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return errors.New("provider advertises Structured without implementing it")
		}
		service.ConfigureThreads(structuredRuntime, transcriptKey)
		reconciler.ConfigureProjectThreads(service.ReconcileProjectThreadCapsule)
	}
	if capabilities.Preview {
		previewRuntime, _ := provider.(ports.PreviewRuntime)
		if previewRuntime == nil {
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return errors.New("provider advertises Preview without implementing it")
		}
		service.ConfigurePreview(previewRuntime)
	}
	if capabilities.Browse {
		browser, _ := provider.(ports.WorkspaceBrowser)
		if browser == nil {
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return errors.New("provider advertises Browse without implementing it")
		}
		service.ConfigureBrowse(browser)
	}
	if capabilities.Delivery {
		deliveryRuntime, _ := provider.(ports.DeliveryRuntime)
		if deliveryRuntime == nil {
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return errors.New("provider advertises Delivery without implementing it")
		}
		service.ConfigureDelivery(deliveryRuntime, app.NewGitHubHTTPClient(nil))
	}
	if capabilities.Coordination && capabilities.Structured {
		coordinationRuntime, _ := provider.(ports.CoordinationRuntime)
		if coordinationRuntime == nil {
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return errors.New("provider advertises Coordination without implementing it")
		}
		service.ConfigureCoordination(coordinationRuntime, config.MaxLiveCapsules)
	}
	if capabilities.UpgradeImage {
		upgrader, _ := provider.(ports.ImageUpgrader)
		if upgrader == nil {
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return errors.New("provider advertises UpgradeImage without implementing it")
		}
		prepuller, _ := provider.(ports.ImagePrepuller)
		service.ConfigureImageUpgrade(upgrader, prepuller, service.StopGitHubRefresh)
	}
	if snapshotter != nil {
		service.ConfigureTemporal(snapshotter, artifactStore)
	}
	previewBaseURL := "http://" + previewListener.Addr().String()
	api := httpapi.NewWithPreview(service, capabilities, previewBaseURL, apiToken)
	api.SetHarnessPacks(harnessPacks)
	relyingParty, err := config.OIDC.relyingParty()
	if err != nil {
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return fmt.Errorf("configure OIDC sign-in: %w", err)
	}
	identity, err := app.NewIdentity(ctx, store, clock, ids, relyingParty)
	if err != nil {
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return err
	}
	if identity.Mode() == domain.TeamMode && relyingParty == nil {
		config.Logger.Printf("team mode is on but no OIDC issuer is configured; only break-glass administration is possible")
	}
	api.SetIdentity(identity)
	// A disabled member's Capsules lose model traffic at once: every gateway
	// lease from their connections ends (ADR 0046).
	// Recovering the bootstrap owner's identity first revokes their personal
	// Claude and ChatGPT logins, which stay with their holder (ADR 0038).
	identity.OnIdentityRebinding(func(ctx context.Context, user domain.UserID) error {
		_, err := service.RevokePersonalLogins(principal.WithSystem(ctx), user)
		return err
	})
	identity.OnMemberDisabled(func(ctx context.Context, user domain.UserID) {
		if err := service.RevokeOwnerLeases(principal.WithSystem(ctx), user); err != nil {
			config.Logger.Printf("revoke a disabled member's gateway leases: %v", err)
		}
	})
	api.ConfigureObservability(metrics)
	handler.set(api)
	previewHandler.set(api.PreviewHandler())
	// Startup recovery and the background loops below are daemon-internal
	// work and run as the system principal (ADR 0046). The API never sees
	// this context: requests get their principal from internal/httpapi.
	systemCtx := principal.WithSystem(ctx)
	recoveryStarted := time.Now()
	if capabilities.Structured {
		if err := service.RecoverProjectThreads(systemCtx); err != nil {
			metrics.StartupRecovery("project_threads", "error", time.Since(recoveryStarted))
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return fmt.Errorf("Project Thread startup recovery: %w", err)
		}
		metrics.StartupRecovery("project_threads", "ok", time.Since(recoveryStarted))
	}
	reconciler.Start(systemCtx)
	defer reconciler.Close()
	go func() {
		// A sign-in Capsule a previous daemon left running is deleted
		// before its slot is offered again.
		if err := service.SweepAntigravitySignIns(systemCtx); err != nil {
			config.Logger.Printf("WARNING: a Google sign-in Capsule could not be deleted: %v", err)
		}
	}()
	service.ConfigureRemoteCI(githubci.New(nil))
	service.StartChecks(systemCtx)
	service.StartRemoteCI(systemCtx)
	service.StartGitHubApp(systemCtx)
	// Routines respect the same live-Capsule cap as coordinated
	// spawns (ADR 0057).
	service.ConfigureRoutines(config.MaxLiveCapsules)
	service.StartRoutines(systemCtx)
	recoveryStarted = time.Now()
	if err := service.RecoverUpgradingCapsules(systemCtx); err != nil {
		metrics.StartupRecovery("capsule_upgrades", "error", time.Since(recoveryStarted))
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return fmt.Errorf("Capsule upgrade startup recovery: %w", err)
	}
	metrics.StartupRecovery("capsule_upgrades", "ok", time.Since(recoveryStarted))
	recoveryStarted = time.Now()
	if err := reconciler.Recover(systemCtx); err != nil {
		metrics.StartupRecovery("capsules", "error", time.Since(recoveryStarted))
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return fmt.Errorf("startup recovery: %w", err)
	}
	metrics.StartupRecovery("capsules", "ok", time.Since(recoveryStarted))
	recoveryStarted = time.Now()
	if err := service.RecoverProjectDeletions(systemCtx); err != nil {
		metrics.StartupRecovery("projects", "error", time.Since(recoveryStarted))
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return fmt.Errorf("project deletion recovery: %w", err)
	}
	metrics.StartupRecovery("projects", "ok", time.Since(recoveryStarted))
	recoveryStarted = time.Now()
	if err := service.RecoverThreads(systemCtx); err != nil {
		metrics.StartupRecovery("threads", "error", time.Since(recoveryStarted))
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return fmt.Errorf("Thread startup recovery: %w", err)
	}
	metrics.StartupRecovery("threads", "ok", time.Since(recoveryStarted))
	// Token refresh loops live in memory. Sessions that kept running
	// through the restart need theirs back (ADR 0061).
	if err := service.RecoverGitHubRefresh(systemCtx); err != nil {
		config.Logger.Printf("WARNING: GitHub token refresh could not be re-armed: %v", err)
	}
	recoveryStarted = time.Now()
	if err := service.RecoverRuns(systemCtx); err != nil {
		metrics.StartupRecovery("runs", "error", time.Since(recoveryStarted))
		_ = httpServer.Close()
		_ = previewHTTPServer.Close()
		return fmt.Errorf("Run startup recovery: %w", err)
	}
	metrics.StartupRecovery("runs", "ok", time.Since(recoveryStarted))
	if capabilities.UpgradeImage {
		// Sessions that interrupted upgrades stopped resume once the
		// reconciler has their runtimes back (ADR 0064).
		resumeCtx, stopResume := context.WithCancel(systemCtx)
		resumeDone := make(chan struct{})
		go func() {
			defer close(resumeDone)
			service.ResumeThreadsAfterUpgradeRecovery(resumeCtx)
		}()
		defer func() {
			stopResume()
			<-resumeDone
		}()
	}
	if capabilities.Delivery {
		recoveryStarted = time.Now()
		if err := service.RecoverDeliveries(systemCtx); err != nil {
			metrics.StartupRecovery("deliveries", "error", time.Since(recoveryStarted))
			_ = httpServer.Close()
			_ = previewHTTPServer.Close()
			return fmt.Errorf("Delivery startup recovery: %w", err)
		}
		metrics.StartupRecovery("deliveries", "ok", time.Since(recoveryStarted))
	}
	if config.IdlePause > 0 {
		if config.IdleScanInterval <= 0 {
			return fmt.Errorf("idle scan interval must be positive when idle pause is enabled")
		}
		if err := reconciler.StartIdleScanner(systemCtx, config.IdleScanInterval, config.IdlePause); err != nil {
			return fmt.Errorf("start idle Capsule scanner: %w", err)
		}
	}
	if config.RuntimeRefresh > 0 {
		refreshCtx, stopRefresh := context.WithCancel(systemCtx)
		refreshDone := make(chan struct{})
		go func() {
			defer close(refreshDone)
			ticker := time.NewTicker(config.RuntimeRefresh)
			defer ticker.Stop()
			for {
				select {
				case <-refreshCtx.Done():
					return
				case <-ticker.C:
					_ = service.RefreshLiveRuntime(refreshCtx)
				}
			}
		}()
		defer func() {
			stopRefresh()
			<-refreshDone
		}()
	}
	if config.AuditRetention > 0 {
		auditCtx, stopAudit := context.WithCancel(systemCtx)
		auditDone := make(chan struct{})
		go func() {
			defer close(auditDone)
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for {
				if _, err := service.PruneAuditRecords(auditCtx, config.AuditRetention); err != nil && auditCtx.Err() == nil {
					config.Logger.Printf("audit retention sweep failed: %v", err)
				}
				select {
				case <-auditCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		defer func() {
			stopAudit()
			<-auditDone
		}()
	}
	if service.CoordinationSupported() {
		coordinationCtx, stopCoordination := context.WithCancel(systemCtx)
		coordinationDone := make(chan struct{})
		go func() {
			defer close(coordinationDone)
			service.RunCoordination(coordinationCtx)
		}()
		defer func() {
			stopCoordination()
			<-coordinationDone
		}()
	}
	if prepuller, ok := provider.(ports.ImagePrepuller); ok {
		prepullCtx, stopPrepull := context.WithCancel(systemCtx)
		prepullDone := make(chan struct{})
		go func() {
			defer close(prepullDone)
			service.PrepullOfficialPacks(prepullCtx, prepuller, config.Logger)
			if capabilities.UpgradeImage {
				_, _ = service.ScanUpgradableCapsules(prepullCtx, config.Logger)
			}
		}()
		defer func() {
			stopPrepull()
			<-prepullDone
		}()
	}
	if capabilities.UpgradeImage {
		upgradeCtx, stopUpgrade := context.WithCancel(systemCtx)
		upgradeDone := make(chan struct{})
		go func() {
			defer close(upgradeDone)
			// Run an initial pass quickly (handles Paused Agent Sandbox
			// Capsules immediately) and then scan periodically for idle
			// Capsules once busy turns or subagents finish (ADR 0064).
			_, _ = service.ScanUpgradableCapsules(upgradeCtx, config.Logger)
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-upgradeCtx.Done():
					return
				case <-ticker.C:
					_, _ = service.ScanUpgradableCapsules(upgradeCtx, config.Logger)
				}
			}
		}()
		defer func() {
			stopUpgrade()
			<-upgradeDone
		}()
	}
	api.SetReady(true)
	config.Logger.Printf(
		"meridiand ready on %s (previews %s) with %s provider",
		listener.Addr(), previewListener.Addr(), config.Provider,
	)

	select {
	case <-ctx.Done():
	case err := <-lease.Lost():
		// Another owner now writes here; stop at once rather than shut down
		// gracefully, so this daemon writes nothing more.
		return fmt.Errorf("stop using data directory: %w", err)
	case err := <-serverErrors:
		if err != nil {
			return fmt.Errorf("serve API: %w", err)
		}
	case err := <-previewServerErrors:
		if err != nil {
			return fmt.Errorf("serve previews: %w", err)
		}
	case err := <-metricsServerErrors:
		if err != nil {
			return fmt.Errorf("serve metrics: %w", err)
		}
	case err := <-gatewayServerErrors:
		if err != nil {
			return fmt.Errorf("serve provider gateway: %w", err)
		}
	}
	api.SetReady(false)
	metrics.SetHealthy(false)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown API: %w", err)
	}
	if err := previewHTTPServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown previews: %w", err)
	}
	if metricsListener != nil {
		if err := metricsHTTPServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown metrics: %w", err)
		}
	}
	if gatewayServer != nil {
		// Streams may be open; revocation on CloseProviderGateway ends them.
		service.CloseProviderGateway()
		service.CloseGitGateway()
		if err := gatewayServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown provider gateway: %w", err)
		}
	}
	return nil
}

func daemonOperationResult(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, domain.ErrNotFound):
		return "not_found"
	case errors.Is(err, domain.ErrUnsupported):
		return "unsupported"
	default:
		return "error"
	}
}

// checkIsolationFloor enforces the installation-wide --require-isolation
// floor (ADR 0050) against the provider's verified class. Extracted so tests
// can exercise the refusal without starting a provider.
func checkIsolationFloor(required, verified domain.IsolationClass) error {
	if err := domain.RequireIsolation(required, verified); err != nil {
		return fmt.Errorf("provider isolation floor: %w", err)
	}
	return nil
}

func ValidatePreviewListenAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid preview listen address: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("preview listener must use a literal loopback IP address")
	}
	return nil
}

func ValidateAPIListenAddress(address string, allowNonLoopback, authConfigured bool) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid API listen address: %w", err)
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return nil
	}
	if !authConfigured {
		return errors.New("non-loopback API listener requires configured authentication")
	}
	if !allowNonLoopback {
		return errors.New("non-loopback API listener requires --allow-non-loopback-listen")
	}
	return nil
}

type switchHandler struct {
	mu      sync.RWMutex
	current http.Handler
}

func newSwitchHandler() *switchHandler {
	return &switchHandler{current: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/healthz":
			writer.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(writer).Encode(map[string]string{"status": "ok"})
		case "/readyz":
			writer.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(writer).Encode(map[string]string{"status": "not_ready"})
		default:
			http.NotFound(writer, request)
		}
	})}
}

func installationDefaultImage(config Config) string {
	switch config.Provider {
	case "agentsandbox":
		if strings.TrimSpace(config.AgentSandbox.Image) != "" {
			return config.AgentSandbox.Image
		}
	default:
		if strings.TrimSpace(config.Docker.Image) != "" {
			return config.Docker.Image
		}
	}
	return domain.LocalCapsuleImage
}

func (h *switchHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	h.mu.RLock()
	current := h.current
	h.mu.RUnlock()
	current.ServeHTTP(writer, request)
}

func (h *switchHandler) set(handler http.Handler) {
	h.mu.Lock()
	h.current = handler
	h.mu.Unlock()
}
