package agentsandbox

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/provider/contract"
	"github.com/coder/websocket"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	snapshotfake "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	fakediscovery "k8s.io/client-go/discovery/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxfake "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
)

type staticSession struct {
	url    string
	closed bool
}

func (s *staticSession) URL() string { return s.url }
func (s *staticSession) Close() error {
	s.closed = true
	return nil
}

type recordingForwarder struct {
	url      string
	sessions []*staticSession
}

func (f *recordingForwarder) Forward(context.Context, string, string, uint16) (ForwardSession, error) {
	session := &staticSession{url: f.url}
	f.sessions = append(f.sessions, session)
	return session, nil
}

func runtimeServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(runtimeHandler())
}

// podTLSRuntime serves runtimeHandler the way capsuled's pod listener does
// (ADR 0065): the client's server name selects that Capsule's TLS Secret in
// the fake cluster, and only that Secret's client certificate is accepted.
func podTLSRuntime(t *testing.T, core *kubernetesfake.Clientset, namespace string) string {
	t.Helper()
	server := httptest.NewUnstartedServer(runtimeHandler())
	server.TLS = &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			name, ok := strings.CutSuffix(hello.ServerName, capsuleproto.PodTLSServerNameSuffix)
			if !ok {
				return nil, errors.New("unexpected server name")
			}
			secret, err := core.CoreV1().Secrets(namespace).Get(
				context.Background(), podTLSSecretName(name), metav1.GetOptions{},
			)
			if err != nil {
				return nil, err
			}
			return capsuleproto.ServerTLSConfig(
				secret.Data[capsuleproto.PodTLSServerCert], secret.Data[capsuleproto.PodTLSServerKey],
				secret.Data[capsuleproto.PodTLSClientCert],
			)
		},
	}
	server.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){}
	server.StartTLS()
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "https://")
}

// usePodTLSRuntime points the provider's pod transport at podTLSRuntime and
// checks it is asked for the pod's own IP.
func usePodTLSRuntime(t *testing.T, provider *Provider, core *kubernetesfake.Clientset) *[]string {
	t.Helper()
	address := podTLSRuntime(t, core, provider.config.Namespace)
	var dialed []string
	provider.podAddress = func(pod *corev1.Pod) (string, error) {
		real, err := defaultPodAddress(pod)
		if err != nil {
			return "", err
		}
		dialed = append(dialed, real)
		return address, nil
	}
	return &dialed
}

func runtimeHandler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Meridian-Protocol-Version", "meridian.capsule.v1")
		switch request.URL.Path {
		case "/v1/prepare":
			_ = json.NewEncoder(writer).Encode(map[string]string{"status": "ready"})
		case "/v1/status":
			_ = json.NewEncoder(writer).Encode(map[string]string{
				"version": "meridian.capsule.v1", "preparation": "ready",
			})
		case "/v1/git/status":
			_ = json.NewEncoder(writer).Encode(map[string]any{"content": "clean", "truncated": false})
		case "/v1/git/diff":
			_, _ = writer.Write([]byte("{"))
		case "/v1/runs/native/events":
			query := request.URL.Query()
			switch {
			case query.Get("summary") != "1":
				http.Error(writer, "expected summary", http.StatusBadRequest)
			case query.Get("after") == "0":
				_, _ = writer.Write([]byte(`{"events":[{"sequence":1,"type":"output"}],"nextCursor":1,"more":true}`))
			case query.Get("after") == "1":
				_, _ = writer.Write([]byte(`{"events":[{"sequence":2,"type":"run.succeeded"}],"nextCursor":2}`))
			default:
				http.Error(writer, "invalid cursor", http.StatusBadRequest)
			}
		case "/v1/workspace/capture":
			writer.Header().Set(
				"Meridian-Git-Branch",
				base64.RawURLEncoding.EncodeToString([]byte("feature/portable-moments")),
			)
			writer.Header().Set(
				"Meridian-Git-Head",
				base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef")),
			)
			writer.Header().Set(
				"Meridian-Git-Dirty",
				base64.RawURLEncoding.EncodeToString([]byte("M runtime.go")),
			)
			writer.Header().Set("Content-Type", "application/x-tar")
			_, _ = writer.Write([]byte("workspace-archive"))
		case "/v1/workspace/restore":
			body, _ := io.ReadAll(request.Body)
			if request.Header.Get("Content-Type") != "application/x-tar" ||
				request.Header.Get("Meridian-Archive-SHA256") != "restore-digest" ||
				!bytes.Equal(body, []byte("restore-archive")) {
				http.Error(writer, "invalid restore request", http.StatusBadRequest)
				return
			}
			writer.WriteHeader(http.StatusNoContent)
		case "/v1/previews":
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"items": []map[string]any{{"port": 3000}},
			})
		case "/v1/previews/3000/health":
			writer.Header().Set("X-Preview", "forwarded")
			writer.WriteHeader(http.StatusCreated)
			_, _ = writer.Write([]byte("preview-ok"))
		case "/v1/previews/3000/socket":
			connection, err := websocket.Accept(writer, request, &websocket.AcceptOptions{
				Subprotocols: []string{"preview.v1"},
			})
			if err != nil {
				return
			}
			defer connection.CloseNow()
			messageType, value, err := connection.Read(request.Context())
			if err == nil {
				_ = connection.Write(
					request.Context(), messageType, append([]byte("echo:"), value...),
				)
			}
		case "/v1/github/token":
			// The replies capsuled sends for a Station token refresh.
			var body struct {
				Token string `json:"token"`
			}
			_ = json.NewDecoder(request.Body).Decode(&body)
			if body.Token == "ghs_absenttokenvalue" {
				writer.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(writer).Encode(map[string]any{"error": map[string]string{"code": "github_token_absent"}})
				return
			}
			_ = json.NewEncoder(writer).Encode(map[string]bool{"ok": true})
		case "/v1/structured/sessions":
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"runId": "structured-run", "state": "Running",
				"startedAt": time.Now().UTC(), "pty": false, "cursor": 0,
				"protocol": adapterproto.Version, "restartCount": 0,
			})
		case "/v1/structured/sessions/structured-run":
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"runId": "structured-run", "state": "Running",
				"startedAt": time.Now().UTC(), "pty": false, "cursor": 1,
				"protocol": adapterproto.Version, "restartCount": 0,
			})
		case "/v1/structured/sessions/structured-run/frames":
			writer.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(writer).Encode(map[string]string{"status": "accepted"})
		case "/v1/structured/sessions/structured-run/events":
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"events": []map[string]any{{
					"sequence": 1,
					"frame": map[string]any{
						"protocol": adapterproto.Version, "type": "status",
						"status": "running", "cursor": 1,
					},
				}},
				"nextCursor": 1,
			})
		case "/v1/structured/sessions/structured-run/cancel":
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"runId": "structured-run", "state": "Cancelled",
				"startedAt": time.Now().UTC(), "pty": false, "cursor": 1,
				"protocol": adapterproto.Version, "restartCount": 0,
			})
		default:
			http.NotFound(writer, request)
		}
	})
}

