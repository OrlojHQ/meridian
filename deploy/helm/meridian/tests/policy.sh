#!/usr/bin/env bash
set -euo pipefail

HELM="${HELM:-helm}"
CHART="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
rendered="$(mktemp)"
trap 'rm -f "$rendered"' EXIT

digest_args=(
  --set 'image.digest=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'
  --set 'capsuleImage.digest=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'
)

"$HELM" lint "$CHART" --strict
"$HELM" template policy "$CHART" \
  --namespace meridian \
  --kube-version 1.36.0 \
  --set 'networkPolicy.kubernetesAPIServerCIDRs[0]=10.96.0.1/32' \
  "${digest_args[@]}" \
  >"$rendered"

grep -Eq '^kind: Role$' "$rendered"
grep -Eq '^kind: NetworkPolicy$' "$rendered"
grep -Eq 'readOnlyRootFilesystem: true' "$rendered"
grep -Eq 'allowPrivilegeEscalation: false' "$rendered"
grep -Eq 'runAsNonRoot: true' "$rendered"
grep -Eq 'seccompProfile:' "$rendered"
# A recursive fsGroup chown on every start opens the 0700/0600 key and token
# files to the group, and meridiand refuses to start after any restart.
grep -Eq 'fsGroupChangePolicy: OnRootMismatch' "$rendered"
grep -Eq 'resources: \["pods/portforward"\]' "$rendered"
grep -Eq 'apiGroups: \["agents.x-k8s.io"\]' "$rendered"
grep -Eq -- '--official-pack-tag=dev' "$rendered"
grep -Eq 'policyTypes: \[Ingress, Egress\]' "$rendered"
grep -Eq 'app.kubernetes.io/component: control-plane' "$rendered"
grep -Eq 'port: 8080' "$rendered"
if grep -Eq 'resources: \["pods/exec"\]|verbs: \[[^]]*"list"[^]]*\].*secrets' "$rendered"; then
  echo "chart rendered forbidden exec or Secret-list authority" >&2
  exit 1
fi
if grep -Eq 'snapshot.storage.k8s.io' "$rendered"; then
  echo "unsupported CSI Moments must not receive RBAC" >&2
  exit 1
fi

if grep -Eq '^kind: (ClusterRole|ClusterRoleBinding|CustomResourceDefinition|Ingress)$' "$rendered"; then
  echo "chart rendered forbidden cluster-scoped or public-ingress resources" >&2
  exit 1
fi
if grep -Eq 'privileged: true|hostNetwork: true|hostPID: true|hostIPC: true|hostPath:' "$rendered"; then
  echo "chart rendered forbidden pod privileges" >&2
  exit 1
fi

if grep -Eq '0\.0\.0\.0/0|::/0|docker\.sock|169\.254\.169\.254' "$rendered"; then
  echo "chart rendered unrelated egress, metadata access, or a Docker socket" >&2
  exit 1
fi

rbac_rules() {
  awk '$0 == "rules:" {keep=1; next} $0 == "---" {keep=0} keep' "$1"
}
default_rbac="$(rbac_rules "$rendered")"

# Single-user defaults must not add sign-in flags or a Secret mount.
if grep -Eq -- '--oidc-|--public-url=|--audit-retention=|name: oidc-client-secret|/etc/meridian/oidc' "$rendered"; then
  echo "default chart enabled team sign-in or audit retention" >&2
  exit 1
fi

extract_policy() {
  local name="$1" file="$2"
  awk -v want="$name" '
    $0 == "---" {
      if (keep) printf "%s", buf
      buf=""; keep=0; next
    }
    { buf = buf $0 "\n" }
    $0 ~ "^  name: " want "$" { keep=1 }
    END { if (keep) printf "%s", buf }
  ' "$file"
}

capsules="$(extract_policy "policy-meridian-capsules" "$rendered")"
control="$(extract_policy "policy-meridian-control-plane" "$rendered")"
if [[ -z "$capsules" || -z "$control" ]]; then
  echo "failed to extract Capsule or control-plane NetworkPolicy" >&2
  exit 1
fi
if ! grep -Eq 'app.kubernetes.io/component: control-plane' <<<"$capsules"; then
  echo "Capsule NetworkPolicy must allow in-namespace provider-gateway egress" >&2
  exit 1
