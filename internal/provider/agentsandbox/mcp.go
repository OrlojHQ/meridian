package agentsandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/ports"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxtyped "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/typed/api/v1beta1"
)

const (
	maxMCPWarmPool   = 8
	mcpContainer     = "mcp"
	mcpRole          = "mcp"
	mcpRoleWarm      = "mcp-warm"
	mcpRoleSecret    = "mcp-secret"
	mcpLabelInstance = "meridian.orloj.io/mcp-instance"
	mcpAnnImage      = "meridian.orloj.io/mcp-image"
	mcpAnnOwner      = "meridian.orloj.io/mcp-owner"
	mcpAnnServer     = "meridian.orloj.io/mcp-server"
	mcpDefaultMemory = "512Mi"
	mcpDefaultCPU    = "1"
	mcpDefaultEph    = "128Mi"
	mcpSecretLimit   = 768 << 10
	mcpStderrLimit   = 8 << 10
)

// mcpAttacher opens stdin and stdout of a running MCP container. Production
// uses the pod attach API. Tests substitute pipes. Stderr is not returned;
// the implementation keeps it off stdout.
type mcpAttacher func(ctx context.Context, namespace, pod, container string) (stdin io.WriteCloser, stdout io.ReadCloser, stderr io.Writer, err error)

// MCPRuntime implements ports.MCPRuntime with Agent Sandbox workloads.
type MCPRuntime struct {
	config    Config
	sandboxes sandboxtyped.SandboxInterface
	core      kubernetes.Interface
	rest      *rest.Config
	attach    mcpAttacher
	resolve   func(context.Context, string) (string, error)
	// registryHTTP is nil in production. nil selects dialpolicy.PublicClient,
	// which refuses redirects and private, link-local, and loopback addresses.
	// A test may set a PublicClient that trusts a local certificate.
	registryHTTP *http.Client
	recheck      func(context.Context) error
	now          func() time.Time
}

// NewMCPRuntime builds a runtime. rest may be nil when attach is replaced
// by a test. sandboxes is already scoped to the Station namespace.
func NewMCPRuntime(config Config, sandboxes sandboxtyped.SandboxInterface, core kubernetes.Interface, rest *rest.Config) (*MCPRuntime, error) {
	resolved, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	if sandboxes == nil || core == nil {
		return nil, fmt.Errorf("%w: Kubernetes clients are required", domain.ErrInvalid)
	}
	return &MCPRuntime{
		config: resolved, sandboxes: sandboxes, core: core, rest: rest,
		now: time.Now,
	}, nil
}

// MCPRuntime returns the Agent Sandbox implementation. It is nil only when
// this provider has no Kubernetes clients.
func (p *Provider) MCPRuntime() ports.MCPRuntime {
	if p == nil || p.sandboxes == nil || p.core == nil {
		return nil
	}
	runtime, err := NewMCPRuntime(p.config, p.sandboxes, p.core, p.restConfig)
	if err != nil {
		return nil
	}
	runtime.recheck = p.recheckIsolation
	return runtime
}

// ResolveImage returns a digest-pinned reference. A reference that is already
// name@sha256:… is returned unchanged and is never pulled. A tag is resolved
// through the registry; the registry body is discarded.
func (r *MCPRuntime) ResolveImage(ctx context.Context, ref string, _ bool) (string, error) {
	ref = strings.TrimSpace(ref)
	if !domain.ValidMCPImageReference(ref) {
		return "", fmt.Errorf("%w: image reference is invalid", domain.ErrInvalid)
	}
	if domain.ValidPinnedImage(ref) {
		return ref, nil
	}
	resolve := r.resolve
	if resolve == nil {
		resolve = func(ctx context.Context, ref string) (string, error) {
			return resolveRegistryDigest(ctx, r.registryHTTP, ref)
		}
	}
	pinned, err := resolve(ctx, ref)
	if err != nil {
		return "", err
	}
	if !domain.ValidPinnedImage(pinned) {
		return "", fmt.Errorf("%w: registry digest is invalid", domain.ErrInvalid)
	}
	return pinned, nil
}