func testProvider(t *testing.T) (*Provider, *sandboxfake.Clientset, *kubernetesfake.Clientset) {
	t.Helper()
	return testProviderWith(t, func(*Config) {})
}

func testProviderWith(
	t *testing.T,
	configure func(*Config),
) (*Provider, *sandboxfake.Clientset, *kubernetesfake.Clientset) {
	t.Helper()
	server := runtimeServer(t)
	t.Cleanup(server.Close)
	agents := sandboxfake.NewSimpleClientset()
	core := kubernetesfake.NewSimpleClientset()
	namespace := "test"

	agents.PrependReactor("create", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		create := action.(ktesting.CreateAction)
		sandbox := create.GetObject().(*sandboxv1beta1.Sandbox).DeepCopy()
		sandbox.UID = types.UID("sandbox-uid-" + sandbox.Name)
		sandbox.ResourceVersion = "1"
		setReady(sandbox)
		if err := agents.Tracker().Create(
			sandboxv1beta1.GroupVersion.WithResource("sandboxes"), sandbox, namespace,
		); err != nil {
			return true, nil, err
		}
		controller := true
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: sandbox.Name + "-pod", Namespace: namespace,
				Labels: map[string]string{
					labelOwned: "meridian", labelRole: "pod",
					labelCapsuleHash: sandbox.Labels[labelCapsuleHash],
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox",
					Name: sandbox.Name, UID: sandbox.UID, Controller: &controller,
				}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning, PodIP: "10.42.0.7",
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: "capsule", ImageID: "containerd://sha256:" + strings.Repeat("a", 64),
				}},
			},
		}
		if _, err := core.CoreV1().Pods(namespace).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
			return true, nil, err
		}
		return true, sandbox, nil
	})
	agents.PrependReactor("update", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		update := action.(ktesting.UpdateAction)
		sandbox := update.GetObject().(*sandboxv1beta1.Sandbox).DeepCopy()
		sandbox.ResourceVersion = "2"
		if sandbox.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended {
			sandbox.Status.Conditions = []metav1.Condition{{
				Type:   string(sandboxv1beta1.SandboxConditionSuspended),
				Status: metav1.ConditionTrue, Reason: sandboxv1beta1.SandboxReasonSuspendedPodTerminated,
			}}
		} else {
			setReady(sandbox)
		}
		if err := agents.Tracker().Update(
			sandboxv1beta1.GroupVersion.WithResource("sandboxes"), sandbox, namespace,
		); err != nil {
			return true, nil, err
		}
		return true, sandbox, nil
	})
	discovery := core.Discovery().(*fakediscovery.FakeDiscovery)
	discovery.Resources = []*metav1.APIResourceList{
		{
			GroupVersion: sandboxv1beta1.GroupVersion.String(),
			APIResources: []metav1.APIResource{{Name: "sandboxes", Namespaced: true, Kind: "Sandbox"}},
		},
	}
	forwarder := &recordingForwarder{url: server.URL}
	config := Config{
		Namespace: namespace, Image: "example.invalid/meridian@sha256:" + strings.Repeat("b", 64),
		StorageClass: "workspace", OperationTimeout: 2 * time.Second,
	}
	configure(&config)
	provider, err := NewWithClients(config, nil, agents.AgentsV1beta1().Sandboxes(namespace), core, discovery, nil, forwarder)
	if err != nil {
		t.Fatal(err)
	}
	return provider, agents, core
}

func setReady(sandbox *sandboxv1beta1.Sandbox) {
	sandbox.Status.Conditions = []metav1.Condition{{
		Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionTrue,
		Reason: sandboxv1beta1.SandboxReasonDependenciesReady,
	}}
}

func TestProviderContract(t *testing.T) {
	contract.Test(t, func() ports.CapsuleProvider {
		provider, _, _ := testProvider(t)
		return provider
	})
}