fi
if grep -Eq '10\.96\.0\.1/32' <<<"$capsules"; then
  echo "API-server CIDRs must not apply to Capsules" >&2
  exit 1
fi
# ADR 0065: Capsule ingress is the pod-network listener only, and only from
# the control plane; the control plane may reach exactly that port.
capsule_ingress="$(awk '/^  ingress:/{keep=1; next} /^  egress:/{keep=0} keep' <<<"$capsules")"
if ! grep -Eq 'port: 7778' <<<"$capsule_ingress" ||
  ! grep -Eq 'app.kubernetes.io/component: control-plane' <<<"$capsule_ingress" ||
  [[ "$(grep -c 'port:' <<<"$capsule_ingress")" != 1 ]] ||
  grep -Eq 'ipBlock|namespaceSelector: \{\}|podSelector: \{\}' <<<"$capsule_ingress"; then
  echo "Capsule ingress must allow only the control plane on TCP 7778" >&2
  exit 1
fi
control_egress="$(awk '/^  egress:/{keep=1} keep' <<<"$control")"
if ! grep -Eq 'meridian.orloj.io/role: pod' <<<"$control_egress" ||
  ! grep -Eq 'port: 7778' <<<"$control_egress"; then
  echo "control-plane NetworkPolicy must reach the Capsule pod listener" >&2
  exit 1
fi
if ! grep -Eq '10\.96\.0\.1/32' <<<"$control"; then
  echo "control-plane NetworkPolicy must keep API-server egress" >&2
  exit 1
fi

# ADR 0078: screen pods accept only the control plane's tunnel on TCP 7790
# and have no egress; the control plane may reach exactly that port.
screen="$(extract_policy "policy-meridian-screen" "$rendered")"
if [[ -z "$screen" ]]; then
  echo "failed to extract the screen NetworkPolicy" >&2
  exit 1
fi
if grep -Eq '^  egress:' <<<"$screen" ||
  ! grep -Eq 'port: 7790' <<<"$screen" ||
  [[ "$(grep -c 'port:' <<<"$screen")" != 1 ]] ||
  grep -Eq 'ipBlock|namespaceSelector: \{\}|podSelector: \{\}' <<<"$screen"; then
  echo "screen NetworkPolicy must deny all egress and admit only the control plane on TCP 7790" >&2
  exit 1
fi
if ! grep -Eq 'meridian.orloj.io/role: screen' <<<"$control_egress" ||
  ! grep -Eq 'port: 7790' <<<"$control_egress"; then
  echo "control-plane NetworkPolicy must reach the screen tunnel listener" >&2
  exit 1
fi
if grep -Eq -- '--screen-image|--max-warm-screens' "$rendered"; then
  echo "default chart enabled Browser Screen" >&2
  exit 1
fi

provider_rendered="$(mktemp)"
trap 'rm -f "$rendered" "$provider_rendered"' EXIT
screen_image="ghcr.io/orlojhq/meridian-screen@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
"$HELM" template policy "$CHART" \
  --namespace meridian \
  --kube-version 1.36.0 \
  --set "agentSandbox.screenImage=$screen_image" \
  --set agentSandbox.maxWarmScreens=2 \
  --set 'networkPolicy.screenEgressCIDRs[0]=203.0.113.0/24' \
  "${digest_args[@]}" \
  >"$provider_rendered"
if ! grep -q -- "\"--screen-image=$screen_image\"" "$provider_rendered" ||
  ! grep -q -- '--max-warm-screens=2' "$provider_rendered"; then
  echo "chart did not wire the Browser Screen image and warm cap" >&2
  exit 1
fi
control="$(extract_policy "policy-meridian-control-plane" "$provider_rendered")"
screen="$(extract_policy "policy-meridian-screen" "$provider_rendered")"
if ! grep -Eq '203\.0\.113\.0/24' <<<"$control" || grep -Eq '203\.0\.113\.0/24|^  egress:' <<<"$screen"; then
  echo "screen egress CIDRs must apply to the control-plane proxy, never to screen pods" >&2
  exit 1
fi
if "$HELM" template invalid "$CHART" --kube-version 1.36.0 \
  --set agentSandbox.screenImage=ghcr.io/orlojhq/meridian-screen:latest "${digest_args[@]}" >/dev/null 2>&1; then
  echo "values schema accepted an unpinned screen image" >&2
  exit 1