// Start launches one hardened MCP sandbox from a pinned image. Secret
// material is a namespace Secret mounted only into that sandbox, and it is
// deleted if start fails.
func (r *MCPRuntime) Start(ctx context.Context, launch ports.MCPLaunch) (ports.MCPProcess, error) {
	if !domain.ValidPinnedImage(launch.Image) {
		return nil, fmt.Errorf("%w: MCP container image must be digest-pinned", domain.ErrInvalid)
	}
	if !validMCPInstanceID(launch.InstanceID) {
		return nil, fmt.Errorf("%w: MCP instance id is invalid", domain.ErrInvalid)
	}
	if r.attach == nil && r.rest == nil {
		return nil, fmt.Errorf("%w: MCP attach is not configured", domain.ErrUnsupported)
	}
	if r.recheck != nil {
		if err := r.recheck(ctx); err != nil {
			return nil, err
		}
	}
	r.ensureWarm(ctx, launch.Image)
	cleanup := true
	defer func() {
		if cleanup {
			_ = r.Stop(context.Background(), launch.InstanceID)
		}
	}()
	sandbox := r.sandbox(launch, r.secretName(launch.InstanceID), false)
	if len(launch.Env) == 0 && len(launch.Files) == 0 {
		sandbox = r.sandbox(launch, "", false)
	}
	created, err := r.sandboxes.Create(ctx, sandbox, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("%w: create MCP sandbox", domain.ErrInvalid)
	}
	if _, err := r.createSecret(ctx, launch, created); err != nil {
		return nil, err
	}
	pod, err := r.waitPod(ctx, launch.InstanceID)
	if err != nil {
		return nil, err
	}
	stdin, stdout, stderr, err := r.openAttach(ctx, pod.Name)
	if err != nil {
		return nil, fmt.Errorf("%w: attach MCP sandbox", domain.ErrUnsupported)
	}
	cleanup = false
	return &mcpProcess{
		runtime: r, id: launch.InstanceID, stdin: stdin, stdout: stdout, stderr: stderr,
	}, nil
}

// Stop deletes the sandbox and its secret. A missing object is success.
func (r *MCPRuntime) Stop(ctx context.Context, instanceID string) error {
	if !validMCPInstanceID(instanceID) {
		return fmt.Errorf("%w: MCP instance id is invalid", domain.ErrInvalid)
	}
	var errs []error
	if err := r.sandboxes.Delete(ctx, r.sandboxName(instanceID), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		errs = append(errs, fmt.Errorf("%w: delete MCP sandbox", domain.ErrInvalid))
	}
	if err := r.deleteSecret(ctx, r.secretName(instanceID)); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// CleanupOrphans deletes leftover MCP sandboxes, standby sandboxes, and secrets.
func (r *MCPRuntime) CleanupOrphans(ctx context.Context) error {
	var errs []error
	for _, role := range []string{mcpRole, mcpRoleWarm} {
		listed, err := r.sandboxes.List(ctx, metav1.ListOptions{LabelSelector: r.roleSelector(role)})
		if err != nil {
			errs = append(errs, fmt.Errorf("%w: list MCP sandboxes", domain.ErrInvalid))
			continue
		}
		for _, item := range listed.Items {
			if !strings.HasPrefix(item.Name, r.config.NamePrefix+"-mcp") {
				continue
			}
			if role == mcpRole {
				if err := r.deleteSecret(ctx, item.Name+"-sec"); err != nil {
					errs = append(errs, err)
				}
			}
			if err := r.sandboxes.Delete(ctx, item.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("%w: delete MCP sandbox", domain.ErrInvalid))
			}
		}
	}
	return errors.Join(errs...)
}

// Missing reports instance ids whose sandbox is gone, past its ShutdownTime,
// or has no running pod. The broker drops those warm entries.
func (r *MCPRuntime) Missing(ctx context.Context, instanceIDs []string) ([]string, error) {
	var gone []string
	now := r.now()
	for _, id := range instanceIDs {
		if !validMCPInstanceID(id) {
			continue
		}
		sandbox, err := r.sandboxes.Get(ctx, r.sandboxName(id), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			gone = append(gone, id)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%w: read MCP sandbox", domain.ErrInvalid)
		}
		if sandbox.Spec.Lifecycle.ShutdownTime != nil && !sandbox.Spec.Lifecycle.ShutdownTime.After(now) {
			gone = append(gone, id)
			continue
		}
		listed, err := r.core.CoreV1().Pods(r.config.Namespace).List(ctx, metav1.ListOptions{
			LabelSelector: labels.SelectorFromSet(labels.Set{
				labelOwned: "meridian", labelRole: mcpRole, mcpLabelInstance: id,
			}).String(),
		})
		if err != nil {
			return nil, fmt.Errorf("%w: list MCP pods", domain.ErrInvalid)
		}
		running := false
		for _, pod := range listed.Items {
			if pod.Status.Phase == corev1.PodRunning {
				running = true
				break
			}
		}
		if !running {
			gone = append(gone, id)
		}
	}
	return gone, nil
}