func TestOwnedAdoptionAndForeignRefusal(t *testing.T) {
	provider, agents, _ := testProvider(t)
	request := ports.CreateCapsuleRequest{CapsuleID: "capsule-one"}
	first, err := provider.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	second, err := provider.Create(context.Background(), request)
	if err != nil || first.ID != second.ID {
		t.Fatalf("adoption = %#v, %v", second, err)
	}
	foreign := provider.sandbox("foreign", provider.resourceName("capsule-two"), provider.config.Image)
	foreign.Labels[labelOwned] = "someone-else"
	foreign.UID = "foreign"
	setReady(foreign)
	if err := agents.Tracker().Create(
		sandboxv1beta1.GroupVersion.WithResource("sandboxes"), foreign, provider.config.Namespace,
	); err != nil {
		t.Fatal(err)
	}
	_, err = provider.Create(context.Background(), ports.CreateCapsuleRequest{CapsuleID: "capsule-two"})
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("foreign adoption error = %v", err)
	}
}

func TestRestartRecoveryAndResourceVersionConflict(t *testing.T) {
	provider, agents, core := testProvider(t)
	request := ports.CreateCapsuleRequest{CapsuleID: "capsule-restart"}
	resource, err := provider.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := NewWithClients(
		provider.config, nil, agents.AgentsV1beta1().Sandboxes(provider.config.Namespace),
		core, core.Discovery(), nil, provider.forwarder,
	)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := restarted.Get(context.Background(), resource.ID)
	if err != nil || recovered.State != ports.ProviderReady {
		t.Fatalf("restart recovery = %#v, %v", recovered, err)
	}
	conflicts := 1
	agents.PrependReactor("update", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		if conflicts == 0 {
			return false, nil, nil
		}
		conflicts--
		return true, nil, apierrors.NewConflict(
			sandboxv1beta1.GroupVersion.WithResource("sandboxes").GroupResource(),
			resource.ID, errors.New("injected resource version conflict"),
		)
	})
	paused, err := restarted.Pause(context.Background(), resource.ID)
	if err != nil || paused.State != ports.ProviderPaused || conflicts != 0 {
		t.Fatalf("conflict retry pause = %#v, %v, conflicts=%d", paused, err, conflicts)
	}
	transientGets := 1
	agents.PrependReactor("get", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		if transientGets == 0 {
			return false, nil, nil
		}
		transientGets--
		return true, nil, apierrors.NewServiceUnavailable("injected reconnect")
	})
	resumed, err := restarted.Resume(context.Background(), resource.ID)
	if err != nil || resumed.State != ports.ProviderReady || transientGets != 0 {
		t.Fatalf("transient reconnect resume = %#v, %v, gets=%d", resumed, err, transientGets)
	}
}

func TestCreateCancellationIsBoundedAndRecoverable(t *testing.T) {
	provider, agents, _ := testProvider(t)
	agents.PrependReactor("create", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		create := action.(ktesting.CreateAction)
		sandbox := create.GetObject().(*sandboxv1beta1.Sandbox).DeepCopy()
		sandbox.UID = "cancelled-create"
		sandbox.ResourceVersion = "1"
		sandbox.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionFalse,
			Reason: sandboxv1beta1.SandboxReasonDependenciesNotReady,
		}}
		if err := agents.Tracker().Create(
			sandboxv1beta1.GroupVersion.WithResource("sandboxes"),
			sandbox,
			provider.config.Namespace,
		); err != nil {
			return true, nil, err
		}
		return true, sandbox, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := ports.CreateCapsuleRequest{CapsuleID: "capsule-cancelled"}
	if _, err := provider.Create(ctx, request); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Create error = %v", err)
	}
	resource, err := provider.Get(context.Background(), provider.resourceName(request.CapsuleID))
	if err != nil || resource.State != ports.ProviderPreparing {
		t.Fatalf("recoverable partial create = %#v, %v", resource, err)
	}
}