fi
"$HELM" template policy "$CHART" \
  --namespace meridian \
  --kube-version 1.36.0 \
  --set 'networkPolicy.kubernetesAPIServerCIDRs[0]=10.96.0.1/32' \
  --set 'networkPolicy.providerEgressCIDRs[0]=192.0.2.1/32' \
  --set 'networkPolicy.capsuleEgressCIDRs[0]=198.51.100.0/24' \
  --set providerGatewayURL=https://meridian.example \
  "${digest_args[@]}" \
  >"$provider_rendered"

if grep -Eq '0\.0\.0\.0/0|::/0|docker\.sock|169\.254\.169\.254' "$provider_rendered"; then
  echo "provider egress render opened unrelated destinations or a Docker socket" >&2
  exit 1
fi

capsules="$(extract_policy "policy-meridian-capsules" "$provider_rendered")"
control="$(extract_policy "policy-meridian-control-plane" "$provider_rendered")"
if ! grep -Eq '192\.0\.2\.1/32' <<<"$control"; then
  echo "control-plane NetworkPolicy must allow provider CIDRs on TCP 443" >&2
  exit 1
fi
if grep -Eq '192\.0\.2\.1/32' <<<"$capsules"; then
  echo "provider CIDRs must not be granted to Capsules" >&2
  exit 1
fi
if ! grep -Eq '198\.51\.100\.0/24' <<<"$capsules"; then
  echo "Capsule NetworkPolicy must keep operator package/origin CIDRs" >&2
  exit 1
fi
if grep -Eq '198\.51\.100\.0/24' <<<"$control"; then
  echo "Capsule package/origin CIDRs must not apply to the control plane" >&2
  exit 1
fi

if "$HELM" template unsafe "$CHART" --kube-version 1.36.0 --set service.type=LoadBalancer >/dev/null 2>&1; then
  echo "values schema accepted a public Service" >&2
  exit 1
fi
if "$HELM" template unsafe "$CHART" --kube-version 1.36.0 \
  --set containerSecurityContext.allowPrivilegeEscalation=true >/dev/null 2>&1; then
  echo "values schema accepted privilege escalation" >&2
  exit 1
fi
if "$HELM" template unsafe "$CHART" --kube-version 1.36.0 \
  --set podSecurityContext.fsGroupChangePolicy=Always >/dev/null 2>&1; then
  echo "values schema accepted a recursive fsGroup chown on every start" >&2
  exit 1
fi
# NetworkPolicy ports are Pod ports: a different Service port must not move
# the control-plane ingress or the Capsules' gateway egress off 8080.
service_rendered="$("$HELM" template policy "$CHART" --namespace meridian --kube-version 1.36.0 \
  --set service.port=80 "${digest_args[@]}")"
service_policies="$(awk '/^kind: NetworkPolicy$/ {keep=1} /^---$/ {keep=0} keep' <<<"$service_rendered")"
if grep -Eq 'port: 80\}' <<<"$service_policies" || [[ "$(grep -c 'port: 8080}' <<<"$service_policies")" != "2" ]]; then
  echo "NetworkPolicy must admit the control plane on its 8080 Pod port, not service.port" >&2
  exit 1
fi

# OIDC credentials are a projected file on the control plane, never inline
# values, an environment variable, a Capsule mount, or new Secret RBAC.
"$HELM" template team "$CHART" --kube-version 1.36.0 --namespace meridian \
  --set publicUrl=https://meridian.example \
  --set auditRetention=2160h \
  --set oidc.issuer=https://id.example/realms/meridian \
  --set oidc.clientId=meridian \
  --set oidc.clientSecret.existingSecret=meridian-oidc \
  --set oidc.clientSecret.key=clientSecret \
  --set-string 'oidc.requiredGroup=Meridian team' \
  --set oidc.groupsClaim=team_groups >"$rendered"
