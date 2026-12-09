package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/OrlojHQ/meridian/internal/apiauth"
	"github.com/OrlojHQ/meridian/internal/buildinfo"
	"github.com/OrlojHQ/meridian/internal/daemon"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/spf13/cobra"
)

func newRootCommand() *cobra.Command {
	var config daemon.Config
	command := &cobra.Command{
		Use:           "meridiand",
		Short:         "Run the local Meridian control plane",
		Version:       buildinfo.Current().String(),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(command *cobra.Command, _ []string) error {
			config.Logger = log.New(command.ErrOrStderr(), "", log.LstdFlags)
			return daemon.Run(command.Context(), config)
		},
	}
	command.SetVersionTemplate("meridiand {{.Version}}\n")
	command.Flags().StringVar(&config.ProviderGatewayURL, "provider-gateway-url", "", "HTTPS Meridian origin reachable from Capsules, for reverse proxies and Kubernetes; Docker installs without it use a local provider gateway")
	command.Flags().BoolVar(
		&config.ProviderGatewayAllowPrivateHTTP,
		"provider-gateway-allow-private-http",
		false,
		"let custom endpoint connections that opt in use plaintext HTTP to loopback or private-network model servers",
	)
	command.Flags().StringVar(
		&config.ProviderGatewayListen,
		"provider-gateway-listen",
		"",
		"local provider gateway TLS listen address for Docker Capsules (default: chosen from the Docker engine; \"off\" disables it); not used with --provider-gateway-url",
	)
	command.Flags().StringVar(
		&config.DeliveryPush,
		"delivery-push",
		daemon.DeliveryPushGateway,
		"how approved pushes leave the Station: \"gateway\" keeps the Git credential on the Station; \"capsule\" sends it into the Capsule, for installs with no gateway",
	)
	command.Flags().StringVar(&config.Provider, "provider", "docker", "Capsule provider (docker or agentsandbox)")
	command.Flags().StringVar(&config.Listen, "listen", "127.0.0.1:8080", "HTTP listen address")
	command.Flags().BoolVar(
		&config.AllowNonLoopback,
		"allow-non-loopback-listen",
		false,
		"explicitly allow authenticated API listening on a non-loopback address",
	)
	command.Flags().StringVar(
		&config.Observability.MetricsListen,
		"metrics-listen",
		"",
		"separate Prometheus metrics listen address (disabled when empty; literal loopback required by default)",
	)
	command.Flags().BoolVar(
		&config.Observability.AllowUnsafeMetricsBind,
		"allow-unsafe-metrics-listen",
		false,
		"explicitly allow non-loopback unauthenticated metrics exposure",
	)
	command.Flags().StringVar(
		&config.Observability.OTLPEndpoint,
		"otel-otlp-endpoint",
		"",
		"OTLP/HTTP trace endpoint host:port (disabled when empty)",
	)
	command.Flags().BoolVar(
		&config.Observability.OTLPInsecure,
		"otel-otlp-insecure",
		false,
		"allow plaintext OTLP/HTTP transport to the configured endpoint",
	)
	command.Flags().StringVar(
		&config.PreviewListen,
		"preview-listen",
		"127.0.0.1:8081",
		"loopback-only preview HTTP listen address",
	)
	command.Flags().StringVar(&config.DataDir, "data-dir", defaultDataDir(), "local state directory")
	command.Flags().StringVar(
		&config.APITokenFile,
		"api-token-file",
		"",
		"installation API token file (default under data-dir)",
	)
	command.Flags().StringVar(
		&config.TranscriptKeyFile,
		"transcript-key-file",
		"",
		"installation transcript key file (default under data-dir; excluded from backups)",
	)
	command.Flags().StringVar(
		&config.SecretKeyFile,
		"secret-key-file",
		"",
		"installation credential key file (default under data-dir; excluded from backups)",
	)
	command.Flags().DurationVar(
		&config.IdlePause,
		"capsule-idle-pause",
		30*time.Minute,
		"pause Ready inactive Capsules after this duration (0 disables)",
	)
	command.Flags().DurationVar(
		&config.IdleScanInterval,
		"capsule-idle-scan-interval",
		time.Minute,
		"interval for bounded inactive Capsule scans",
	)
	command.Flags().DurationVar(
		&config.RuntimeRefresh,
		"runtime-refresh-interval",
		5*time.Second,
		"refresh live Run state and structured Thread output while unwatched (0 disables)",
	)
	command.Flags().StringVar(&config.GitHubOAuthClientID, "github-oauth-client-id", os.Getenv("MERIDIAN_GITHUB_OAUTH_CLIENT_ID"),
		"public GitHub OAuth client id for the device flow (empty disables it; not a secret)")
	command.Flags().StringVar(&config.GitHubCLIPath, "gh-path", os.Getenv("MERIDIAN_GH_PATH"),
		"absolute path to the GitHub CLI (default: PATH, then the usual install locations)")
	command.Flags().StringVar(&config.OIDC.Issuer, "oidc-issuer", "",
		"OIDC issuer URL for team mode sign-in (empty keeps single-user mode)")
	command.Flags().StringVar(&config.OIDC.ClientID, "oidc-client-id", "", "OIDC client id")
	command.Flags().StringVar(&config.OIDC.ClientSecretFile, "oidc-client-secret-file", "",
		"file holding the OIDC client secret (kept outside the database)")
	command.Flags().StringVar(&config.OIDC.RequiredGroup, "oidc-required-group", "",
		"refuse sign-in without this group in the ID token")
	command.Flags().StringVar(&config.OIDC.GroupsClaim, "oidc-groups-claim", "groups",
		"ID token claim that lists the member's groups")
	command.Flags().StringVar(&config.OIDC.PublicURL, "public-url", "",
		"external origin browsers use for this daemon; the OIDC callback is <public-url>/auth/oidc/callback")
	command.Flags().DurationVar(
		&config.AuditRetention,
		"audit-retention",
		0,
		"delete audit records older than this (0 keeps every record)",
	)
	command.Flags().IntVar(
		&config.MaxLiveCapsules,
		"max-live-capsules",
		0,
		"skip routine runs and refuse coordinated subagent spawns while this many Capsules are live (0 disables)",
	)
	command.Flags().IntVar(
		&config.MaxWarmMCPs,
		"max-warm-mcps",
		16,
		"maximum number of warm Station MCP containers (ADR 0075)",
	)
	command.Flags().IntVar(
		&config.MaxCapsuleServices,
		"max-capsule-services",
		domain.DefaultMaxCapsuleServices,
		"maximum number of companion services declared per Project (ADR 0077)",
	)
	command.Flags().IntVar(
		&config.MaxCompanionContainers,
		"max-companion-containers",
		domain.DefaultMaxCompanionContainers,
		"maximum number of Station-wide companion service containers on Docker; Kubernetes relies on namespace quotas (ADR 0077)",
	)
	command.Flags().StringVar(
		&config.ScreenImage,
		"screen-image",
		"",
		"container image for ephemeral VM browser screens (empty disables Browser Screen; ADR 0078)",
	)
	command.Flags().IntVar(
		&config.MaxWarmScreens,
		"max-warm-screens",
		domain.DefaultMaxWarmScreens,
		"maximum number of warm ephemeral browser screens across Capsules (ADR 0078)",
	)
	command.Flags().IntVar(
		&config.AgentSandbox.MCPWarmPool,
		"mcp-warm-pool",
		0,
		"standby Agent Sandbox MCP sandboxes to keep per image so the runtime class has already pulled it (0 disables; ADR 0076)",
	)
	command.Flags().StringVar(&config.Docker.Host, "docker-host", "", "Docker endpoint (empty uses official client environment)")
	defaultCapsule := domain.DefaultCapsuleImage(buildinfo.Version)
	command.Flags().StringVar(&config.Docker.Image, "docker-image", defaultCapsule, "default Capsule image (release binaries use the matching GHCR tag)")
	command.Flags().StringVar(
		&config.OfficialPackTag,
		"official-pack-tag",
		"",
		"tag advertised for official harness packs (default: tag from the installation Capsule image)",
	)
	command.Flags().StringVar(&config.Docker.StateDir, "docker-state-dir", "", "protected provider state directory (default under data-dir)")
	command.Flags().StringVar(&config.Docker.NamePrefix, "docker-name-prefix", "meridian", "owned Docker resource name prefix")
	command.Flags().StringVar(&config.Docker.LabelPrefix, "docker-label-prefix", "io.orloj.meridian", "owned Docker label prefix")
	command.Flags().Int64Var(&config.Docker.MemoryBytes, "docker-memory-bytes", 2<<30, "Capsule memory limit in bytes")
	command.Flags().Float64Var(&config.DockerCPUs, "docker-cpus", 2, "Capsule CPU limit")
	command.Flags().Int64Var(&config.Docker.PIDs, "docker-pids", 512, "Capsule process limit")
	command.Flags().DurationVar(&config.Docker.OperationTimeout, "docker-operation-timeout", 30*time.Second, "Docker operation timeout")
	command.Flags().DurationVar(&config.Docker.SetupTimeout, "docker-setup-timeout", 10*time.Minute, "Capsule clone and setup timeout")
	command.Flags().StringVar(&config.AgentSandbox.Kubeconfig, "agentsandbox-kubeconfig", "", "Kubernetes kubeconfig path (empty uses standard loading)")
	command.Flags().StringVar(&config.AgentSandbox.Context, "agentsandbox-context", "", "Kubernetes kubeconfig context")
	command.Flags().BoolVar(&config.AgentSandbox.InCluster, "agentsandbox-in-cluster", false, "use in-cluster Kubernetes credentials")
	command.Flags().StringVar(&config.AgentSandbox.Namespace, "agentsandbox-namespace", "meridian", "existing namespace for all Meridian Sandboxes")
	command.Flags().StringVar(&config.AgentSandbox.NamePrefix, "agentsandbox-name-prefix", "meridian", "owned Sandbox DNS name prefix")
	command.Flags().StringVar(&config.AgentSandbox.Class, "agentsandbox-class", "", "Meridian workload class annotation (policy metadata only)")
	command.Flags().StringVar(&config.AgentSandbox.Template, "agentsandbox-template", "", "reserved SandboxTemplate name (unsupported by direct v1beta1 Sandbox)")
	command.Flags().StringVar(&config.AgentSandbox.Image, "agentsandbox-image", defaultCapsule, "default non-root Capsule image")
	command.Flags().StringVar(&config.AgentSandbox.RuntimeClass, "agentsandbox-runtime-class", "",
		"Kubernetes RuntimeClass name verified for the declared isolation class")
	command.Flags().Func("agentsandbox-isolation-class",
		"isolation class meridiand verifies through the RuntimeClass: sandbox or microvm (empty reports container)",
		func(value string) error {
			class := domain.IsolationClass(value)
			if value != "" && class != domain.IsolationSandbox && class != domain.IsolationMicroVM {
				return fmt.Errorf("%w: isolation class must be sandbox or microvm, got %q", domain.ErrInvalid, value)
			}
			config.AgentSandbox.IsolationClass = class
			return nil
		})
	command.Flags().StringArrayVar(&config.AgentSandbox.IsolationHandlers, "agentsandbox-isolation-handler", nil,
		"additional RuntimeClass handler accepted for the declared isolation class (repeatable)")
	command.Flags().Func("require-isolation",
		"refuse to start unless the provider verifies at least this isolation class: container, sandbox, or microvm",
		func(value string) error {
			class, err := domain.ParseIsolationClass(value)
			if err != nil {
				return err
			}
			config.RequireIsolation = class
			return nil
		})
	command.Flags().StringVar(&config.AgentSandbox.StorageClass, "agentsandbox-storage-class", "", "workspace StorageClass (empty uses cluster default)")
	command.Flags().StringVar(&config.AgentSandbox.VolumeSize, "agentsandbox-volume-size", "10Gi", "workspace PVC request")
	command.Flags().StringVar(&config.AgentSandbox.HomeVolumeSize, "agentsandbox-home-volume-size", "2Gi", "persistent Capsule home PVC request")
	command.Flags().DurationVar(&config.AgentSandbox.TTL, "agentsandbox-ttl", 24*time.Hour, "Sandbox idle lifetime before deletion")
	command.Flags().StringVar(&config.AgentSandbox.MemoryLimit, "agentsandbox-memory-limit", "2Gi", "Capsule memory limit")
	command.Flags().StringVar(&config.AgentSandbox.CPULimit, "agentsandbox-cpu-limit", "2", "Capsule CPU limit")
	command.Flags().StringVar(&config.AgentSandbox.EphemeralLimit, "agentsandbox-ephemeral-limit", "2Gi", "Capsule ephemeral storage limit")
	command.Flags().DurationVar(&config.AgentSandbox.OperationTimeout, "agentsandbox-operation-timeout", 2*time.Minute, "Kubernetes lifecycle operation timeout")
	command.Flags().DurationVar(&config.AgentSandbox.StartTimeout, "agentsandbox-start-timeout", 10*time.Minute, "Sandbox Ready wait during create, including image pull and VM boot")
	command.Flags().DurationVar(&config.AgentSandbox.SetupTimeout, "agentsandbox-setup-timeout", 10*time.Minute, "Capsule clone and setup timeout")
	var healthAddress string
	healthcheck := &cobra.Command{
		Use:          "healthcheck",
		Short:        "Check the local daemon health endpoint",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(command *cobra.Command, _ []string) error {
			request, err := http.NewRequestWithContext(command.Context(), http.MethodGet, healthAddress+"/healthz", nil)
			if err != nil {
				return err
			}
			client := &http.Client{Timeout: 2 * time.Second}
			response, err := client.Do(request)
			if err != nil {
				return fmt.Errorf("health request failed: %w", err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				return fmt.Errorf("health endpoint returned %s", response.Status)
			}
			return nil
		},
	}
	healthcheck.Flags().StringVar(&healthAddress, "address", "http://127.0.0.1:8080", "daemon base URL")
	var initDataPath string
	initializeData := &cobra.Command{
		Use:          "init-data-dir",
		Short:        "Initialize a private data directory for a runtime volume",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(_ *cobra.Command, _ []string) error {
			if initDataPath == "" {
				return errors.New("--path is required")
			}
			if err := os.MkdirAll(initDataPath, 0o700); err != nil {
				return fmt.Errorf("create data directory: %w", err)
			}
			info, err := os.Lstat(initDataPath)
			if err != nil {
				return err
			}
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return errors.New("data path must be a real directory")
			}
			return os.Chmod(initDataPath, 0o700)
		},
	}
	initializeData.Flags().StringVar(&initDataPath, "path", "", "data directory path to create")
	command.AddCommand(healthcheck, initializeData, newInstallationTokenCommand(), newDesktopImportCommand())
	return command
}

