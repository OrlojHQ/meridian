package agentsandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/dialpolicy"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

const (
	servicesSecretRole = "services"
	// serviceReadyTimeout bounds how long StartCapsuleServices polls for
	// sidecars that restart with a resumed Pod.
	serviceReadyTimeout = 45 * time.Second
	servicePollInterval = 500 * time.Millisecond
)

// validateCompanionLaunches refuses a service the PodSpec must not carry:
// an unpinned image, a bad name or port, or two services on one port, which
// would collide on the Pod's shared loopback.
func validateCompanionLaunches(services []ports.CapsuleServiceLaunch) error {
	seenNames := make(map[string]bool, len(services))
	seenPorts := make(map[uint16]bool, len(services))
	for _, svc := range services {
		if !domain.ValidPinnedImage(svc.Image) || !domain.ValidServiceName(svc.Name) ||
			!domain.ValidServicePort(svc.Port) || !svc.Preset.Valid() {
			return fmt.Errorf("%w: invalid companion service specification", domain.ErrInvalid)
		}
		if seenNames[svc.Name] || seenPorts[svc.Port] {
			return fmt.Errorf("%w: companion services must have distinct names and ports", domain.ErrInvalid)
		}
		seenNames[svc.Name], seenPorts[svc.Port] = true, true
		if len(svc.TmpfsPaths) > 0 && svc.Preset != domain.ServicePresetCustom {
			return fmt.Errorf("%w: tmpfs paths are only supported for custom services", domain.ErrInvalid)
		}
		for _, path := range svc.TmpfsPaths {
			if !domain.ValidServiceTmpfsPath(path) {
				return fmt.Errorf("%w: invalid companion service tmpfs path", domain.ErrInvalid)
			}
		}
	}
	return nil
}

func servicesSecretName(sandboxName string) string {
	return sandboxName + "-services"
}

// ServiceRuntime implements ports.ServiceRuntime on Kubernetes Agent Sandbox (ADR 0077).
type ServiceRuntime struct {
	provider   *Provider
	httpClient *http.Client
}

// ServiceRuntime returns the Agent Sandbox companion service runtime.
func (p *Provider) ServiceRuntime() ports.ServiceRuntime {
	if p == nil {
		return nil
	}
	return &ServiceRuntime{
		provider:   p,
		httpClient: dialpolicy.PublicClient(),
	}
}

// ResolveImage resolves a service image tag to an immutable name@sha256:… digest
// through dialpolicy.PublicClient() (reusing ADR 0076's registry resolver).
func (r *ServiceRuntime) ResolveImage(ctx context.Context, ref string, _ bool) (string, error) {
	ref = strings.TrimSpace(ref)
	if !domain.ValidMCPImageReference(ref) {
		return "", fmt.Errorf("%w: image reference is invalid", domain.ErrInvalid)
	}
	if domain.ValidPinnedImage(ref) {
		return ref, nil
	}
	return resolveRegistryDigest(ctx, r.httpClient, ref)
}