func TestTokenSecretOwnershipAndCleanup(t *testing.T) {
	provider, _, core := testProvider(t)
	resource, err := provider.Create(context.Background(), ports.CreateCapsuleRequest{CapsuleID: "capsule-one"})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := core.CoreV1().Secrets(provider.config.Namespace).Get(
		context.Background(), resource.ID+"-token", metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if secret.StringData != nil || len(secret.Data["token"]) < 32 || !*secret.Immutable {
		t.Fatalf("unsafe token Secret: %#v", secret)
	}
	for key, value := range secret.Labels {
		if strings.Contains(strings.ToLower(key+value), "token=") {
			t.Fatalf("token leaked into labels: %q=%q", key, value)
		}
	}
	if err := provider.Delete(context.Background(), resource.ID); err != nil {
		t.Fatal(err)
	}
	if len(secret.OwnerReferences) != 1 || secret.OwnerReferences[0].Kind != "Sandbox" {
		t.Fatalf("Secret owner references = %#v", secret.OwnerReferences)
	}
	if _, err := core.CoreV1().Secrets(provider.config.Namespace).Get(
		context.Background(), resource.ID+"-token", metav1.GetOptions{},
	); !apierrors.IsNotFound(err) {
		t.Fatalf("token Secret survived deletion: %v", err)
	}
}

func TestReadinessFailureAndUnsupportedSnapshots(t *testing.T) {
	provider, agents, _ := testProvider(t)
	sandbox := provider.sandbox("capsule-one", provider.resourceName("capsule-one"), provider.config.Image)
	sandbox.UID = "uid"
	sandbox.Status.Conditions = []metav1.Condition{{
		Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionFalse,
		Reason: sandboxv1beta1.SandboxReasonPodFailed, Message: "container exited",
	}}
	if err := agents.Tracker().Create(
		sandboxv1beta1.GroupVersion.WithResource("sandboxes"), sandbox, provider.config.Namespace,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Get(context.Background(), sandbox.Name); err == nil {
		t.Fatal("failed readiness was accepted")
	}
	capabilities, err := provider.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !capabilities.Snapshot || !capabilities.Clone || !capabilities.Preview ||
		!capabilities.Browse || !capabilities.Delivery {
		t.Fatalf("portable runtime capabilities not advertised: %#v", capabilities)
	}
	if !capabilities.Structured {
		t.Fatalf("configured private transport did not advertise structured support: %#v", capabilities)
	}
	if capabilities.Isolation != domain.IsolationContainer {
		t.Fatalf("Agent Sandbox isolation class = %q, want container with no isolation class declared", capabilities.Isolation)
	}
	ready, err := provider.Create(context.Background(), ports.CreateCapsuleRequest{
		CapsuleID: "capsule-ready",
	})
	if err != nil {
		t.Fatal(err)
	}
	provider.forwarder = nil
	withoutTransport, err := provider.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if withoutTransport.Structured || withoutTransport.Run || withoutTransport.Attach ||
		withoutTransport.Git || withoutTransport.Snapshot || withoutTransport.Clone ||
		withoutTransport.Preview || withoutTransport.Browse || withoutTransport.Delivery {
		t.Fatalf("runtime capabilities advertised without port-forward transport: %#v", withoutTransport)
	}
	if _, err := provider.CaptureWorkspace(
		context.Background(), ready.ID,
	); !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("snapshot error = %v", err)
	}
}

func TestStaleConditionsDoNotCompleteLifecycle(t *testing.T) {
	provider, _, _ := testProvider(t)
	sandbox := provider.sandbox("capsule-stale", provider.resourceName("capsule-stale"), provider.config.Image)
	sandbox.UID = "stale-uid"
	sandbox.Generation = 2
	sandbox.Status.Conditions = []metav1.Condition{{
		Type:               string(sandboxv1beta1.SandboxConditionReady),
		Status:             metav1.ConditionTrue,
		Reason:             sandboxv1beta1.SandboxReasonDependenciesReady,
		ObservedGeneration: 1,
	}}
	resource, err := provider.resource(context.Background(), sandbox)
	if err != nil || resource.State != ports.ProviderPreparing {
		t.Fatalf("stale Ready condition = %#v, %v", resource, err)
	}
	sandbox.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	sandbox.Status.Conditions = []metav1.Condition{{
		Type:               string(sandboxv1beta1.SandboxConditionSuspended),
		Status:             metav1.ConditionTrue,
		Reason:             sandboxv1beta1.SandboxReasonSuspendedPodTerminated,
		ObservedGeneration: 1,
	}}
	resource, err = provider.resource(context.Background(), sandbox)
	if err != nil || resource.State != ports.ProviderPreparing {
		t.Fatalf("stale Suspended condition = %#v, %v", resource, err)
	}
}

func TestSnapshotPrerequisiteDiscoveryDoesNotOverclaimMomentSupport(t *testing.T) {
	provider, _, core := testProvider(t)
	if _, err := core.StorageV1().StorageClasses().Create(context.Background(), &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: provider.config.StorageClass},
		Provisioner: "csi.example.invalid",
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	snapshots := snapshotfake.NewSimpleClientset(&snapshotv1.VolumeSnapshotClass{
		ObjectMeta:     metav1.ObjectMeta{Name: "matching"},
		Driver:         "csi.example.invalid",
		DeletionPolicy: snapshotv1.VolumeSnapshotContentDelete,
	})
	discovery := core.Discovery().(*fakediscovery.FakeDiscovery)
	discovery.Resources = append(discovery.Resources, &metav1.APIResourceList{
		GroupVersion: "snapshot.storage.k8s.io/v1",
		APIResources: []metav1.APIResource{{Name: "volumesnapshots", Namespaced: true}},
	})
	provider.snapshots = snapshots
	support := provider.SnapshotSupport(context.Background())
	if !support.VolumeSnapshotAPI || !support.StorageClass || !support.VolumeSnapshotClass {
		t.Fatalf("CSI prerequisites not discovered: %#v", support)
	}
	if support.ApplicationCompatible {
		t.Fatal("CSI prerequisites incorrectly made Moment v1 compatible")
	}
}

func TestSandboxBlueprintUsesControllerPVCAndLoopbackHealthcheck(t *testing.T) {
	provider, _, _ := testProvider(t)
	sandbox := provider.sandbox("capsule-blueprint", provider.resourceName("capsule-blueprint"), provider.config.Image)
	spec := sandbox.Spec.PodTemplate.Spec
	if sandbox.Spec.Service == nil || *sandbox.Spec.Service {
		t.Fatal("Sandbox unexpectedly requests a Service")
	}
	if len(spec.Containers) != 1 {
		t.Fatalf("containers = %#v", spec.Containers)
	}
	container := spec.Containers[0]
	if container.ReadinessProbe == nil || container.ReadinessProbe.Exec == nil {
		t.Fatalf("readiness probe is not loopback exec: %#v", container.ReadinessProbe)
	}
	wantProbe := []string{"/usr/local/bin/capsuled", "healthcheck"}
	if strings.Join(container.ReadinessProbe.Exec.Command, "\x00") != strings.Join(wantProbe, "\x00") {
		t.Fatalf("readiness command = %#v", container.ReadinessProbe.Exec.Command)
	}
	for _, volume := range spec.Volumes {
		if volume.Name == "workspace" || volume.Name == "home" {
			t.Fatalf("Pod template duplicates PVC volume %q injected by Agent Sandbox", volume.Name)
		}
	}
	if len(sandbox.Spec.VolumeClaimTemplates) != 2 ||
		sandbox.Spec.VolumeClaimTemplates[0].Name != "workspace" ||
		sandbox.Spec.VolumeClaimTemplates[1].Name != "home" {
		t.Fatalf("claim templates = %#v", sandbox.Spec.VolumeClaimTemplates)
	}
	hasSessionMount := false
	for _, m := range container.VolumeMounts {
		if m.Name == "session" && m.MountPath == "/run/meridian-session" {
			hasSessionMount = true
		}
		if m.MountPath == "/run/meridian" {
			t.Fatal("session mount must not alias /var/run/meridian/token via /run/meridian")
		}
	}
	if !hasSessionMount {
		t.Fatalf("missing /run/meridian-session mount: %#v", container.VolumeMounts)
	}
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken {
		t.Fatal("Capsule Pod receives a Kubernetes service-account token")
	}
}

func TestRuntimeTransportClosesOnSuccessAndProtocolFailure(t *testing.T) {
	provider, _, _ := testProvider(t)
	resource, err := provider.Create(context.Background(), ports.CreateCapsuleRequest{CapsuleID: "capsule-runtime"})
	if err != nil {
		t.Fatal(err)
	}
	forwarder := provider.forwarder.(*recordingForwarder)
	if len(forwarder.sessions) != 1 || !forwarder.sessions[0].closed {
		t.Fatalf("Create transport was not closed: %#v", forwarder.sessions)
	}
	if result, err := provider.GitStatus(context.Background(), resource.ID); err != nil || result.Content != "clean" {
		t.Fatalf("GitStatus = %#v, %v", result, err)
	}
	if len(forwarder.sessions) != 2 || !forwarder.sessions[1].closed {
		t.Fatalf("successful runtime transport was not closed: %#v", forwarder.sessions)
	}
	if _, err := provider.GitDiff(context.Background(), resource.ID); err == nil {
		t.Fatal("malformed protocol response was accepted")
	}
	if len(forwarder.sessions) != 3 || !forwarder.sessions[2].closed {
		t.Fatalf("failed runtime transport was not closed: %#v", forwarder.sessions)
	}
	events, err := provider.RunEvents(t.Context(), resource.ID, "native", 0)
	if err != nil || events.Gap || events.NextCursor != 2 || len(events.Items) != 2 ||
		events.Items[0].Sequence != 1 || events.Items[1].Type != "run.succeeded" {
		t.Fatalf("native events = %#v, %v", events, err)
	}
	if len(forwarder.sessions) != 4 || !forwarder.sessions[3].closed {
		t.Fatalf("expected a single closed session across pages: %#v", forwarder.sessions)
	}
}

func TestStructuredRuntimeTransportPreservesTypedFrames(t *testing.T) {
	provider, _, _ := testProvider(t)
	resource, err := provider.Create(context.Background(), ports.CreateCapsuleRequest{CapsuleID: "capsule-structured"})
	if err != nil {
		t.Fatal(err)
	}
	frame := adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindStart,
		ID: "start-1", SessionID: "session-1",
	}
	run, err := provider.StartStructured(context.Background(), ports.RuntimeStructuredStartRequest{
		ResourceID: resource.ID, RunID: "structured-run", Harness: "structured", Frame: frame,
	})
	if err != nil || !run.Structured || run.PTY {
		t.Fatalf("structured start = %#v, %v", run, err)
	}
	if err := provider.SendStructured(context.Background(), ports.RuntimeStructuredSendRequest{
		ResourceID: resource.ID, RunID: "structured-run", Frame: adapterproto.Frame{
			Protocol: adapterproto.Version, Type: adapterproto.KindUserMessage,
			ID: "message-1", SessionID: "session-1",
			Role: adapterproto.RoleUser, Content: "content",
		},
	}); err != nil {
		t.Fatal(err)
	}
	events, err := provider.StructuredEvents(context.Background(), resource.ID, "structured-run", 0)
	if err != nil || len(events.Items) != 1 ||
		events.Items[0].Frame.Status != adapterproto.StatusRunning {
		t.Fatalf("structured events = %#v, %v", events, err)
	}
	for _, session := range provider.forwarder.(*recordingForwarder).sessions {
		if !session.closed {
			t.Fatal("structured port-forward session leaked")
		}
	}
}