// newInstallationTokenCommand prints the installation API token so an
// operator can copy it out of the distroless release image, which has no
// shell or cat. It only reads the token file; it never creates one, and
// reaching it already requires the operator's own pod exec permission.
func newInstallationTokenCommand() *cobra.Command {
	var dataDir, tokenFile string
	command := &cobra.Command{
		Use:          "installation-token",
		Short:        "Print the installation API token from a data directory",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(command *cobra.Command, _ []string) error {
			path := tokenFile
			if path == "" {
				path = apiauth.DefaultTokenPath(dataDir)
			}
			value, err := apiauth.ReadTokenFile(path)
			if err != nil {
				return fmt.Errorf("read installation token: %w", err)
			}
			_, err = fmt.Fprintln(command.OutOrStdout(), value)
			return err
		},
	}
	command.Flags().StringVar(&dataDir, "data-dir", defaultDataDir(), "daemon data directory")
	command.Flags().StringVar(&tokenFile, "api-token-file", "", "installation API token file (default under data-dir)")
	return command
}

func defaultDataDir() string {
	directory, err := os.UserConfigDir()
	if err != nil {
		return filepath.Join(".", "data")
	}
	return filepath.Join(directory, "meridian")
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	command := newRootCommand()
	command.SetContext(ctx)
	if err := command.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