// StartCapsuleServices pushes the service environment and excluded preview ports
// into capsuled on Resume/recovery (sidecars start automatically with the Pod)
// and polls readiness from inside the Capsule Pod until every service is
// ready or serviceReadyTimeout passes.
func (r *ServiceRuntime) StartCapsuleServices(
	ctx context.Context,
	_ domain.CapsuleID,
	resourceID string,
	services []ports.CapsuleServiceLaunch,
	capsuleEnv map[string]string,
) ([]ports.CapsuleServiceResult, error) {
	if len(services) == 0 {
		return nil, nil
	}
	client, session, err := r.provider.runtimeClient(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	defer session.Close()

	excluded := make([]uint16, 0, len(services))
	targets := make([]capsuleproto.ServiceProbeTarget, 0, len(services))
	for _, svc := range services {
		excluded = append(excluded, svc.Port)
		targets = append(targets, capsuleproto.ServiceProbeTarget{
			Name:   svc.Name,
			Preset: string(svc.Preset),
			Port:   svc.Port,
		})
	}
	if err := client.ConfigureServices(ctx, capsuleproto.ServicesConfigRequest{
		Env:                  capsuleEnv,
		ExcludedPreviewPorts: excluded,
	}); err != nil {
		return nil, fmt.Errorf("configure Capsule service environment: %w", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, serviceReadyTimeout)
	defer cancel()
	ticker := time.NewTicker(servicePollInterval)
	defer ticker.Stop()
	results := make([]ports.CapsuleServiceResult, len(services))
	for i, svc := range services {
		results[i] = ports.CapsuleServiceResult{Name: svc.Name, State: domain.CapsuleServiceStarting}
	}
	var lastErr error
	for {
		probe, err := client.CheckServices(waitCtx, capsuleproto.ServiceProbeRequest{Targets: targets})
		lastErr = err
		if err == nil && len(probe.Results) == len(services) {
			allReady := true
			for i, item := range probe.Results {
				state := domain.CapsuleServiceReady
				if !item.Ready {
					state = domain.CapsuleServiceStarting
					allReady = false
				}
				results[i] = ports.CapsuleServiceResult{
					Name:           item.Name,
					State:          state,
					FailureMessage: domain.BoundServiceFailure(item.Error),
				}
			}
			if allReady {
				return results, nil
			}
		}
		select {
		case <-waitCtx.Done():
			for i := range results {
				if results[i].State != domain.CapsuleServiceReady {
					results[i].State = domain.CapsuleServiceFailed
					if results[i].FailureMessage == "" {
						results[i].FailureMessage = "readiness timed out"
					}
				}
			}
			if lastErr != nil {
				return results, fmt.Errorf("companion services did not become ready: %w", lastErr)
			}
			return results, errors.New("companion services did not become ready within " + serviceReadyTimeout.String())
		case <-ticker.C:
		}
	}
}

// StopCapsuleServices is a no-op on Kubernetes because suspending the Sandbox
// terminates its Pod and all native sidecar containers automatically.
func (r *ServiceRuntime) StopCapsuleServices(context.Context, domain.CapsuleID, string) error {
	return nil
}

// ResetCapsuleService returns clean operator guidance on Kubernetes, where
// individual native sidecars cannot be recreated in place without cycling the Pod.
func (r *ServiceRuntime) ResetCapsuleService(
	context.Context,
	domain.CapsuleID,
	string,
	ports.CapsuleServiceLaunch,
	map[string]string,
	[]uint16,
) (ports.CapsuleServiceResult, error) {
	return ports.CapsuleServiceResult{}, fmt.Errorf(
		"%w: single-service reset is not supported on Kubernetes sidecars; pause and resume the Capsule to reset its companion services cleanly",
		domain.ErrUnsupported,
	)
}

// CleanupOrphanServices is a no-op on Kubernetes because Sandbox ownerReferences
// garbage-collect sidecars and owned service Secrets.
func (r *ServiceRuntime) CleanupOrphanServices(context.Context) error {
	return nil
}

func applyCompanionServicesToPodSpec(
	spec *corev1.PodSpec,
	sandboxName string,
	services []ports.CapsuleServiceLaunch,
	excludedPreviewPorts []uint16,
) {
	if len(services) == 0 && len(excludedPreviewPorts) == 0 {
		return
	}
	// Create validates launches first; never render an invalid one.
	if validateCompanionLaunches(services) != nil {
		services = nil
	}
	portSet := make(map[uint16]struct{}, len(services)+len(excludedPreviewPorts))
	for _, p := range excludedPreviewPorts {
		if p >= 1024 {
			portSet[p] = struct{}{}
		}
	}
	hostnames := make([]string, 0, len(services))
	secretName := servicesSecretName(sandboxName)
	restartAlways := corev1.ContainerRestartPolicyAlways
	runAsNonRoot := true
	allowPrivilegeEscalation := false
	readOnlyRootFilesystem := true

	for idx, svc := range services {
		portSet[svc.Port] = struct{}{}
		hostnames = append(hostnames, svc.Name)

		memMB := svc.MemoryMB
		if memMB <= 0 {
			memMB = domain.DefaultServiceMemoryMB
		}
		uid, gid := int64(65534), int64(65534)
		port := strconv.Itoa(int(svc.Port))
		var cmd []string
		tmpVolumeName := fmt.Sprintf("svc-%d-tmp", idx)
		tmpSize := "64Mi"
		mounts := []corev1.VolumeMount{
			{Name: tmpVolumeName, MountPath: "/tmp"},
		}
		extraVolumes := []corev1.Volume{}
		envVars := make([]corev1.EnvVar, 0, len(svc.Env)+2)

		switch svc.Preset {
		case domain.ServicePresetPostgres:
			uid, gid = 70, 70
			cmd = []string{"postgres", "-c", "unix_socket_directories=/tmp", "-c", "port=" + port}
			envVars = append(envVars,
				corev1.EnvVar{Name: "PGDATA", Value: "/var/lib/postgresql/data/pgdata"},
				corev1.EnvVar{Name: "PGPORT", Value: port},
			)
			dataVol := fmt.Sprintf("svc-%d-pgdata", idx)
			extraVolumes = append(extraVolumes, memoryEmptyDirVolume(dataVol, "512Mi"))
			mounts = append(mounts, corev1.VolumeMount{Name: dataVol, MountPath: "/var/lib/postgresql/data"})
			if svc.InitSQL != "" {
				initVol := fmt.Sprintf("svc-%d-init", idx)
				mode := int32(0o444)
				extraVolumes = append(extraVolumes, corev1.Volume{
					Name: initVol,
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName:  secretName,
							DefaultMode: &mode,
							Items: []corev1.KeyToPath{{
								Key:  serviceInitSecretKey(idx),
								Path: "01-init.sql",
							}},
						},
					},
				})
				mounts = append(mounts, corev1.VolumeMount{
					Name:      initVol,
					MountPath: "/docker-entrypoint-initdb.d",
					ReadOnly:  true,
				})
			}
		case domain.ServicePresetRedis:
			uid, gid = 999, 999
			tmpSize = "128Mi"
			cmd = []string{"redis-server", "--port", port, "--save", "", "--appendonly", "no", "--dir", "/tmp"}
		case domain.ServicePresetMinIO:
			uid, gid = 65534, 65534
			cmd = []string{"server", "--address", ":" + port, "/data"}
			dataVol := fmt.Sprintf("svc-%d-data", idx)
			extraVolumes = append(extraVolumes, memoryEmptyDirVolume(dataVol, "512Mi"))
			mounts = append(mounts, corev1.VolumeMount{Name: dataVol, MountPath: "/data"})
		default:
			for pIdx, p := range svc.TmpfsPaths {
				vName := fmt.Sprintf("svc-%d-tmpfs-%d", idx, pIdx)
				extraVolumes = append(extraVolumes, memoryEmptyDirVolume(vName, "256Mi"))
				mounts = append(mounts, corev1.VolumeMount{Name: vName, MountPath: p})
			}
		}

		// Reference every container env value through the owned Secret so no
		// password or custom secret ever appears in the Sandbox PodSpec.
		envKeys := make([]string, 0, len(svc.Env))
		for k := range svc.Env {
			envKeys = append(envKeys, k)
		}
		sort.Strings(envKeys)
		for _, k := range envKeys {
			// The preset owns its data directory and port; a user variable
			// must not move them off the memory-backed volume or the port.
			if svc.Preset == domain.ServicePresetPostgres && (k == "PGDATA" || k == "PGPORT") {
				continue
			}
			envVars = append(envVars, corev1.EnvVar{
				Name: k,
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
						Key:                  serviceEnvSecretKey(idx, k),
					},
				},
			})
		}

		var probeHandler corev1.ProbeHandler
		if svc.Preset == domain.ServicePresetMinIO {
			probeHandler = corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path: "/minio/health/live",
					Port: intstr.FromInt(int(svc.Port)),
				},
			}
		} else {
			probeHandler = corev1.ProbeHandler{
				TCPSocket: &corev1.TCPSocketAction{
					Port: intstr.FromInt(int(svc.Port)),
				},
			}
		}

		spec.Volumes = append(spec.Volumes, memoryEmptyDirVolume(tmpVolumeName, tmpSize))
		spec.Volumes = append(spec.Volumes, extraVolumes...)

		sidecar := corev1.Container{
			Name:            "svc-" + svc.Name,
			Image:           svc.Image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			RestartPolicy:   &restartAlways,
			Args:            cmd,
			Env:             envVars,
			Ports: []corev1.ContainerPort{{
				ContainerPort: int32(svc.Port),
				Protocol:      corev1.ProtocolTCP,
			}},
			SecurityContext: &corev1.SecurityContext{
				RunAsNonRoot:             &runAsNonRoot,
				RunAsUser:                &uid,
				RunAsGroup:               &gid,
				AllowPrivilegeEscalation: &allowPrivilegeEscalation,
				ReadOnlyRootFilesystem:   &readOnlyRootFilesystem,
				Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("1"),
					corev1.ResourceMemory:           resource.MustParse(fmt.Sprintf("%dMi", memMB)),
					corev1.ResourceEphemeralStorage: resource.MustParse("512Mi"),
				},
			},
			VolumeMounts: mounts,
			StartupProbe: &corev1.Probe{
				ProbeHandler:     probeHandler,
				PeriodSeconds:    1,
				TimeoutSeconds:   2,
				FailureThreshold: 45,
			},
			ReadinessProbe: &corev1.Probe{
				ProbeHandler:     probeHandler,
				PeriodSeconds:    5,
				TimeoutSeconds:   2,
				FailureThreshold: 6,
			},
		}
		spec.InitContainers = append(spec.InitContainers, sidecar)
	}

	if len(hostnames) > 0 {
		spec.HostAliases = append(spec.HostAliases, corev1.HostAlias{
			IP:        "127.0.0.1",
			Hostnames: hostnames,
		})
	}
	if len(portSet) > 0 && len(spec.Containers) > 0 {
		portsList := make([]uint16, 0, len(portSet))
		for p := range portSet {
			portsList = append(portsList, p)
		}
		sort.Slice(portsList, func(i, j int) bool { return portsList[i] < portsList[j] })
		parts := make([]string, len(portsList))
		for i, p := range portsList {
			parts[i] = strconv.Itoa(int(p))
		}
		spec.Containers[0].Env = append(spec.Containers[0].Env, corev1.EnvVar{
			Name:  "MERIDIAN_EXCLUDED_PREVIEW_PORTS",
			Value: strings.Join(parts, ","),
		})
	}
}