for expected in \
  '"--public-url=https://meridian.example"' \
  '"--audit-retention=2160h"' \
  '"--oidc-issuer=https://id.example/realms/meridian"' \
  '"--oidc-client-id=meridian"' \
  '--oidc-client-secret-file=/etc/meridian/oidc/client-secret' \
  '"--oidc-required-group=Meridian team"' \
  '"--oidc-groups-claim=team_groups"' \
  'secretName: "meridian-oidc"' \
  'key: "clientSecret"' \
  'path: client-secret' \
  'defaultMode: 0440' \
  'mountPath: /etc/meridian/oidc' \
  'readOnly: true'; do
  if ! grep -Fq -- "$expected" "$rendered"; then
    echo "team chart omitted $expected" >&2
    exit 1
  fi
done
if grep -Eq '^kind: Secret$|secretKeyRef:' "$rendered"; then
  echo "team chart added inline secrets or secret environment variables" >&2
  exit 1
fi
if [[ "$(rbac_rules "$rendered")" != "$default_rbac" ]]; then
  echo "team chart changed the default RBAC permissions" >&2
  exit 1
fi
if awk '/initContainers:/ {init=1} /^      containers:/ {init=0} init' "$rendered" | grep -q 'oidc-client-secret'; then
  echo "init container must not receive the OIDC secret" >&2
  exit 1
fi

# Public clients may omit a client secret; unset optional flags stay absent.
"$HELM" template team "$CHART" --kube-version 1.36.0 \
  --set publicUrl=https://meridian.example \
  --set oidc.issuer=https://id.example/realms/meridian \
  --set oidc.clientId=meridian >"$rendered"
if grep -Eq -- '--oidc-client-secret-file|--oidc-required-group|--oidc-groups-claim|--audit-retention|name: oidc-client-secret' "$rendered"; then
  echo "team chart rendered unset optional flags or a secret mount" >&2
  exit 1
fi

# Retention works independently of OIDC and preserves an explicit zero.
"$HELM" template single "$CHART" --kube-version 1.36.0 --set-string auditRetention=0 >"$rendered"
grep -Fq -- '"--audit-retention=0"' "$rendered"

for invalid in \
  'oidc.issuer=http://id.example' \
  'publicUrl=http://meridian.example' \
  'auditRetention=-1h' \
  'auditRetention=90days' \
  'oidc.clientSecret.value=plaintext-canary' \
  'oidc.clientSecret.key=' \
  'oidc.clientSecret.existingSecret=meridian-oidc' \
  'oidc.clientId=meridian' \
  'oidc.issuer=https://id.example'; do
  if "$HELM" template invalid "$CHART" --kube-version 1.36.0 --set-string "$invalid" >/dev/null 2>&1; then
    echo "chart accepted invalid or incomplete sign-in setting ${invalid%%=*}" >&2
    exit 1
  fi
done
if "$HELM" template invalid "$CHART" --kube-version 1.36.0 --set oidc.issuer=https://id.example --set oidc.clientId=meridian >/dev/null 2>&1; then
  echo "chart accepted OIDC without a public browser origin" >&2
  exit 1
fi

# API server ports default to 443 and widen only the control plane.
if ! grep -Eq 'port: 443' <<<"$control" || grep -Eq 'port: 6443' <<<"$control"; then
  echo "control-plane API egress must default to TCP 443 only" >&2
  exit 1
fi
"$HELM" template policy "$CHART" --namespace meridian --kube-version 1.36.0 \
  --set 'networkPolicy.kubernetesAPIServerCIDRs[0]=10.96.0.1/32' \
  --set-json 'networkPolicy.kubernetesAPIServerPorts=[443,6443]' \
  "${digest_args[@]}" >"$rendered"
if ! grep -Eq 'port: 6443' <<<"$(extract_policy "policy-meridian-control-plane" "$rendered")"; then
  echo "control-plane NetworkPolicy omitted the configured API server port 6443" >&2
  exit 1
fi
if grep -Eq 'port: 6443' <<<"$(extract_policy "policy-meridian-capsules" "$rendered")"; then
  echo "API server ports must not be granted to Capsules" >&2
  exit 1
fi
if "$HELM" template invalid "$CHART" --kube-version 1.36.0 \
  --set-json 'networkPolicy.kubernetesAPIServerPorts=[]' >/dev/null 2>&1; then
  echo "values schema accepted an empty kubernetesAPIServerPorts" >&2
  exit 1
fi

# ADR 0050: a declared isolation class renders exactly one narrow ClusterRole
# and ClusterRoleBinding for reading the single configured RuntimeClass.
"$HELM" template isolation "$CHART" \
  --namespace meridian \
  --kube-version 1.36.0 \
  --set agentSandbox.isolationClass=microvm \
  --set agentSandbox.runtimeClassName=kata \
  "${digest_args[@]}" \
  >"$rendered"