func TestPortableMomentUsesCapsuledAndOwnsCaptureTunnel(t *testing.T) {
	provider, _, _ := testProvider(t)
	resource, err := provider.Create(context.Background(), ports.CreateCapsuleRequest{
		CapsuleID: "capsule-portable-moment",
	})
	if err != nil {
		t.Fatal(err)
	}
	forwarder := provider.forwarder.(*recordingForwarder)
	capture, err := provider.CaptureWorkspace(context.Background(), resource.ID)
	if err != nil {
		t.Fatal(err)
	}
	captureSession := forwarder.sessions[len(forwarder.sessions)-1]
	if captureSession.closed {
		t.Fatal("capture port-forward closed before archive consumption")
	}
	if capture.Metadata.ImageDigest != "containerd://sha256:"+strings.Repeat("a", 64) ||
		capture.Metadata.GitBranch != "feature/portable-moments" ||
		capture.Metadata.GitHEAD != "0123456789abcdef" ||
		capture.Metadata.GitDirtySummary != "M runtime.go" {
		t.Fatalf("capture metadata = %#v", capture.Metadata)
	}
	archive, err := io.ReadAll(capture.Archive)
	if err != nil || string(archive) != "workspace-archive" {
		t.Fatalf("capture archive = %q, %v", archive, err)
	}
	if captureSession.closed {
		t.Fatal("capture port-forward closed before archive close")
	}
	if err := capture.Archive.Close(); err != nil {
		t.Fatal(err)
	}
	if !captureSession.closed {
		t.Fatal("capture archive close did not close port-forward")
	}

	beforeRestore := len(forwarder.sessions)
	if err := provider.RestoreWorkspace(
		context.Background(), resource.ID, "restore-digest",
		int64(len("restore-archive")), strings.NewReader("restore-archive"),
	); err != nil {
		t.Fatal(err)
	}
	if len(forwarder.sessions) != beforeRestore+1 ||
		!forwarder.sessions[len(forwarder.sessions)-1].closed {
		t.Fatal("restore port-forward was not closed")
	}
	beforeInvalid := len(forwarder.sessions)
	if err := provider.RestoreWorkspace(
		context.Background(), resource.ID, "restore-digest", -1, strings.NewReader(""),
	); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("negative restore size error = %v", err)
	}
	if len(forwarder.sessions) != beforeInvalid {
		t.Fatal("invalid restore unexpectedly opened a port-forward")
	}
}