func memoryEmptyDirVolume(name, sizeLimit string) corev1.Volume {
	return corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium:    corev1.StorageMediumMemory,
				SizeLimit: quantityPointer(sizeLimit),
			},
		},
	}
}

func serviceEnvSecretKey(idx int, envName string) string {
	return fmt.Sprintf("svc-%d-%s", idx, envName)
}

func serviceInitSecretKey(idx int) string {
	return fmt.Sprintf("svc-%d-init.sql", idx)
}

func (p *Provider) ensureServicesSecret(
	ctx context.Context,
	sandbox *sandboxv1beta1.Sandbox,
	capsuleID domain.CapsuleID,
	services []ports.CapsuleServiceLaunch,
) error {
	if len(services) == 0 {
		return nil
	}
	name := servicesSecretName(sandbox.Name)
	secrets := p.core.CoreV1().Secrets(p.config.Namespace)
	existing, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		if err := p.verifyOwnedMeta(existing.ObjectMeta, capsuleID, servicesSecretRole); err != nil {
			return err
		}
		if !metav1.IsControlledBy(existing, sandbox) {
			return fmt.Errorf("%w: services Secret owner does not match Sandbox", domain.ErrConflict)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return mapKubernetesError("get services Secret", err)
	}
	data := make(map[string][]byte)
	for idx, svc := range services {
		for k, v := range svc.Env {
			data[serviceEnvSecretKey(idx, k)] = []byte(v)
		}
		if svc.InitSQL != "" {
			data[serviceInitSecretKey(idx)] = []byte(svc.InitSQL)
		}
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   p.config.Namespace,
			Labels:      p.labels(capsuleID, servicesSecretRole),
			Annotations: map[string]string{annotationID: string(capsuleID)},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(
				sandbox, schema.GroupVersionKind{
					Group:   sandboxv1beta1.GroupVersion.Group,
					Version: sandboxv1beta1.GroupVersion.Version,
					Kind:    "Sandbox",
				},
			)},
		},
		Immutable: pointer(true),
		Type:      corev1.SecretTypeOpaque,
		Data:      data,
	}
	if _, err := secrets.Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return mapKubernetesError("create services Secret", err)
		}
		// Another writer created it first: it must still be this Sandbox's.
		existing, getErr := secrets.Get(ctx, name, metav1.GetOptions{})
		if getErr != nil {
			return mapKubernetesError("get services Secret", getErr)
		}
		if err := p.verifyOwnedMeta(existing.ObjectMeta, capsuleID, servicesSecretRole); err != nil {
			return err
		}
		if !metav1.IsControlledBy(existing, sandbox) {
			return fmt.Errorf("%w: services Secret owner does not match Sandbox", domain.ErrConflict)
		}
	}
	return nil
}
