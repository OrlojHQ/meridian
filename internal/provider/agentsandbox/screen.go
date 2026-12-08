package agentsandbox

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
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
	screenRole       = "screen"
	screenPortNumber = 7790
	screenTLSMount   = "/var/run/meridian/screen-tls"
	screenIDLabel    = "meridian.orloj.io/screen-id"
	screenDialWait   = 60 * time.Second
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
	connection, session, err := p.attachRuntime(ctx, resourceID, func(client *capsuleproto.Client) (*websocket.Conn, error) {
		return client.AttachScreenPreview(ctx, port, path, header)
	})
	if err != nil {
		return nil, "", err
	}
	return &attachment{connection: connection, session: session}, connection.Subprotocol(), nil
}

// ScreenRuntime implements ports.ScreenRuntime using Agent Sandbox (ADR 0078).
// meridiand dials each screen pod over mutual TLS pinned to that screen's own
// certificate, and the screen tunnel runs over the connection. The pod needs
// no egress: the Helm NetworkPolicy denies all of it.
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

func screenTLSSecretName(sandboxName string) string { return sandboxName + "-tls" }

// ScreenSandbox builds the hardened Kubernetes Sandbox spec for one ephemeral screen (exported for tests).
func (r *ScreenRuntime) ScreenSandbox(launch ports.ScreenLaunch) *sandboxv1beta1.Sandbox {
	name := r.sandboxName(launch.InstanceID)
	runAsNonRoot := true
	allowPrivilegeEscalation := false
	readOnlyRootFilesystem := true
	shareProcessNamespace := true
	uid, gid := int64(10002), int64(10002)
	mode := int32(0o400)
	ttl := r.provider.config.TTL
	if launch.IdleTimeout > 0 && launch.IdleTimeout*2 > ttl {
		ttl = launch.IdleTimeout * 2
	}
	shutdown := metav1.NewTime(time.Now().UTC().Add(ttl))
	policy := sandboxv1beta1.ShutdownPolicyDelete
	egress := launch.EgressMode
	if !egress.Valid() {
		egress = domain.ScreenEgressCapsuleOnly
	}

	labels := map[string]string{
		labelOwned:    "meridian",
		labelRole:     screenRole,
		screenIDLabel: launch.InstanceID,
	}
	args := []string{
		"serve",
		"--tunnel=tls",
		"--tls-listen=:" + strconv.Itoa(screenPortNumber),
		"--tls-cert-file=" + screenTLSMount + "/" + capsuleproto.PodTLSServerCert,
		"--tls-key-file=" + screenTLSMount + "/" + capsuleproto.PodTLSServerKey,
		"--tls-client-cert-file=" + screenTLSMount + "/" + capsuleproto.PodTLSClientCert,
		"--egress=" + string(egress),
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
						EnableServiceLinks:           pointer(false),
						// The pause container is PID 1 and reaps zombies.
						ShareProcessNamespace: &shareProcessNamespace,
						RuntimeClassName:      optionalPointer(r.provider.config.RuntimeClass),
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
							Env:             []corev1.EnvVar{{Name: "HOME", Value: "/home/screen"}},
							Ports: []corev1.ContainerPort{{
								Name:          "screen-tunnel",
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
								{Name: "tls", MountPath: screenTLSMount, ReadOnly: true},
								{Name: "tmp", MountPath: "/tmp"},
								{Name: "home", MountPath: "/home/screen"},
								{Name: "dshm", MountPath: "/dev/shm"},
							},
						}},
						Volumes: []corev1.Volume{
							{Name: "tls", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName: screenTLSSecretName(name), DefaultMode: &mode,
								Items: []corev1.KeyToPath{
									{Key: capsuleproto.PodTLSServerCert, Path: capsuleproto.PodTLSServerCert},
									{Key: capsuleproto.PodTLSServerKey, Path: capsuleproto.PodTLSServerKey},
									{Key: capsuleproto.PodTLSClientCert, Path: capsuleproto.PodTLSClientCert},
								},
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
	if strings.TrimSpace(launch.InstanceID) == "" || !domain.ValidPinnedImage(launch.Image) {
		return ports.ScreenInstance{}, fmt.Errorf("%w: screen launch config is invalid", domain.ErrInvalid)
	}
	if !r.provider.config.InCluster && r.provider.forwarder == nil {
		return ports.ScreenInstance{}, fmt.Errorf("%w: no transport reaches screen pods", domain.ErrUnsupported)
	}
	if err := r.provider.recheckIsolation(ctx); err != nil {
		return ports.ScreenInstance{}, err
	}
	sbSpec := r.ScreenSandbox(launch)
	material, err := capsuleproto.GeneratePodTLS(
		capsuleproto.PodTLSServerName(sbSpec.Name), sbSpec.Spec.Lifecycle.ShutdownTime.Add(time.Hour),
	)
	if err != nil {
		return ports.ScreenInstance{}, err
	}
	tlsConfig, err := capsuleproto.ClientTLSConfig(material, capsuleproto.PodTLSServerName(sbSpec.Name))
	if err != nil {
		return ports.ScreenInstance{}, err
	}
	sb, err := r.provider.sandboxes.Create(ctx, sbSpec, metav1.CreateOptions{})
	if err != nil {
		return ports.ScreenInstance{}, mapKubernetesError("create screen Sandbox", err)
	}
	cleanup := true
	var forward ForwardSession
	defer func() {
		if cleanup {
			if forward != nil {
				_ = forward.Close()
			}
			_ = r.Stop(context.Background(), launch.InstanceID)
		}
	}()

	// The Secret holds the server's key and the client's certificate; the
	// client key stays in meridiand's memory.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      screenTLSSecretName(sb.Name),
			Namespace: r.provider.config.Namespace,
			Labels:    sbSpec.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sb, schema.GroupVersionKind{
				Group: sandboxv1beta1.GroupVersion.Group, Version: sandboxv1beta1.GroupVersion.Version, Kind: "Sandbox",
			})},
		},
		Immutable: pointer(true),
		Type:      corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			capsuleproto.PodTLSServerCert: material[capsuleproto.PodTLSServerCert],
			capsuleproto.PodTLSServerKey:  material[capsuleproto.PodTLSServerKey],
			capsuleproto.PodTLSClientCert: material[capsuleproto.PodTLSClientCert],
		},
	}
	if _, err := r.provider.core.CoreV1().Secrets(r.provider.config.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		return ports.ScreenInstance{}, mapKubernetesError("create screen TLS Secret", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, screenDialWait)
	defer cancel()
	pod, err := r.waitForPod(waitCtx, sb, launch.InstanceID)
	if err != nil {
		return ports.ScreenInstance{}, err
	}
	var address string
	if r.provider.config.InCluster {
		ip := net.ParseIP(pod.Status.PodIP)
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
			return ports.ScreenInstance{}, fmt.Errorf("%w: screen pod has no usable IP", domain.ErrIllegalTransition)
		}
		address = net.JoinHostPort(ip.String(), strconv.Itoa(screenPortNumber))
	} else {
		forward, err = r.provider.forwarder.Forward(waitCtx, r.provider.config.Namespace, pod.Name, screenPortNumber)
		if err != nil {
			return ports.ScreenInstance{}, fmt.Errorf("forward screen pod: %w", err)
		}
		parsed, err := url.Parse(forward.URL())
		if err != nil || parsed.Host == "" {
			return ports.ScreenInstance{}, errors.New("screen port-forward returned an invalid address")
		}
		address = parsed.Host
	}

	// meridian-screend listens only after its browser is ready; the pinned
	// handshake, not the address, identifies this screen.
	var conn *tls.Conn
	err = wait.PollUntilContextCancel(waitCtx, 500*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: tlsConfig}
		raw, dialErr := dialer.DialContext(ctx, "tcp", address)
		if dialErr != nil {
			return false, nil
		}
		conn = raw.(*tls.Conn)
		return true, nil
	})
	if err != nil {
		return ports.ScreenInstance{}, fmt.Errorf("screen pod did not accept the tunnel: %w", err)
	}

	cleanup = false
	session := forward
	return ports.ScreenInstance{
		InstanceID: launch.InstanceID,
		Conn:       conn,
		Close: func() error {
			_ = conn.Close()
			if session != nil {
				_ = session.Close()
			}
			return r.Stop(context.Background(), launch.InstanceID)
		},
	}, nil
}

// waitForPod waits for the running pod the screen Sandbox controls.
func (r *ScreenRuntime) waitForPod(ctx context.Context, sb *sandboxv1beta1.Sandbox, instanceID string) (*corev1.Pod, error) {
	var found *corev1.Pod
	err := wait.PollUntilContextCancel(ctx, 250*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		pod, err := r.provider.core.CoreV1().Pods(r.provider.config.Namespace).Get(ctx, sb.Name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		if !metav1.IsControlledBy(pod, sb) || pod.Labels[labelRole] != screenRole || pod.Labels[screenIDLabel] != instanceID {
			return false, fmt.Errorf("%w: screen pod is not controlled by its Sandbox", domain.ErrConflict)
		}
		if pod.Status.Phase == corev1.PodRunning && pod.Status.PodIP != "" {
			found = pod
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return nil, fmt.Errorf("screen sandbox pod did not become ready: %w", err)
	}
	return found, nil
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