func TestPreviewRuntimeUsesCapsuledAndOwnsAttachTunnel(t *testing.T) {
	provider, _, _ := testProvider(t)
	resource, err := provider.Create(context.Background(), ports.CreateCapsuleRequest{
		CapsuleID: "capsule-preview",
	})
	if err != nil {
		t.Fatal(err)
	}
	forwarder := provider.forwarder.(*recordingForwarder)
	discovered, err := provider.DiscoverPreviewPorts(context.Background(), resource.ID)
	if err != nil || len(discovered) != 1 || discovered[0].Port != 3000 {
		t.Fatalf("discovered previews = %#v, %v", discovered, err)
	}
	if !forwarder.sessions[len(forwarder.sessions)-1].closed {
		t.Fatal("preview discovery port-forward was not closed")
	}
	request, _ := http.NewRequest(http.MethodGet, "http://preview.invalid/health", nil)
	response, err := provider.ForwardPreviewHTTP(
		context.Background(), resource.ID, 3000, request,
	)
	if err != nil || response.StatusCode != http.StatusCreated ||
		response.Header.Get("X-Preview") != "forwarded" ||
		string(response.Body) != "preview-ok" {
		t.Fatalf("preview HTTP response = %#v, %v", response, err)
	}
	if !forwarder.sessions[len(forwarder.sessions)-1].closed {
		t.Fatal("preview HTTP port-forward was not closed")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	attached, subprotocol, err := provider.AttachPreview(
		ctx, resource.ID, 3000, "/socket",
		http.Header{"Sec-Websocket-Protocol": []string{"preview.v1"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	attachSession := forwarder.sessions[len(forwarder.sessions)-1]
	if attachSession.closed {
		t.Fatal("preview attach port-forward closed while duplex stream is active")
	}
	if subprotocol != "preview.v1" {
		t.Fatalf("preview subprotocol = %q", subprotocol)
	}
	if err := attached.Write(ctx, false, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	binary, value, err := attached.Read(ctx)
	if err != nil || binary || string(value) != "echo:hello" {
		t.Fatalf("preview echo = binary:%t %q, %v", binary, value, err)
	}
	_ = attached.Close()
	if !attachSession.closed {
		t.Fatal("preview attachment close did not close port-forward")
	}

	beforeFailure := len(forwarder.sessions)
	if _, _, err := provider.AttachPreview(
		context.Background(), resource.ID, 3001, "/socket", nil,
	); err == nil {
		t.Fatal("missing preview endpoint unexpectedly attached")
	}
	if len(forwarder.sessions) != beforeFailure+1 ||
		!forwarder.sessions[len(forwarder.sessions)-1].closed {
		t.Fatal("failed preview attach leaked its port-forward")
	}
}

func TestSandboxStartupPhasesAndPullFailure(t *testing.T) {
	secret := "registry-token-SECRET"
	phase, failure := sandboxStartupPhase(corev1.ContainerStatus{
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "Pulling"}},
	})
	if phase != domain.PhasePullingImage || failure != nil {
		t.Fatalf("pulling = %s %#v", phase, failure)
	}
	phase, failure = sandboxStartupPhase(corev1.ContainerStatus{
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	})
	if phase != domain.PhaseStartingHarness || failure != nil {
		t.Fatalf("running = %s %#v", phase, failure)
	}
	_, failure = sandboxStartupPhase(corev1.ContainerStatus{
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
			Reason: "ImagePullBackOff", Message: "unauthorized: authentication required " + secret,
		}},
	})
	if failure == nil || failure.Code != domain.PullAuthRequired || strings.Contains(failure.Error(), secret) {
		t.Fatalf("backoff = %#v", failure)
	}

	provider, agents, core := testProvider(t)
	namespace := "test"
	agents.PrependReactor("create", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		create := action.(ktesting.CreateAction)
		sandbox := create.GetObject().(*sandboxv1beta1.Sandbox).DeepCopy()
		sandbox.UID = "pull-uid"
		sandbox.ResourceVersion = "1"
		if err := agents.Tracker().Create(
			sandboxv1beta1.GroupVersion.WithResource("sandboxes"), sandbox, namespace,
		); err != nil {
			return true, nil, err
		}
		controller := true
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: sandbox.Name + "-pod", Namespace: namespace,
				Labels: sandbox.Spec.PodTemplate.ObjectMeta.Labels,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox",
					Name: sandbox.Name, UID: sandbox.UID, Controller: &controller,
				}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: "capsule",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
						Reason:  "ErrImagePull",
						Message: "manifest unknown: " + secret,
					}},
				}},
			},
		}
		if _, err := core.CoreV1().Pods(namespace).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
			return true, nil, err
		}
		return true, sandbox, nil
	})
	var sawPull bool
	_, err := provider.Create(context.Background(), ports.CreateCapsuleRequest{
		CapsuleID: "capsule-pull",
		ReportStartup: func(report ports.StartupReport) {
			if report.Phase == domain.PhasePullingImage {
				sawPull = true
				for _, phase := range report.Phases {
					if phase != domain.PhasePullingImage && phase != domain.PhaseCreatingCapsule &&
						phase != domain.PhaseStartingHarness && phase != domain.PhaseConnecting {
						t.Errorf("unexpected phase %q", phase)
					}
				}
			}
		},
	})
	var pull *domain.StartupFailure
	if !errors.As(err, &pull) || pull.Code != domain.PullImageNotFound || !sawPull {
		t.Fatalf("create = %v sawPull=%v", err, sawPull)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("create error retained registry text: %s", err.Error())
	}
}

