package agentsandbox

import (
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	sandboxfake "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
)

func TestAgentSandboxScreenSpecHardening(t *testing.T) {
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
	rt := provider.ScreenRuntime().(*ScreenRuntime)
	sb := rt.ScreenSandbox(ports.ScreenLaunch{
		InstanceID:       "scr1",
		CapsuleID:        "cap-1",
		OwnerUserID:      domain.BootstrapOwnerID,
		Image:            "meridian-screen@sha256:" + strings.Repeat("b", 64),
		BearerToken:      strings.Repeat("x", 32),
		PreviewBridgeURL: "http://meridiand:8080/screen-preview-bridge",
		PreviewToken:     strings.Repeat("y", 32),
		EgressMode:       domain.ScreenEgressCapsuleOnly,
	})

	if sb.Labels[labelRole] != screenRole {
		t.Fatalf("expected role=%s, got %+v", screenRole, sb.Labels)
	}
	spec := sb.Spec.PodTemplate.Spec
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken {
		t.Fatal("expected automountServiceAccountToken=false")
	}
	if spec.RuntimeClassName == nil || *spec.RuntimeClassName != "kata-qemu" {
		t.Fatalf("expected verified RuntimeClass kata-qemu, got %v", spec.RuntimeClassName)
	}
	c := spec.Containers[0]
	if c.SecurityContext == nil || !*c.SecurityContext.ReadOnlyRootFilesystem || !*c.SecurityContext.RunAsNonRoot || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("screen container not hardened: %+v", c.SecurityContext)
	}
	// Ensure token is mounted via Secret, not env var.
	for _, env := range c.Env {
		if strings.Contains(env.Value, strings.Repeat("x", 32)) || strings.Contains(env.Value, strings.Repeat("y", 32)) {
			t.Fatal("screen bearer token leaked into PodSpec env!")
		}
	}
}
