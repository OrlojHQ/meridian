package agentsandbox

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

// ADR 0065: an in-cluster control plane reaches capsuled on the pod IP over
// mutual TLS. Port-forward remains for out-of-cluster daemons and for
// Sandboxes created before the pod transport existed.
const (
	podTLSPort          = 7778
	podTLSMountDir      = "/var/run/meridian/tls"
	podTLSVolume        = "pod-tls"
	podTLSRole          = "tls"
	annotationTransport = "meridian.orloj.io/transport"

	transportPodMTLS     = "pod-mtls"
	transportPortForward = "port-forward"

	// podTLSCertLifetime bounds per-Capsule mTLS certificates independently of
	// the initial idle ShutdownTime so active Capsules whose idle TTL is
	// extended across days keep working over pod-mTLS (ADR 0075). The Secret
	// remains immutable, single-Capsule scoped, and owner-referenced to the
	// Sandbox so it is deleted with the Sandbox.
	podTLSCertLifetime = 365 * 24 * time.Hour
)

// newSandboxTransport is the transport a Sandbox created now records.
func (p *Provider) newSandboxTransport() string {
	if p.config.InCluster {
		return transportPodMTLS
	}
	return transportPortForward
}

// sandboxTransport reads the transport a Sandbox was created or upgraded
// with. A Sandbox from before ADR 0065 has none and uses port-forward.
func sandboxTransport(sandbox *sandboxv1beta1.Sandbox) (string, error) {
	switch value := sandbox.Annotations[annotationTransport]; value {
	case "", transportPortForward:
		return transportPortForward, nil
	case transportPodMTLS:
		return transportPodMTLS, nil
	default:
		return "", fmt.Errorf("%w: Sandbox transport annotation is invalid", domain.ErrCorrupt)
	}
}

func podTLSSecretName(sandboxName string) string { return sandboxName + "-tls" }

// applyPodMTLS gives a Pod template capsuled's pod-network listener: its
// flags, port, and a read-only projection of the TLS Secret that leaves the
// client key out. It is idempotent, so an upgrade can apply it again.
func applyPodMTLS(spec *corev1.PodSpec, sandboxName string) {
	defaultMode := int32(0o400)
	if !slices.ContainsFunc(spec.Volumes, func(volume corev1.Volume) bool { return volume.Name == podTLSVolume }) {
		spec.Volumes = append(spec.Volumes, corev1.Volume{Name: podTLSVolume, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: podTLSSecretName(sandboxName), DefaultMode: &defaultMode,
				Items: []corev1.KeyToPath{
					{Key: capsuleproto.PodTLSServerCert, Path: capsuleproto.PodTLSServerCert},
					{Key: capsuleproto.PodTLSServerKey, Path: capsuleproto.PodTLSServerKey},
					{Key: capsuleproto.PodTLSClientCert, Path: capsuleproto.PodTLSClientCert},
				},
			},
		}})
	}
	container := &spec.Containers[0]
	if !slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool { return mount.Name == podTLSVolume }) {
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: podTLSVolume, MountPath: podTLSMountDir, ReadOnly: true,
		})
	}
	if !slices.ContainsFunc(container.Ports, func(port corev1.ContainerPort) bool { return port.ContainerPort == podTLSPort }) {
		container.Ports = append(container.Ports, corev1.ContainerPort{
			Name: "capsuled-tls", ContainerPort: podTLSPort, Protocol: corev1.ProtocolTCP,
		})
	}
	if !slices.ContainsFunc(container.Args, func(arg string) bool { return strings.HasPrefix(arg, "--tls-listen=") }) {
		container.Args = append(container.Args,
			"--tls-listen=:"+strconv.Itoa(podTLSPort),
			"--tls-cert-file="+podTLSMountDir+"/"+capsuleproto.PodTLSServerCert,
			"--tls-key-file="+podTLSMountDir+"/"+capsuleproto.PodTLSServerKey,
			"--tls-client-cert-file="+podTLSMountDir+"/"+capsuleproto.PodTLSClientCert,
		)
	}
}

// ensurePodTLSSecret returns the Sandbox's TLS Secret, creating it with fresh
// material when it does not exist. Certificates use a bounded per-Capsule
// validity independent of the initial idle ShutdownTime so extending the
// Sandbox's idle lifetime does not expire the mounted Secret (ADR 0075); the
// Secret is owner-referenced to the Sandbox and removed when it is deleted.
func (p *Provider) ensurePodTLSSecret(
	ctx context.Context,
	sandbox *sandboxv1beta1.Sandbox,
	capsuleID domain.CapsuleID,
) (*corev1.Secret, error) {
	existing, err := p.podTLSSecret(ctx, sandbox, capsuleID)
	if err == nil || !apierrors.IsNotFound(err) {
		return existing, err
	}
	notAfter := p.clockNow().Add(podTLSCertLifetime)
	if sandbox.Spec.Lifecycle.ShutdownTime != nil {
		if minExpiry := sandbox.Spec.Lifecycle.ShutdownTime.Time.Add(time.Hour); minExpiry.After(notAfter) {
			notAfter = minExpiry
		}
	}
	material, err := capsuleproto.GeneratePodTLS(
		capsuleproto.PodTLSServerName(sandbox.Name), notAfter,
	)
	if err != nil {
		return nil, err
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: podTLSSecretName(sandbox.Name), Namespace: p.config.Namespace,
			Labels:      p.labels(capsuleID, podTLSRole),
			Annotations: map[string]string{annotationID: string(capsuleID)},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(
				sandbox, schema.GroupVersionKind{Group: sandboxv1beta1.GroupVersion.Group,
					Version: sandboxv1beta1.GroupVersion.Version, Kind: "Sandbox"},
			)},
		},
		Immutable: pointer(true), Type: corev1.SecretTypeOpaque, Data: material,
	}
	created, err := p.core.CoreV1().Secrets(p.config.Namespace).Create(ctx, secret, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return p.podTLSSecret(ctx, sandbox, capsuleID)
	}
	if err != nil {
		return nil, mapKubernetesError("create Capsule TLS Secret", err)
	}
	return created, nil
}