func (r *MCPRuntime) ensureWarm(ctx context.Context, image string) {
	if r.config.MCPWarmPool <= 0 || !domain.ValidPinnedImage(image) {
		return
	}
	sum := sha256.Sum256([]byte(image))
	hash := hex.EncodeToString(sum[:4])
	for i := 0; i < r.config.MCPWarmPool; i++ {
		name := fmt.Sprintf("%s-mcpw-%s-%d", r.config.NamePrefix, hash, i)
		if _, err := r.sandboxes.Get(ctx, name, metav1.GetOptions{}); err == nil {
			continue
		} else if !apierrors.IsNotFound(err) {
			return
		}
		launch := ports.MCPLaunch{InstanceID: fmt.Sprintf("w%s%d", hash, i), Image: image}
		sandbox := r.sandbox(launch, "", true)
		sandbox.Name = name
		if _, err := r.sandboxes.Create(ctx, sandbox, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return
		}
	}
}

func (r *MCPRuntime) sandbox(launch ports.MCPLaunch, secretName string, warm bool) *sandboxv1beta1.Sandbox {
	role := mcpRole
	if warm {
		role = mcpRoleWarm
	}
	runAsNonRoot := true
	allowPrivilegeEscalation := false
	readOnlyRootFilesystem := true
	privileged := false
	uid, gid := int64(65534), int64(65534)
	defaultMode := int32(0o444)
	policy := sandboxv1beta1.ShutdownPolicyDelete
	shutdown := metav1.NewTime(r.shutdownAt(launch.Idle))
	podLabels := map[string]string{
		labelOwned: "meridian",
		labelRole:  role,
	}
	if !warm {
		podLabels[mcpLabelInstance] = launch.InstanceID
	}
	annotations := map[string]string{}
	if safeAnnotation(launch.Image) {
		annotations[mcpAnnImage] = launch.Image
	}
	if !warm && safeAnnotation(launch.Owner) {
		annotations[mcpAnnOwner] = launch.Owner
	}
	if !warm && safeAnnotation(launch.Server) {
		annotations[mcpAnnServer] = launch.Server
	}
	memory := resource.MustParse(mcpDefaultMemory)
	if launch.MemoryBytes > 0 {
		memory = *resource.NewQuantity(launch.MemoryBytes, resource.BinarySI)
	}
	cpu := resource.MustParse(mcpDefaultCPU)
	if launch.NanoCPUs > 0 {
		cpu = *resource.NewMilliQuantity(launch.NanoCPUs/1_000_000, resource.DecimalSI)
	}
	container := corev1.Container{
		Name:            mcpContainer,
		Image:           launch.Image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Stdin:           !warm,
		StdinOnce:       false,
		TTY:             false,
		SecurityContext: &corev1.SecurityContext{
			Privileged:               &privileged,
			AllowPrivilegeEscalation: &allowPrivilegeEscalation,
			ReadOnlyRootFilesystem:   &readOnlyRootFilesystem,
			RunAsNonRoot:             &runAsNonRoot,
			RunAsUser:                &uid,
			RunAsGroup:               &gid,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceCPU:              cpu,
			corev1.ResourceMemory:           memory,
			corev1.ResourceEphemeralStorage: resource.MustParse(mcpDefaultEph),
		}},
		VolumeMounts: []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}},
	}
	restart := corev1.RestartPolicyAlways
	if warm {
		// Do not assume the image contains sleep or a shell. The image
		// entrypoint runs with stdin open. RestartPolicy Never keeps an
		// entrypoint that exits from crash-looping after the pull.
		container.Stdin = true
		restart = corev1.RestartPolicyNever
	} else {
		if len(launch.Command) > 0 {
			container.Command = append([]string(nil), launch.Command...)
		}
		if len(launch.Args) > 0 {
			container.Args = append([]string(nil), launch.Args...)
		}
	}
	volumes := []corev1.Volume{{
		Name: "tmp",
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
			Medium: corev1.StorageMediumMemory, SizeLimit: quantityPointer("64Mi"),
		}},
	}}
	if secretName != "" && !warm {
		envKeys := make([]string, 0, len(launch.Env))
		for key := range launch.Env {
			envKeys = append(envKeys, key)
		}
		sort.Strings(envKeys)
		for _, key := range envKeys {
			container.Env = append(container.Env, corev1.EnvVar{
				Name: key,
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
					Key:                  key,
				}},
			})
		}
		for index, target := range orderedFilePaths(launch.Files) {
			container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
				Name: "secrets", MountPath: target, SubPath: fmt.Sprintf("f%d", index), ReadOnly: true,
			})
		}
		if len(launch.Files) > 0 {
			volumes = append(volumes, corev1.Volume{Name: "secrets", VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: secretName, DefaultMode: &defaultMode},
			}})
		}
	}
	name := r.sandboxName(launch.InstanceID)
	if warm {
		name = ""
	}
	sandboxLabels := map[string]string{labelOwned: "meridian", labelRole: role}
	if !warm {
		sandboxLabels[mcpLabelInstance] = launch.InstanceID
	}
	return &sandboxv1beta1.Sandbox{
		TypeMeta: metav1.TypeMeta{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox"},
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: r.config.Namespace, Labels: sandboxLabels, Annotations: annotations,
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				Service: pointer(false),
				PodTemplate: sandboxv1beta1.PodTemplate{
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: podLabels, Annotations: annotations},
					Spec: corev1.PodSpec{
						AutomountServiceAccountToken: pointer(false),
						EnableServiceLinks:           pointer(false),
						RuntimeClassName:             optionalPointer(r.config.RuntimeClass),
						HostNetwork:                  false,
						HostPID:                      false,
						HostIPC:                      false,
						RestartPolicy:                restart,
						SecurityContext: &corev1.PodSecurityContext{
							RunAsNonRoot: &runAsNonRoot, RunAsUser: &uid, RunAsGroup: &gid,
							FSGroup: &gid, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
						},
						Containers: []corev1.Container{container},
						Volumes:    volumes,
					},
				},
			},
			Lifecycle:     sandboxv1beta1.Lifecycle{ShutdownTime: &shutdown, ShutdownPolicy: &policy},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
}