func TestConfigValidation(t *testing.T) {
	for _, config := range []Config{
		{InCluster: true, Kubeconfig: "config"},
		{TTL: time.Second},
		{TTL: 10 * time.Minute, OperationTimeout: time.Minute, SetupTimeout: 9 * time.Minute},
		{MemoryLimit: "invalid"},
		{Template: "template"},
	} {
		if _, err := config.withDefaults(); err == nil {
			t.Fatalf("configuration accepted: %#v", config)
		}
	}
}

func TestNotReadyRunningSandboxReportsStoppedRuntime(t *testing.T) {
	ctx := context.Background()
	provider, agents, _ := testProvider(t)
	resource, err := provider.Create(ctx, ports.CreateCapsuleRequest{CapsuleID: "capsule-pod-restart"})
	if err != nil {
		t.Fatal(err)
	}
	sandbox, err := agents.AgentsV1beta1().Sandboxes(provider.config.Namespace).Get(ctx, resource.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The Pod restarted: the Sandbox still runs but is not ready.
	sandbox.Status.Conditions = []metav1.Condition{{
		Type:               string(sandboxv1beta1.SandboxConditionReady),
		Status:             metav1.ConditionFalse,
		Reason:             sandboxv1beta1.SandboxReasonDependenciesNotReady,
		ObservedGeneration: sandbox.Generation,
	}}
	if err := agents.Tracker().Update(
		sandboxv1beta1.SchemeGroupVersion.WithResource("sandboxes"), sandbox, provider.config.Namespace,
	); err != nil {
		t.Fatal(err)
	}
	if got, err := provider.Get(ctx, resource.ID); err != nil || got.State != ports.ProviderPreparing {
		t.Fatalf("restarting Sandbox = %#v, %v", got, err)
	}
	if _, err := provider.GitStatus(ctx, resource.ID); !errors.Is(err, domain.ErrRuntimeStopped) {
		t.Fatalf("runtime call on a restarting Sandbox = %v", err)
	}
}

func TestConfigStartTimeout(t *testing.T) {
	resolved, err := Config{}.withDefaults()
	if err != nil {
		t.Fatal(err)
	}
	if resolved.StartTimeout != 10*time.Minute {
		t.Fatalf("default start timeout = %s", resolved.StartTimeout)
	}
	for _, config := range []Config{
		{StartTimeout: -time.Minute},
		{TTL: 10 * time.Minute, OperationTimeout: time.Minute, StartTimeout: time.Minute, SetupTimeout: 9 * time.Minute},
	} {
		if _, err := config.withDefaults(); err == nil {
			t.Fatalf("configuration accepted: %#v", config)
		}
	}
	resolved, err = Config{
		TTL: time.Hour, OperationTimeout: time.Minute,
		StartTimeout: 5 * time.Minute, SetupTimeout: time.Minute,
	}.withDefaults()
	if err != nil {
		t.Fatal(err)
	}
	if resolved.StartTimeout != 5*time.Minute {
		t.Fatalf("explicit start timeout = %s", resolved.StartTimeout)
	}
}

func TestCreateUsesStartTimeoutForReady(t *testing.T) {
	provider, agents, _ := testProvider(t)
	namespace := "test"
	agents.PrependReactor("create", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		create := action.(ktesting.CreateAction)
		sandbox := create.GetObject().(*sandboxv1beta1.Sandbox).DeepCopy()
		sandbox.UID = types.UID("sandbox-uid-" + sandbox.Name)
		sandbox.ResourceVersion = "1"
		if err := agents.Tracker().Create(
			sandboxv1beta1.GroupVersion.WithResource("sandboxes"), sandbox, namespace,
		); err != nil {
			return true, nil, err
		}
		return true, sandbox, nil
	})
	provider.config.OperationTimeout = 50 * time.Millisecond
	provider.config.StartTimeout = 300 * time.Millisecond
	start := time.Now()
	_, err := provider.Create(context.Background(), ports.CreateCapsuleRequest{CapsuleID: "capsule-start-timeout"})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "did not become ready within 300ms") {
		t.Fatalf("create = %v", err)
	}
	if !strings.Contains(err.Error(), "(last phase: Creating Capsule)") {
		t.Fatalf("create error did not name the last phase: %v", err)
	}
	if !errors.Is(err, domain.ErrStartTimeout) || errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("start timeout error class = %v, want ErrStartTimeout only", err)
	}
	if elapsed < 250*time.Millisecond {
		t.Fatalf("create returned after %s; the start timeout did not govern the wait", elapsed)
	}
}