// podTLSSecret reads and verifies the Sandbox's TLS Secret. A missing Secret
// is returned as the Kubernetes NotFound error so callers can create it.
func (p *Provider) podTLSSecret(
	ctx context.Context,
	sandbox *sandboxv1beta1.Sandbox,
	capsuleID domain.CapsuleID,
) (*corev1.Secret, error) {
	secret, err := p.core.CoreV1().Secrets(p.config.Namespace).Get(
		ctx, podTLSSecretName(sandbox.Name), metav1.GetOptions{},
	)
	if apierrors.IsNotFound(err) {
		return nil, err
	}
	if err != nil {
		return nil, mapKubernetesError("get Capsule TLS Secret", err)
	}
	if err := p.verifyOwnedMeta(secret.ObjectMeta, capsuleID, podTLSRole); err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(secret, sandbox) {
		return nil, fmt.Errorf("%w: Capsule TLS Secret owner does not match Sandbox", domain.ErrConflict)
	}
	if err := capsuleproto.ValidatePodTLS(secret.Data, capsuleproto.PodTLSServerName(sandbox.Name)); err != nil {
		return nil, fmt.Errorf("%w: Capsule TLS Secret is invalid", domain.ErrCorrupt)
	}
	return secret, nil
}

type cachedPodClient struct {
	podUID  types.UID
	address string
	url     string
	client  *capsuleproto.Client
}

func (p *Provider) cachedPodClient(resourceID string) *cachedPodClient {
	p.podClientMu.RLock()
	entry := p.podClients[resourceID]
	p.podClientMu.RUnlock()
	return entry
}

func (p *Provider) storePodClient(resourceID string, entry *cachedPodClient) {
	if resourceID == "" || entry == nil {
		return
	}
	p.podClientMu.Lock()
	if p.podClients == nil {
		p.podClients = make(map[string]*cachedPodClient)
	}
	prev := p.podClients[resourceID]
	p.podClients[resourceID] = entry
	p.podClientMu.Unlock()
	if prev != nil && prev.client != entry.client {
		prev.client.CloseIdleConnections()
	}
}

func (p *Provider) invalidatePodClient(resourceID string) {
	p.podClientMu.Lock()
	prev := p.podClients[resourceID]
	delete(p.podClients, resourceID)
	p.podClientMu.Unlock()
	if prev != nil {
		prev.client.CloseIdleConnections()
	}
}

// podMTLSClient connects to capsuled on the pod IP, pinned to this Capsule's
// server certificate (ADR 0065). The pin, not the IP, identifies the Capsule:
// a reused pod IP fails the handshake instead of receiving the token.
func (p *Provider) podMTLSClient(
	ctx context.Context,
	sandbox *sandboxv1beta1.Sandbox,
	capsuleID domain.CapsuleID,
	pod *corev1.Pod,
	token string,
) (*capsuleproto.Client, ForwardSession, error) {
	secret, err := p.podTLSSecret(ctx, sandbox, capsuleID)
	if apierrors.IsNotFound(err) {
		return nil, nil, fmt.Errorf("%w: Capsule TLS Secret is missing", domain.ErrCorrupt)
	}
	if err != nil {
		return nil, nil, err
	}
	config, err := capsuleproto.ClientTLSConfig(secret.Data, capsuleproto.PodTLSServerName(sandbox.Name))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: Capsule TLS Secret is invalid", domain.ErrCorrupt)
	}
	address, err := p.podAddress(pod)
	if err != nil {
		return nil, nil, err
	}
	endpoint := "https://" + address
	client, err := capsuleproto.NewTLSClient(endpoint, token, config)
	if err != nil {
		return nil, nil, err
	}
	p.storePodClient(sandbox.Name, &cachedPodClient{
		podUID:  pod.UID,
		address: address,
		url:     endpoint,
		client:  client,
	})
	return client, pooledPodSession{url: endpoint}, nil
}

// defaultPodAddress is the pod IP and capsuled's pod-network port.
func defaultPodAddress(pod *corev1.Pod) (string, error) {
	ip := net.ParseIP(pod.Status.PodIP)
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return "", fmt.Errorf("%w: Sandbox pod has no usable IP", domain.ErrIllegalTransition)
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(podTLSPort)), nil
}

// pooledPodSession is a non-closing ForwardSession backed by a cached pinned
// TLS client so HTTP/1.1 keep-alive connections survive across RPCs.
type pooledPodSession struct {
	url string
}

func (s pooledPodSession) URL() string { return s.url }
func (pooledPodSession) Close() error  { return nil }