grep -Eq -- '--agentsandbox-isolation-class=microvm' "$rendered"
if ! grep -Eq -- '--agentsandbox-runtime-class=kata' "$rendered"; then
  echo "isolation chart omitted the RuntimeClass flag" >&2
  exit 1
fi
cluster_roles="$(grep -c '^kind: ClusterRole$' "$rendered")"
cluster_bindings="$(grep -c '^kind: ClusterRoleBinding$' "$rendered")"
if [[ "$cluster_roles" != "1" || "$cluster_bindings" != "1" ]]; then
  echo "isolation chart rendered $cluster_roles ClusterRoles and $cluster_bindings ClusterRoleBindings" >&2
  exit 1
fi
runtimeclass_policy="$(extract_policy "isolation-meridian-meridian-runtimeclass" "$rendered")"
if ! grep -Eq 'apiGroups: \["node\.k8s\.io"\]' <<<"$runtimeclass_policy"; then
  echo "RuntimeClass ClusterRole misses the node.k8s.io group" >&2
  exit 1
fi
if ! grep -Eq 'resourceNames: \["kata"\]' <<<"$runtimeclass_policy"; then
  echo "RuntimeClass ClusterRole is not pinned to resourceNames [kata]" >&2
  exit 1
fi
if ! grep -Eq 'verbs: \["get"\]' <<<"$runtimeclass_policy"; then
  echo "RuntimeClass ClusterRole must grant only get" >&2
  exit 1
fi
if grep -Eq 'verbs: \[[^]]*"(list|watch|create|update|patch|delete|deletecollection|impersonate|bind|escalate)"' <<<"$runtimeclass_policy"; then
  echo "RuntimeClass ClusterRole grants a verb beyond get" >&2
  exit 1
fi
if grep -Eq '^kind: (CustomResourceDefinition|Ingress)$' "$rendered"; then
  echo "isolation chart rendered CRD or Ingress" >&2
  exit 1
fi

# The installation floor renders only when set, and the schema bounds it.
if grep -q -- '--require-isolation' "$rendered"; then
  echo "chart rendered --require-isolation without requireIsolation" >&2
  exit 1
fi
"$HELM" template floor "$CHART" --namespace meridian --kube-version 1.36.0 \
  --set requireIsolation=microvm \
  --set agentSandbox.isolationClass=microvm --set agentSandbox.runtimeClassName=kata \
  "${digest_args[@]}" >"$rendered"
if ! grep -q -- '"--require-isolation=microvm"' "$rendered"; then
  echo "chart omitted --require-isolation=microvm" >&2
  exit 1
fi
if "$HELM" template invalid "$CHART" --kube-version 1.36.0 \
  --set requireIsolation=vm >/dev/null 2>&1; then
  echo "values schema accepted an unknown requireIsolation class" >&2
  exit 1
fi

# An isolation class without a RuntimeClass name cannot render.
if "$HELM" template invalid "$CHART" --kube-version 1.36.0 \
  --set agentSandbox.isolationClass=microvm >/dev/null 2>&1; then
  echo "chart accepted an isolation class without a runtimeClassName" >&2
  exit 1
fi
# The schema rejects unknown isolation classes outright.
if "$HELM" template invalid "$CHART" --kube-version 1.36.0 \
  --set agentSandbox.isolationClass=vm --set agentSandbox.runtimeClassName=kata >/dev/null 2>&1; then
  echo "values schema accepted an unknown isolation class" >&2
  exit 1
fi
# container is the empty default, not a declarable class.
if "$HELM" template invalid "$CHART" --kube-version 1.36.0 \
  --set agentSandbox.isolationClass=container --set agentSandbox.runtimeClassName=kata >/dev/null 2>&1; then
  echo "values schema accepted container as a declared isolation class" >&2
  exit 1
fi
# Handlers without a class are refused.
if "$HELM" template invalid "$CHART" --kube-version 1.36.0 \
  --set agentSandbox.isolationHandlers[0]=acme-vm >/dev/null 2>&1; then
  echo "chart accepted isolation handlers without an isolation class" >&2
  exit 1
fi