// shutdownAt is the controller's hard ceiling. Sliding idle is meridiand's
// reaper; a ShutdownTime of idle+1m would delete a server that is still in use.
func (r *MCPRuntime) shutdownAt(time.Duration) time.Time {
	return r.now().Add(r.config.TTL)
}

func (r *MCPRuntime) createSecret(ctx context.Context, launch ports.MCPLaunch, owner *sandboxv1beta1.Sandbox) (string, error) {
	if len(launch.Env) == 0 && len(launch.Files) == 0 {
		return "", nil
	}
	var total int
	data := map[string][]byte{}
	for key, value := range launch.Env {
		if !validSecretKey(key) {
			return "", fmt.Errorf("%w: MCP env name cannot be a Kubernetes secret key", domain.ErrInvalid)
		}
		total += len(value)
		data[key] = []byte(value)
	}
	for index, target := range orderedFilePaths(launch.Files) {
		if !domain.ValidMCPMountPath(target) {
			return "", fmt.Errorf("%w: MCP secret mount path is invalid", domain.ErrInvalid)
		}
		value := launch.Files[target]
		total += len(value)
		data[fmt.Sprintf("f%d", index)] = append([]byte(nil), value...)
	}
	if total > mcpSecretLimit {
		return "", fmt.Errorf("%w: MCP secrets exceed the Kubernetes Secret limit", domain.ErrInvalid)
	}
	name := r.secretName(launch.InstanceID)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: r.config.Namespace,
			Labels: map[string]string{
				labelOwned: "meridian", labelRole: mcpRoleSecret, mcpLabelInstance: launch.InstanceID,
			},
			OwnerReferences: mcpSecretOwner(owner),
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	if _, err := r.core.CoreV1().Secrets(r.config.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		for _, value := range data {
			for i := range value {
				value[i] = 0
			}
		}
		return "", fmt.Errorf("%w: create MCP secret", domain.ErrInvalid)
	}
	for _, value := range data {
		for i := range value {
			value[i] = 0
		}
	}
	return name, nil
}

func mcpSecretOwner(owner *sandboxv1beta1.Sandbox) []metav1.OwnerReference {
	if owner == nil || owner.UID == "" {
		return nil
	}
	return []metav1.OwnerReference{*metav1.NewControllerRef(owner, sandboxv1beta1.GroupVersion.WithKind("Sandbox"))}
}

