package agentsandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/dialpolicy"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/coder/websocket"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

const (
	screenRole         = "screen"
	screenPortNumber   = 7790
	screenTokenMount   = "/var/run/meridian/screen-token"
	screenTokenPath    = screenTokenMount + "/token"
	screenPreviewMount = "/var/run/meridian/preview-token"
	screenPreviewPath  = screenPreviewMount + "/token"
)

// ForwardScreenPreviewHTTP implements ports.ScreenPreviewRuntime on Agent Sandbox.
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
	err := p.callRuntime(ctx, resourceID, false, func(client *capsuleproto.Client) error {
		var callErr error
		status, header, body, callErr = client.ForwardScreenPreviewHTTP(ctx, port, request)
		return callErr
	})
	if err != nil {
		return ports.PreviewResponse{}, err
	}
	return ports.PreviewResponse{StatusCode: status, Header: header, Body: body}, nil
}

// AttachScreenPreview implements ports.ScreenPreviewRuntime on Agent Sandbox.
func (p *Provider) AttachScreenPreview(
	ctx context.Context,
	resourceID string,
	port uint16,
	path string,
	header http.Header,
) (ports.RuntimeAttachment, string, error) {
	if header == nil {
		header = make(http.Header)
	}
	connection, session, err := p.attachRuntime(ctx, resourceID, func(client *capsuleproto.Client) (*websocket.Conn, error) {
		return client.AttachScreenPreview(ctx, port, path, header)
	})
	if err != nil {
		return nil, "", err
	}
	return &attachment{connection: connection, session: session}, connection.Subprotocol(), nil
}

// ScreenRuntime implements ports.ScreenRuntime using Agent Sandbox (ADR 0078).
type ScreenRuntime struct {
	provider   *Provider
	httpClient *http.Client
}

func (p *Provider) ScreenRuntime() ports.ScreenRuntime {
	if p == nil {
		return nil
	}
	return &ScreenRuntime{
		provider:   p,
		httpClient: dialpolicy.PublicClient(),
	}
}

func (r *ScreenRuntime) ResolveImage(ctx context.Context, ref string, _ bool) (string, error) {
	ref = strings.TrimSpace(ref)
	if !domain.ValidMCPImageReference(ref) {
		return "", fmt.Errorf("%w: image reference is invalid", domain.ErrInvalid)
	}
	if domain.ValidPinnedImage(ref) {
		return ref, nil
	}
	return resolveRegistryDigest(ctx, r.httpClient, ref)
}

// ScreenSandbox builds the hardened Kubernetes Sandbox spec for one ephemeral screen (exported for tests).
func (r *ScreenRuntime) ScreenSandbox(launch ports.ScreenLaunch) *sandboxv1beta1.Sandbox {
	name := r.sandboxName(launch.InstanceID)
	runAsNonRoot := true
	allowPrivilegeEscalation := false
	readOnlyRootFilesystem := true
	uid, gid := int64(10002), int64(10002)
	mode := int32(0o400)
	ttl := r.provider.config.TTL
	if launch.IdleTimeout > 0 && launch.IdleTimeout*2 > ttl {
		ttl = launch.IdleTimeout * 2
	}
	shutdown := metav1.NewTime(time.Now().UTC().Add(ttl))
	policy := sandboxv1beta1.ShutdownPolicyDelete

	labels := map[string]string{
		labelOwned:                    "meridian",
		labelRole:                     screenRole,
		"meridian.orloj.io/screen-id": launch.InstanceID,
	}
	env := []corev1.EnvVar{
		{Name: "HOME", Value: "/home/screen"},
		{Name: "MERIDIAN_SCREEN_EGRESS", Value: string(launch.EgressMode)},
	}
	if launch.PreviewBridgeURL != "" {
		env = append(env, corev1.EnvVar{Name: "MERIDIAN_PREVIEW_BRIDGE_URL", Value: launch.PreviewBridgeURL})
	}
	if launch.EgressMode != domain.ScreenEgressCapsuleOnly && launch.EgressProxyURL != "" {
		env = append(env, corev1.EnvVar{Name: "MERIDIAN_SCREEN_EGRESS_PROXY", Value: launch.EgressProxyURL})
	}

	args := []string{
		"serve",
		fmt.Sprintf("--listen=:%d", screenPortNumber),
		"--token-file=" + screenTokenPath,
		"--preview-token-file=" + screenPreviewPath,
	}

	return &sandboxv1beta1.Sandbox{
		TypeMeta: metav1.TypeMeta{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: r.provider.config.Namespace,
			Labels:    labels,
			Annotations: map[string]string{
				annotationID: string(launch.CapsuleID),
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				Service: pointer(false),
				PodTemplate: sandboxv1beta1.PodTemplate{
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: labels},
					Spec: corev1.PodSpec{
						AutomountServiceAccountToken: pointer(false),
						RuntimeClassName:             optionalPointer(r.provider.config.RuntimeClass),
						SecurityContext: &corev1.PodSecurityContext{
							RunAsNonRoot:   &runAsNonRoot,
							RunAsUser:      &uid,
							RunAsGroup:     &gid,
							FSGroup:        &gid,
							SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
						},
						Containers: []corev1.Container{{
							Name:            "screen",
							Image:           launch.Image,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Args:            args,
							Env:             env,
							Ports: []corev1.ContainerPort{{
								Name:          "screend",
								ContainerPort: screenPortNumber,
								Protocol:      corev1.ProtocolTCP,
							}},
							SecurityContext: &corev1.SecurityContext{
								AllowPrivilegeEscalation: &allowPrivilegeEscalation,
								ReadOnlyRootFilesystem:   &readOnlyRootFilesystem,
								RunAsNonRoot:             &runAsNonRoot,
								Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
								SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
							},
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:              resource.MustParse("2"),
									corev1.ResourceMemory:           resource.MustParse("1536Mi"),
									corev1.ResourceEphemeralStorage: resource.MustParse("512Mi"),
								},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "token", MountPath: screenTokenMount, ReadOnly: true},
								{Name: "preview-token", MountPath: screenPreviewMount, ReadOnly: true},
								{Name: "tmp", MountPath: "/tmp"},
								{Name: "home", MountPath: "/home/screen"},
								{Name: "dshm", MountPath: "/dev/shm"},
							},
						}},
						Volumes: []corev1.Volume{
							{Name: "token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName: name + "-token", DefaultMode: &mode,
							}}},
							{Name: "preview-token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName: name + "-preview", DefaultMode: &mode,
							}}},
							memoryEmptyDirVolume("tmp", "128Mi"),
							memoryEmptyDirVolume("home", "64Mi"),
							memoryEmptyDirVolume("dshm", "256Mi"),
						},
					},
				},
			},
			Lifecycle:     sandboxv1beta1.Lifecycle{ShutdownTime: &shutdown, ShutdownPolicy: &policy},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
}

