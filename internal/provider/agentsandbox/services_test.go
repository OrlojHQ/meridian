package agentsandbox

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	sandboxfake "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
)

func TestAgentSandboxNativeSidecarsHostAliasesAndSecret(t *testing.T) {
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

	pinnedPG := "postgres@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	pinnedRedis := "redis@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	services := []ports.CapsuleServiceLaunch{
		{
			Name:     "postgres",
			Preset:   domain.ServicePresetPostgres,
			Image:    pinnedPG,
			Port:     5432,
			MemoryMB: 512,
			Env:      map[string]string{"POSTGRES_PASSWORD": "ephemeral-secret-pw", "POSTGRES_USER": "meridian"},
			InitSQL:  "CREATE TABLE demo(id int);",
		},
		{
			Name:     "redis",
			Preset:   domain.ServicePresetRedis,
			Image:    pinnedRedis,
			Port:     6379,
			MemoryMB: 256,
		},
	}

	sb := provider.sandboxWithServices("cap-k8s-1", "meridian-cap1", "capsule@sha256:abc", services, []uint16{5432, 6379})
	podSpec := sb.Spec.PodTemplate.Spec

	// Verify native sidecar initContainers with RestartPolicy: Always.
	if len(podSpec.InitContainers) != 2 {
		t.Fatalf("expected 2 native sidecar initContainers, got %d", len(podSpec.InitContainers))
	}
	pgSidecar := podSpec.InitContainers[0]
	if pgSidecar.RestartPolicy == nil || *pgSidecar.RestartPolicy != corev1.ContainerRestartPolicyAlways {
		t.Fatalf("expected native sidecar RestartPolicy=Always, got %v", pgSidecar.RestartPolicy)
	}
	if pgSidecar.SecurityContext == nil || *pgSidecar.SecurityContext.RunAsUser != 70 || !*pgSidecar.SecurityContext.ReadOnlyRootFilesystem || *pgSidecar.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("postgres sidecar securityContext not hardened: %+v", pgSidecar.SecurityContext)
	}
	// Ensure password is NOT inline in PodSpec env.
	for _, env := range pgSidecar.Env {
		if env.Name == "POSTGRES_PASSWORD" {
			if env.Value != "" {
				t.Fatal("plaintext POSTGRES_PASSWORD leaked into PodSpec!")
			}
			if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil || env.ValueFrom.SecretKeyRef.Name != "meridian-cap1-services" {
				t.Fatalf("expected SecretKeyRef to meridian-cap1-services, got %+v", env.ValueFrom)
			}
		}
	}

	// Verify HostAliases maps 127.0.0.1 -> [postgres, redis].
	if len(podSpec.HostAliases) != 1 || podSpec.HostAliases[0].IP != "127.0.0.1" ||
		!slices.Equal(podSpec.HostAliases[0].Hostnames, []string{"postgres", "redis"}) {
		t.Fatalf("unexpected HostAliases: %+v", podSpec.HostAliases)
	}

	// Verify MERIDIAN_EXCLUDED_PREVIEW_PORTS on capsule container.
	foundExcluded := false
	for _, env := range podSpec.Containers[0].Env {
		if env.Name == "MERIDIAN_EXCLUDED_PREVIEW_PORTS" && env.Value == "5432,6379" {
			foundExcluded = true
		}
	}
	if !foundExcluded {
		t.Fatalf("expected MERIDIAN_EXCLUDED_PREVIEW_PORTS=5432,6379 on capsule container, got %+v", podSpec.Containers[0].Env)
	}

	// Verify owned Secret creation.
	ctx := context.Background()
	sb.UID = "uid-sandbox-1"
	if err := provider.ensureServicesSecret(ctx, sb, "cap-k8s-1", services); err != nil {
		t.Fatalf("ensureServicesSecret: %v", err)
	}
	sec, err := coreClient.CoreV1().Secrets("meridian").Get(ctx, "meridian-cap1-services", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get services Secret: %v", err)
	}
	if string(sec.Data["svc-0-POSTGRES_PASSWORD"]) != "ephemeral-secret-pw" || string(sec.Data["svc-0-init.sql"]) != "CREATE TABLE demo(id int);" {
		t.Fatalf("unexpected services Secret data keys: %+v", sec.Data)
	}

	// Verify ResetCapsuleService returns clean ErrUnsupported guidance on Kubernetes.
	rt := provider.ServiceRuntime()
	if _, err := rt.ResetCapsuleService(ctx, "cap-k8s-1", "meridian-cap1", services[0], nil, nil); !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for K8s single-service reset, got %v", err)
	}
}