func (r *MCPRuntime) deleteSecret(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	err := r.core.CoreV1().Secrets(r.config.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: delete MCP secret", domain.ErrInvalid)
	}
	return nil
}

func (r *MCPRuntime) waitPod(ctx context.Context, instanceID string) (*corev1.Pod, error) {
	deadline := r.now().Add(r.config.StartTimeout)
	selector := labels.SelectorFromSet(labels.Set{
		labelOwned: "meridian", labelRole: mcpRole, mcpLabelInstance: instanceID,
	}).String()
	for {
		listed, err := r.core.CoreV1().Pods(r.config.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			return nil, fmt.Errorf("%w: list MCP pods", domain.ErrInvalid)
		}
		for i := range listed.Items {
			if listed.Items[i].Status.Phase == corev1.PodRunning {
				return &listed.Items[i], nil
			}
		}
		if r.now().After(deadline) {
			return nil, fmt.Errorf("%w: MCP sandbox did not become ready", domain.ErrUnsupported)
		}
		timer := time.NewTimer(20 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (r *MCPRuntime) openAttach(ctx context.Context, pod string) (io.WriteCloser, io.ReadCloser, *mcpgateway.ByteRing, error) {
	stderr := mcpgateway.NewByteRing(mcpStderrLimit)
	if r.attach != nil {
		stdin, stdout, errWriter, err := r.attach(ctx, r.config.Namespace, pod, mcpContainer)
		if err != nil {
			return nil, nil, nil, err
		}
		if errWriter != nil {
			// The test attacher owns stderr. Keep the ring for Diagnostics
			// by tee-ing when the attacher returns a writer that is the ring.
			if ring, ok := errWriter.(*mcpgateway.ByteRing); ok {
				stderr = ring
			}
		}
		return stdin, stdout, stderr, nil
	}
	req := r.core.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(r.config.Namespace).
		Name(pod).
		SubResource("attach")
	req.VersionedParams(&corev1.PodAttachOptions{
		Container: mcpContainer, Stdin: true, Stdout: true, Stderr: true, TTY: false,
	}, scheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(r.rest, http.MethodPost, req.URL())
	if err != nil {
		return nil, nil, nil, err
	}
	stdinReader, stdinWriter := io.Pipe()
	stdoutReader, stdoutWriter := io.Pipe()
	streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		defer cancel()
		_ = executor.StreamWithContext(streamCtx, remotecommand.StreamOptions{
			Stdin: stdinReader, Stdout: stdoutWriter, Stderr: stderr, Tty: false,
		})
		_ = stdoutWriter.Close()
		_ = stdinReader.Close()
	}()
	return &cancelWriter{WriteCloser: stdinWriter, cancel: cancel}, stdoutReader, stderr, nil
}

func (r *MCPRuntime) sandboxName(instanceID string) string {
	return r.config.NamePrefix + "-mcp-" + instanceID
}

func (r *MCPRuntime) secretName(instanceID string) string {
	return r.sandboxName(instanceID) + "-sec"
}

func (r *MCPRuntime) roleSelector(role string) string {
	return labels.SelectorFromSet(labels.Set{labelOwned: "meridian", labelRole: role}).String()
}

func orderedFilePaths(files map[string][]byte) []string {
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

func validMCPInstanceID(id string) bool {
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

func validSecretKey(key string) bool {
	if key == "" || len(key) > 253 {
		return false
	}
	for _, r := range key {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func safeAnnotation(value string) bool {
	return value != "" && len(value) <= 253 && !strings.ContainsAny(value, "\x00\r\n")
}

type cancelWriter struct {
	io.WriteCloser
	cancel context.CancelFunc
}

func (w *cancelWriter) Close() error {
	err := w.WriteCloser.Close()
	if w.cancel != nil {
		w.cancel()
	}
	return err
}

type mcpProcess struct {
	runtime *MCPRuntime
	id      string
	stdin   io.WriteCloser
	stdout  io.Reader
	stderr  *mcpgateway.ByteRing
	once    sync.Once
	err     error
}

func (p *mcpProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *mcpProcess) Stdout() io.Reader     { return p.stdout }

func (p *mcpProcess) Diagnostics() string {
	if p.stderr == nil {
		return ""
	}
	return p.stderr.Text()
}

func (p *mcpProcess) Close() error {
	p.once.Do(func() {
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p.err = p.runtime.Stop(ctx, p.id)
	})
	return p.err
}
