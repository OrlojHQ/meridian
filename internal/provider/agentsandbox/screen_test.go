package agentsandbox

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxfake "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
)

func newScreenTestRuntime(t *testing.T) (*ScreenRuntime, *k8sfake.Clientset) {
	t.Helper()
	coreClient := k8sfake.NewSimpleClientset()
	sbClient := sandboxfake.NewSimpleClientset()
	provider, err := NewWithClients(
		Config{Namespace: "meridian", RuntimeClass: "kata-qemu", IsolationClass: domain.IsolationMicroVM},
		nil,
		sbClient.AgentsV1beta1().Sandboxes("meridian"),
		coreClient,
		coreClient.Discovery(),
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	return provider.ScreenRuntime().(*ScreenRuntime), coreClient
}

func TestAgentSandboxScreenSpecHardening(t *testing.T) {
	rt, _ := newScreenTestRuntime(t)
	sb := rt.ScreenSandbox(ports.ScreenLaunch{
		InstanceID:  "scr1",
		CapsuleID:   "cap-1",
		OwnerUserID: domain.BootstrapOwnerID,
		Image:       "meridian-screen@sha256:" + strings.Repeat("b", 64),
		EgressMode:  domain.ScreenEgressCapsuleOnly,
	})

	if sb.Labels[labelRole] != screenRole || sb.Labels[screenIDLabel] != "scr1" {
		t.Fatalf("expected screen role and id labels, got %+v", sb.Labels)
	}
	spec := sb.Spec.PodTemplate.Spec
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken {
		t.Fatal("expected automountServiceAccountToken=false")
	}
	if spec.EnableServiceLinks == nil || *spec.EnableServiceLinks {
		t.Fatal("expected enableServiceLinks=false")
	}
	if spec.ShareProcessNamespace == nil || !*spec.ShareProcessNamespace {
		t.Fatal("expected a shared process namespace so the pause container reaps zombies")
	}
	if spec.RuntimeClassName == nil || *spec.RuntimeClassName != "kata-qemu" {
		t.Fatalf("expected verified RuntimeClass kata-qemu, got %v", spec.RuntimeClassName)
	}
	c := spec.Containers[0]
	if c.SecurityContext == nil || !*c.SecurityContext.ReadOnlyRootFilesystem || !*c.SecurityContext.RunAsNonRoot || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("screen container not hardened: %+v", c.SecurityContext)
	}
	for _, env := range c.Env {
		if strings.HasPrefix(env.Name, "MERIDIAN_") || env.ValueFrom != nil {
			t.Fatalf("screen pod must carry no Meridian settings or secrets in env: %+v", env)
		}
	}
	for _, want := range []string{"serve", "--tunnel=tls", "--egress=capsule_only"} {
		if !slices.Contains(c.Args, want) {
			t.Fatalf("expected screen arg %q, got %q", want, c.Args)
		}
	}

	// The TLS Secret volume projects the server's pair and the client's
	// certificate only; the client key never reaches the pod.
	var tlsVolume *corev1.SecretVolumeSource
	for _, volume := range spec.Volumes {
		if volume.Secret != nil {
			tlsVolume = volume.Secret
		}
	}
	if tlsVolume == nil {
		t.Fatal("expected a TLS Secret volume")
	}
	for _, item := range tlsVolume.Items {
		if item.Key == capsuleproto.PodTLSClientKey {
			t.Fatal("client private key projected into the screen pod")
		}
	}
	if len(tlsVolume.Items) != 3 {
		t.Fatalf("expected server cert, server key and client cert, got %+v", tlsVolume.Items)
	}

	// An unknown egress mode fails closed.
	unknown := rt.ScreenSandbox(ports.ScreenLaunch{InstanceID: "scr2", Image: "img@sha256:" + strings.Repeat("c", 64), EgressMode: "everything"})
	if !slices.Contains(unknown.Spec.PodTemplate.Spec.Containers[0].Args, "--egress=capsule_only") {
		t.Fatalf("expected capsule_only for an unknown egress mode, got %q", unknown.Spec.PodTemplate.Spec.Containers[0].Args)
	}
}

func TestAgentSandboxScreenRefusesPodNotControlledBySandbox(t *testing.T) {
	rt, coreClient := newScreenTestRuntime(t)
	sb := rt.ScreenSandbox(ports.ScreenLaunch{
		InstanceID: "scr1",
		Image:      "meridian-screen@sha256:" + strings.Repeat("b", 64),
	})
	sb.UID = types.UID("sandbox-uid")

	// A pod of the Sandbox's name that another controller owns, as a
	// hostile or stale workload might, is never dialed.
	impostor := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sb.Name,
			Namespace: "meridian",
			Labels:    sb.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: sb.Name, UID: types.UID("other-uid")},
			}, schema.GroupVersionKind{Group: sandboxv1beta1.GroupVersion.Group, Version: sandboxv1beta1.GroupVersion.Version, Kind: "Sandbox"})},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.9"},
	}
	if _, err := coreClient.CoreV1().Pods("meridian").Create(context.Background(), impostor, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := rt.waitForPod(ctx, sb, "scr1"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict for a pod the Sandbox does not control, got %v", err)
	}

	// The same pod controlled by the Sandbox is accepted.
	owned := impostor.DeepCopy()
	owned.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sb, schema.GroupVersionKind{
		Group: sandboxv1beta1.GroupVersion.Group, Version: sandboxv1beta1.GroupVersion.Version, Kind: "Sandbox",
	})}
	if _, err := coreClient.CoreV1().Pods("meridian").Update(context.Background(), owned, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod, err := rt.waitForPod(ctx, sb, "scr1")
	if err != nil || pod.Status.PodIP != "10.0.0.9" {
		t.Fatalf("expected the controlled pod, got %v (%v)", pod, err)
	}
}

func TestAgentSandboxScreenStartRequiresPinnedImage(t *testing.T) {
	rt, _ := newScreenTestRuntime(t)
	_, err := rt.Start(context.Background(), ports.ScreenLaunch{InstanceID: "scr1", Image: "meridian-screen:latest"})
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for an unpinned image, got %v", err)
	}
}
