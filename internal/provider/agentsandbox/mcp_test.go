package agentsandbox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/dialpolicy"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/ports"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxfake "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
)

var testMCPImage = "ghcr.io/example/mcp@sha256:" + strings.Repeat("ab", 32)

func readRepoFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", path))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func testMCPConfig(pool int) Config {
	return Config{
		Namespace: "meridian", NamePrefix: "meridian",
		TTL: time.Hour, OperationTimeout: time.Second, StartTimeout: 2 * time.Second, SetupTimeout: time.Second,
		VolumeSize: "1Gi", HomeVolumeSize: "1Gi", MemoryLimit: "512Mi", CPULimit: "1", EphemeralLimit: "128Mi",
		RuntimeClass: "gvisor", MCPWarmPool: pool,
	}
}

func testMCPCluster(t *testing.T, pool int) (*MCPRuntime, *sandboxfake.Clientset, *kubernetesfake.Clientset) {
	t.Helper()
	agents := sandboxfake.NewSimpleClientset()
	core := kubernetesfake.NewSimpleClientset()
	agents.PrependReactor("create", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		create := action.(ktesting.CreateAction)
		sandbox := create.GetObject().(*sandboxv1beta1.Sandbox).DeepCopy()
		sandbox.UID = types.UID("uid-" + sandbox.Name)
		sandbox.ResourceVersion = "1"
		if err := agents.Tracker().Create(sandboxv1beta1.GroupVersion.WithResource("sandboxes"), sandbox, sandbox.Namespace); err != nil {
			return true, nil, err
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: sandbox.Name + "-pod", Namespace: sandbox.Namespace,
				Labels: sandbox.Spec.PodTemplate.ObjectMeta.Labels,
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		if err := core.Tracker().Add(pod); err != nil {
			return true, nil, err
		}
		return true, sandbox, nil
	})
	runtime, err := NewMCPRuntime(testMCPConfig(pool), agents.AgentsV1beta1().Sandboxes("meridian"), core, nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime.attach = func(context.Context, string, string, string) (io.WriteCloser, io.ReadCloser, io.Writer, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		go func() {
			_, _ = io.Copy(outW, inR)
			_ = outW.Close()
		}()
		return inW, outR, mcpgateway.NewByteRing(32), nil
	}
	return runtime, agents, core
}

func TestMCPStartHardensAndKeepsSecretsOffTheSandboxSpec(t *testing.T) {
	runtime, agents, core := testMCPCluster(t, 0)
	const secret = "super-secret-token-value"
	proc, err := runtime.Start(context.Background(), ports.MCPLaunch{
		InstanceID: "m0123456789ab", Image: testMCPImage,
		Command: []string{"/mcp"}, Args: []string{"serve"},
		Env:   map[string]string{"TOKEN": secret},
		Files: map[string][]byte{"/secrets/token": []byte(secret)},
		Owner: "usr_owner", Server: "mcp_mail", Idle: 5 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := agents.AgentsV1beta1().Sandboxes("meridian").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(listed.Items) != 1 {
		t.Fatalf("sandboxes = %d %v", len(listed.Items), err)
	}
	sandbox := listed.Items[0]
	raw, _ := json.Marshal(sandbox)
	if strings.Contains(string(raw), secret) {
		t.Fatal("secret value was copied into the sandbox object")
	}
	spec := sandbox.Spec.PodTemplate.Spec
	if spec.RuntimeClassName == nil || *spec.RuntimeClassName != "gvisor" {
		t.Fatalf("runtime class = %v", spec.RuntimeClassName)
	}
	if spec.HostNetwork || spec.HostPID || spec.HostIPC || spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken {
		t.Fatal("pod is not isolated from the host and service account")
	}
	if len(spec.Containers) != 1 {
		t.Fatal("expected one container")
	}
	container := spec.Containers[0]
	if container.Image != testMCPImage || container.SecurityContext == nil ||
		container.SecurityContext.AllowPrivilegeEscalation == nil || *container.SecurityContext.AllowPrivilegeEscalation ||
		container.SecurityContext.ReadOnlyRootFilesystem == nil || !*container.SecurityContext.ReadOnlyRootFilesystem ||
		container.SecurityContext.RunAsNonRoot == nil || !*container.SecurityContext.RunAsNonRoot ||
		container.SecurityContext.RunAsUser == nil || *container.SecurityContext.RunAsUser != 65534 ||
		len(container.SecurityContext.Capabilities.Drop) != 1 || container.SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Fatalf("container hardening = %#v", container.SecurityContext)
	}
	if len(container.Env) != 1 || container.Env[0].Value != "" || container.Env[0].ValueFrom == nil ||
		container.Env[0].ValueFrom.SecretKeyRef == nil || container.Env[0].ValueFrom.SecretKeyRef.Key != "TOKEN" {
		t.Fatalf("env = %#v", container.Env)
	}
	mounted := false
	for _, mount := range container.VolumeMounts {
		if mount.MountPath == "/workspace" || strings.Contains(mount.MountPath, "docker.sock") {
			t.Fatalf("unexpected mount %s", mount.MountPath)
		}
		if mount.MountPath == "/secrets/token" && mount.ReadOnly && mount.SubPath == "f0" {
			mounted = true
		}
	}
	if !mounted {
		t.Fatalf("file secret mount = %#v", container.VolumeMounts)
	}
	if len(spec.Volumes) == 0 || sandbox.Spec.VolumeClaimTemplates != nil {
		t.Fatal("MCP sandbox must not claim a workspace volume")
	}
	if sandbox.Labels[labelRole] != mcpRole || sandbox.Annotations[mcpAnnOwner] != "usr_owner" {
		t.Fatalf("labels = %v annotations = %v", sandbox.Labels, sandbox.Annotations)
	}
	if sandbox.Spec.Lifecycle.ShutdownTime == nil || !sandbox.Spec.Lifecycle.ShutdownTime.After(time.Now().Add(30*time.Minute)) {
		t.Fatalf("shutdown = %v, want the station TTL rather than the idle timeout", sandbox.Spec.Lifecycle.ShutdownTime)
	}
	stored, err := core.CoreV1().Secrets("meridian").Get(context.Background(), sandbox.Name+"-sec", metav1.GetOptions{})
	if err != nil || string(stored.Data["TOKEN"]) != secret || string(stored.Data["f0"]) != secret {
		t.Fatalf("secret = %v %v", stored.Data, err)
	}
	if err := proc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := agents.AgentsV1beta1().Sandboxes("meridian").Get(context.Background(), sandbox.Name, metav1.GetOptions{}); err == nil {
		t.Fatal("sandbox survived close")
	}
	if _, err := core.CoreV1().Secrets("meridian").Get(context.Background(), sandbox.Name+"-sec", metav1.GetOptions{}); err == nil {
		t.Fatal("secret survived close")
	}
}

func TestMCPRejectsUnpinnedImagesAndCleansOrphans(t *testing.T) {
	runtime, agents, core := testMCPCluster(t, 0)
	if _, err := runtime.Start(context.Background(), ports.MCPLaunch{InstanceID: "m0123456789ab", Image: "ghcr.io/example/mcp:1"}); err == nil {
		t.Fatal("unpinned image started")
	}
	proc, err := runtime.Start(context.Background(), ports.MCPLaunch{
		InstanceID: "m0123456789ab", Image: testMCPImage, Env: map[string]string{"TOKEN": "x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Leave the process running so cleanup has something to reap.
	_ = proc
	if err := runtime.CleanupOrphans(context.Background()); err != nil {
		t.Fatal(err)
	}
	listed, err := agents.AgentsV1beta1().Sandboxes("meridian").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(listed.Items) != 0 {
		t.Fatalf("orphans = %+v %v", listed.Items, err)
	}
	secrets, err := core.CoreV1().Secrets("meridian").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(secrets.Items) != 0 {
		t.Fatalf("secret orphans = %+v %v", secrets.Items, err)
	}
}

func TestMCPWarmPoolPrepullsWithoutSecrets(t *testing.T) {
	runtime, agents, _ := testMCPCluster(t, 1)
	if _, err := runtime.Start(context.Background(), ports.MCPLaunch{
		InstanceID: "m0123456789ab", Image: testMCPImage, Env: map[string]string{"TOKEN": "secret-value"},
	}); err != nil {
		t.Fatal(err)
	}
	listed, err := agents.AgentsV1beta1().Sandboxes("meridian").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(listed.Items) != 2 {
		t.Fatalf("sandboxes = %d %v", len(listed.Items), err)
	}
	var warm int
	for _, sandbox := range listed.Items {
		raw, _ := json.Marshal(sandbox)
		if strings.Contains(string(raw), "secret-value") {
			t.Fatal("warm pool copied a secret")
		}
		if sandbox.Labels[labelRole] == mcpRoleWarm {
			warm++
			container := sandbox.Spec.PodTemplate.Spec.Containers[0]
			if len(container.Command) != 0 || !container.Stdin || sandbox.Spec.PodTemplate.Spec.RestartPolicy != corev1.RestartPolicyNever || len(container.Env) != 0 {
				t.Fatalf("warm container = %#v restart %s", container, sandbox.Spec.PodTemplate.Spec.RestartPolicy)
			}
			for _, volume := range sandbox.Spec.PodTemplate.Spec.Volumes {
				if volume.Secret != nil {
					t.Fatal("warm sandbox mounted a secret")
				}
			}
		}
	}
	if warm != 1 {
		t.Fatalf("warm sandboxes = %d", warm)
	}
}

func TestMCPMissingDropsExpiredSandboxes(t *testing.T) {
	runtime, agents, _ := testMCPCluster(t, 0)
	if _, err := runtime.Start(context.Background(), ports.MCPLaunch{InstanceID: "m0123456789ab", Image: testMCPImage}); err != nil {
		t.Fatal(err)
	}
	gone, err := runtime.Missing(context.Background(), []string{"m0123456789ab"})
	if err != nil || len(gone) != 0 {
		t.Fatalf("running sandbox reported missing: %v %v", gone, err)
	}
	name := runtime.sandboxName("m0123456789ab")
	sandbox, err := agents.AgentsV1beta1().Sandboxes("meridian").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	past := metav1.NewTime(time.Now().Add(-time.Minute))
	sandbox.Spec.Lifecycle.ShutdownTime = &past
	if _, err := agents.AgentsV1beta1().Sandboxes("meridian").Update(context.Background(), sandbox, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	gone, err = runtime.Missing(context.Background(), []string{"m0123456789ab"})
	if err != nil || len(gone) != 1 || gone[0] != "m0123456789ab" {
		t.Fatalf("expired sandbox = %v %v", gone, err)
	}
	if err := agents.AgentsV1beta1().Sandboxes("meridian").Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	gone, err = runtime.Missing(context.Background(), []string{"m0123456789ab"})
	if err != nil || len(gone) != 1 {
		t.Fatalf("deleted sandbox = %v %v", gone, err)
	}
}

func TestMCPRecheckBlocksStart(t *testing.T) {
	runtime, agents, _ := testMCPCluster(t, 0)
	runtime.recheck = func(context.Context) error {
		return domain.ErrUnsupported
	}
	_, err := runtime.Start(context.Background(), ports.MCPLaunch{InstanceID: "m0123456789ab", Image: testMCPImage})
	if !strings.Contains(err.Error(), domain.ErrUnsupported.Error()) {
		t.Fatal(err)
	}
	listed, listErr := agents.AgentsV1beta1().Sandboxes("meridian").List(context.Background(), metav1.ListOptions{})
	if listErr != nil || len(listed.Items) != 0 {
		t.Fatalf("start after a failed runtime-class check created %+v", listed.Items)
	}
}

func TestProviderExposesMCPRuntime(t *testing.T) {
	agents := sandboxfake.NewSimpleClientset()
	core := kubernetesfake.NewSimpleClientset()
	provider, err := NewWithClients(testMCPConfig(0), nil, agents.AgentsV1beta1().Sandboxes("meridian"), core, core.Discovery(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if provider.MCPRuntime() == nil {
		t.Fatal("Agent Sandbox provider did not expose an MCP runtime")
	}
}

func TestResolveImagePinsTagsAndLeavesDigestsAlone(t *testing.T) {
	digest := "sha256:" + strings.Repeat("cd", 32)
	var hits int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/token" {
			_, _ = w.Write([]byte(`{"token":"registry-pull-token"}`))
			return
		}
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("Www-Authenticate", `Bearer realm="`+serverURL(r)+`/token",service="registry",scope="repository:acme/mcp:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("token body must not leak"))
			return
		}
		if r.Header.Get("Authorization") != "Bearer registry-pull-token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		_, _ = w.Write([]byte(`{"manifest":"discard me"}`))
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "https://")
	pinned, err := resolveRegistryDigest(context.Background(), server.Client(), host+"/acme/mcp:1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	want := host + "/acme/mcp@" + digest
	if pinned != want {
		t.Fatalf("pinned = %s", pinned)
	}
	if hits < 2 {
		t.Fatalf("registry calls = %d", hits)
	}
	runtime, _, _ := testMCPCluster(t, 0)
	runtime.resolve = func(context.Context, string) (string, error) {
		t.Fatal("digest lookup ran for a pinned reference")
		return "", nil
	}
	got, err := runtime.ResolveImage(context.Background(), testMCPImage, true)
	if err != nil || got != testMCPImage {
		t.Fatalf("digest = %s %v", got, err)
	}
}

func TestDockerHubResolvesThroughTheRegistryAPIHost(t *testing.T) {
	host, repo, tag, err := splitImageRef("mcp/gmail:1.2.0")
	if err != nil || host != "docker.io" || repo != "mcp/gmail" || tag != "1.2.0" {
		t.Fatalf("split = %s %s %s %v", host, repo, tag, err)
	}
	if registryAPIHost(host) != "registry-1.docker.io" {
		t.Fatal(registryAPIHost(host))
	}
	digest := "sha256:" + strings.Repeat("ab", 32)
	if pinnedName(host, repo, digest) != "mcp/gmail@"+digest {
		t.Fatalf("pinned = %s", pinnedName(host, repo, digest))
	}
}

func TestResolveImageRejectsLoopbackPrivateAndRedirects(t *testing.T) {
	dialpolicy.SetAllowLoopbackHTTP(false)
	t.Cleanup(func() { dialpolicy.SetAllowLoopbackHTTP(false) })
	var hits atomic.Int32
	var followed atomic.Bool
	digest := "sha256:" + strings.Repeat("ab", 32)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/landed" {
			followed.Store(true)
			w.Header().Set("Docker-Content-Digest", digest)
			return
		}
		http.Redirect(w, r, "/landed", http.StatusFound)
	}))
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "https://")
	runtime, _, _ := testMCPCluster(t, 0)
	if runtime.registryHTTP != nil || runtime.resolve != nil {
		t.Fatal("production runtime overrides the registry client")
	}
	if _, err := runtime.ResolveImage(context.Background(), host+"/acme/mcp:1.2.3", false); err == nil || hits.Load() != 0 {
		t.Fatalf("loopback registry err=%v hits=%d", err, hits.Load())
	}
	for _, ref := range []string{"10.1.2.3/acme/mcp:1.2.3", "169.254.169.254/acme/mcp:1.2.3", "192.168.1.1/acme/mcp:1.2.3"} {
		if _, err := runtime.ResolveImage(context.Background(), ref, false); err == nil {
			t.Fatalf("private registry %s resolved", ref)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("a blocked registry was contacted")
	}
	// The redirect check has to reach the local server. Trust only its
	// certificate, and keep the production dial policy's redirect refusal.
	dialpolicy.SetAllowLoopbackHTTP(true)
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	client := dialpolicy.PublicClient()
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	runtime.registryHTTP = client
	if _, err := runtime.ResolveImage(context.Background(), host+"/acme/mcp:1.2.3", false); err == nil || followed.Load() || hits.Load() == 0 {
		t.Fatalf("redirect err=%v followed=%t hits=%d", err, followed.Load(), hits.Load())
	}
}

func serverURL(r *http.Request) string {
	return "https://" + r.Host
}

func TestHelmMCPRBACAndEgressAreScoped(t *testing.T) {
	rbac := readRepoFile(t, "deploy/helm/meridian/templates/rbac.yaml")
	policy := readRepoFile(t, "deploy/helm/meridian/templates/networkpolicy.yaml")
	values := readRepoFile(t, "deploy/helm/meridian/values.yaml")
	deploy := readRepoFile(t, "deploy/helm/meridian/templates/deployment.yaml")
	for _, verb := range []string{`"list"`, `"get"`, `"create"`} {
		if !strings.Contains(rbac, verb) {
			t.Fatalf("rbac missing %s", verb)
		}
	}
	if !strings.Contains(rbac, `pods/attach`) || !strings.Contains(rbac, `resourceNames:`) {
		t.Fatal("rbac lost the narrow runtimeclass grant or the attach verb")
	}
	if !strings.Contains(policy, "meridian.orloj.io/role: mcp") || !strings.Contains(policy, "meridian.orloj.io/role: mcp-warm") || !strings.Contains(policy, "mcpEgressCIDRs") {
		t.Fatal("network policy does not select MCP pods and standby pods")
	}
	if !strings.Contains(values, "mcpWarmPool: 0") || !strings.Contains(values, "mcpEgressCIDRs: []") {
		t.Fatal("warm pool or MCP egress is not off by default")
	}
	if !strings.Contains(deploy, "--mcp-warm-pool=") {
		t.Fatal("deployment does not pass the warm pool flag")
	}
}