func (r *ScreenRuntime) Start(ctx context.Context, launch ports.ScreenLaunch) (ports.ScreenInstance, error) {
	if strings.TrimSpace(launch.InstanceID) == "" || strings.TrimSpace(launch.Image) == "" || len(launch.BearerToken) < 32 {
		return ports.ScreenInstance{}, fmt.Errorf("%w: screen launch config is invalid", domain.ErrInvalid)
	}
	if err := r.provider.recheckIsolation(ctx); err != nil {
		return ports.ScreenInstance{}, err
	}
	sbSpec := r.ScreenSandbox(launch)
	sb, err := r.provider.sandboxes.Create(ctx, sbSpec, metav1.CreateOptions{})
	if err != nil {
		return ports.ScreenInstance{}, mapKubernetesError("create screen Sandbox", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = r.Stop(context.Background(), launch.InstanceID)
		}
	}()

	ownerRef := *metav1.NewControllerRef(sb, schema.GroupVersionKind{
		Group: sandboxv1beta1.GroupVersion.Group, Version: sandboxv1beta1.GroupVersion.Version, Kind: "Sandbox",
	})
	secretsAPI := r.provider.core.CoreV1().Secrets(r.provider.config.Namespace)
	for _, s := range []struct {
		name string
		val  string
	}{
		{sb.Name + "-token", launch.BearerToken},
		{sb.Name + "-preview", launch.PreviewToken},
	} {
		sec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            s.name,
				Namespace:       r.provider.config.Namespace,
				Labels:          sbSpec.Labels,
				OwnerReferences: []metav1.OwnerReference{ownerRef},
			},
			Immutable: pointer(true),
			Type:      corev1.SecretTypeOpaque,
			Data:      map[string][]byte{"token": []byte(s.val)},
		}
		if _, err := secretsAPI.Create(ctx, sec, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return ports.ScreenInstance{}, mapKubernetesError("create screen Secret", err)
		}
	}

	// Wait for pod IP readiness.
	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var podIP string
	err = wait.PollUntilContextCancel(waitCtx, 250*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		pod, err := r.provider.core.CoreV1().Pods(r.provider.config.Namespace).Get(ctx, sb.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, nil
		}
		if pod.Status.Phase == corev1.PodRunning && pod.Status.PodIP != "" {
			podIP = pod.Status.PodIP
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return ports.ScreenInstance{}, fmt.Errorf("screen sandbox pod did not become ready: %w", err)
	}

	baseURL := fmt.Sprintf("http://%s:%d", podIP, screenPortNumber)
	cleanup = false
	return ports.ScreenInstance{
		InstanceID: launch.InstanceID,
		BaseURL:    baseURL,
		Token:      launch.BearerToken,
		HTTPClient: &http.Client{Timeout: 30 * time.Second},
		Close: func() error {
			return r.Stop(context.Background(), launch.InstanceID)
		},
	}, nil
}

func (r *ScreenRuntime) Stop(ctx context.Context, instanceID string) error {
	name := r.sandboxName(instanceID)
	err := r.provider.sandboxes.Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return mapKubernetesError("delete screen Sandbox", err)
	}
	return nil
}

func (r *ScreenRuntime) CleanupOrphans(ctx context.Context) error {
	listed, err := r.provider.sandboxes.List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=meridian,%s=%s", labelOwned, labelRole, screenRole),
	})
	if err != nil {
		return mapKubernetesError("list screen Sandboxes", err)
	}
	var errs []error
	for _, sb := range listed.Items {
		if delErr := r.provider.sandboxes.Delete(ctx, sb.Name, metav1.DeleteOptions{}); delErr != nil && !apierrors.IsNotFound(delErr) {
			errs = append(errs, delErr)
		}
	}
	return errors.Join(errs...)
}

func (r *ScreenRuntime) sandboxName(instanceID string) string {
	return r.provider.config.NamePrefix + "-screen-" + instanceID
}