func TestCreateStartTimeoutNamesLastPhase(t *testing.T) {
	provider, agents, core := testProvider(t)
	namespace := "test"
	agents.PrependReactor("create", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		create := action.(ktesting.CreateAction)
		sandbox := create.GetObject().(*sandboxv1beta1.Sandbox).DeepCopy()
		sandbox.UID = types.UID("sandbox-uid-" + sandbox.Name)
		sandbox.ResourceVersion = "1"
		if err := agents.Tracker().Create(
			sandboxv1beta1.GroupVersion.WithResource("sandboxes"), sandbox, namespace,
		); err != nil {
			return true, nil, err
		}
		controller := true
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: sandbox.Name + "-pod", Namespace: namespace,
				Labels: sandbox.Spec.PodTemplate.ObjectMeta.Labels,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox",
					Name: sandbox.Name, UID: sandbox.UID, Controller: &controller,
				}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "capsule",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "Pulling"}},
				}},
			},
		}
		if _, err := core.CoreV1().Pods(namespace).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
			return true, nil, err
		}
		return true, sandbox, nil
	})
	provider.config.StartTimeout = 300 * time.Millisecond
	var reports []ports.StartupReport
	_, err := provider.Create(context.Background(), ports.CreateCapsuleRequest{
		CapsuleID:     "capsule-pulling-phase",
		ReportStartup: func(report ports.StartupReport) { reports = append(reports, report) },
	})
	if err == nil || !strings.Contains(err.Error(), "last phase: Pulling image") {
		t.Fatalf("create = %v", err)
	}
	if len(reports) == 0 || reports[len(reports)-1].Phase != domain.PhasePullingImage {
		t.Fatalf("startup reports = %#v", reports)
	}
}

func TestResourceReadinessFailureIsSanitized(t *testing.T) {
	provider, agents, _ := testProvider(t)
	namespace := "test"
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name: "meridian-capsule-weird", Namespace: namespace,
			Labels: map[string]string{labelOwned: "meridian"},
			UID:    "weird-uid", ResourceVersion: "3", Generation: 2,
		},
		Spec: sandboxv1beta1.SandboxSpec{},
	}
	if err := agents.Tracker().Add(sandbox); err != nil {
		t.Fatal(err)
	}
	sandbox.Status.Conditions = []metav1.Condition{{
		Type:               string(sandboxv1beta1.SandboxConditionReady),
		Status:             metav1.ConditionFalse,
		ObservedGeneration: 2,
		Reason:             "Weird",
		Message:            "see https://example.invalid/help\nfor details",
	}}
	resource, err := provider.resource(context.Background(), sandbox)
	if err == nil {
		t.Fatalf("resource = %#v", resource)
	}
	if !strings.Contains(err.Error(), "Sandbox failed readiness: Weird") {
		t.Fatalf("readiness error = %v", err)
	}
	if strings.Contains(err.Error(), "example.invalid") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("readiness error retained condition message: %v", err)
	}
	sandbox.Status.Conditions[0].Reason = "not a reason!"
	_, err = provider.resource(context.Background(), sandbox)
	if err == nil || !strings.Contains(err.Error(), "Sandbox failed readiness: Unknown") {
		t.Fatalf("unusable reason error = %v", err)
	}
}

func TestSafeReason(t *testing.T) {
	for reason, want := range map[string]string{
		"PodNotReady":           "PodNotReady",
		"Ready2":                "Ready2",
		"":                      "Unknown",
		"2Ready":                "Unknown",
		"not a reason!":         "Unknown",
		"Bad~Reason":            "Unknown",
		"Bad{Reason}":           "Unknown",
		"Réason":                "Unknown",
		"Pod_Ready":             "Unknown",
		strings.Repeat("A", 64): strings.Repeat("A", 64),
		strings.Repeat("A", 65): "Unknown",
	} {
		if got := safeReason(reason); got != want {
			t.Errorf("safeReason(%q) = %q, want %q", reason, got, want)
		}
	}
}

// The fake clientsets do not validate metadata, so check every label value the
// provider writes against the API server's rules directly. Base64url hashes
// failed this for 1 in 32 Capsule IDs; 4096 IDs make a regression certain.
func TestLabelsAreValidKubernetesLabelValues(t *testing.T) {
	provider := &Provider{}
	for index := range 4096 {
		capsuleID := domain.CapsuleID(fmt.Sprintf("cap_%d", index))
		for _, role := range []string{"sandbox", "pod", "workspace", "home", "token", podTLSRole} {
			for key, value := range provider.labels(capsuleID, role) {
				if problems := validation.IsValidLabelValue(value); len(problems) > 0 {
					t.Fatalf("label %s=%q for %s: %v", key, value, capsuleID, problems)
				}
			}
		}
	}
}

// TestKataScriptCapsuleHashMatchesLabels keeps testing/agentsandbox-kata.sh
// on the same capsule-hash encoding as (*Provider).labels. The script selects
// pods by meridian.orloj.io/capsule-hash, so a second encoding finds nothing.
func TestKataScriptCapsuleHashMatchesLabels(t *testing.T) {
	script := filepath.Join("..", "..", "..", "testing", "agentsandbox-kata.sh")
	provider := &Provider{}
	for _, id := range []string{
		"capsule-test",
		"01J00000000000000000000000",
		"-starts-with-dash",
		"_starts-with-underscore",
	} {
		t.Run(id, func(t *testing.T) {
			command := exec.Command("bash", script, "--print-capsule-hash", id)
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("kata script: %v\n%s", err, output)
			}
			got := strings.TrimSpace(string(output))
			want := provider.labels(domain.CapsuleID(id), "pod")[labelCapsuleHash]
			if got != want {
				t.Fatalf("capsule hash = %q, provider label = %q", got, want)
			}
		})
	}
}
