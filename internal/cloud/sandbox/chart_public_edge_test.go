package sandbox

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	publicProxy = "sandbox-public-proxy"
	publicImage = "ghcr.io/mutex-solutions/proxcloud-sandbox-proxy:render-test@sha256:" +
		"0000000000000000000000000000000000000000000000000000000000000000"
	publicValues = "functions.publicEdge.domain=functions.example.org,functions.publicEdge.address=192.0.2.44,functions.publicEdge.tokenVersion=2"
)

func renderPublicEdge(t *testing.T, extra ...string) []map[string]any {
	t.Helper()
	args := []string{"--set-string", publicValues, "--set-string", "images.publicProxy=" + publicImage}
	return yamlDocs(t, renderSandboxChart(t, "shared-functions", append(args, extra...)...))
}

func assertEdgeYAML(t *testing.T, name string, got any, expected string) {
	t.Helper()
	var want any
	if err := yaml.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got %#v, want %#v", name, got, want)
	}
}

func TestSandboxChartPublicEdgeGate(t *testing.T) {
	for _, mode := range []string{"shared", "separate"} {
		if got := renderSandboxChart(t, mode, "--set-string", publicValues); got != renderSandboxChart(t, mode) {
			t.Errorf("%s: edge values without functions changed the render", mode)
		}
	}
	for _, tc := range []struct{ mode, overrides, message string }{
		{"separate-functions", "", "requires shared placement"},
		{"shared-functions", ",images.publicProxy=", "requires images.publicProxy pinned"},
		{"shared-functions", ",images.publicProxy=ghcr.io/mutex-solutions/proxcloud-sandbox-proxy:latest", "requires images.publicProxy pinned"},
		{"shared-functions", ",functions.publicEdge.address=192.0.2.999", "must be an IPv4 address"},
		{"shared-functions", ",proxy.address=192.0.2.44", "distinct from proxy.address"},
		{"shared-functions", ",functions.publicEdge.tokenVersion=", "tokenVersion is required"},
		{"shared-functions", ",functions.wakeURL=http://portal.example.org", "requires an HTTPS functions.wakeURL"},
	} {
		_, err := helmSandboxChart(t, tc.mode, "--set-string", publicValues+",images.publicProxy="+publicImage+tc.overrides)
		if err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("%s %q: expected %q, got %v", tc.mode, tc.overrides, tc.message, err)
		}
	}
}

func TestSandboxChartPublicEdgeWorkload(t *testing.T) {
	const wakeURL = "https://portal.example.org/api/v1/internal/functions"
	for _, ca := range []string{"", "test-ca-bundle"} {
		args := []string{"--set-string", "functions.wakeURL=" + wakeURL, "--set-string", "functions.portalCA=" + ca}
		off := yamlDocs(t, renderSandboxChart(t, "shared-functions", args...))
		docs := renderPublicEdge(t, args...)
		dep := find(t, docs, "Deployment", publicProxy)
		pod := dig(dep, "spec", "template", "spec").(map[string]any)
		c := pod["containers"].([]any)[0].(map[string]any)
		replicas := dig(dep, "spec", "replicas")
		if replicas != 2 || c["image"] != publicImage || c["envFrom"] != nil ||
			pod["serviceAccountName"] != publicProxy || pod["enableServiceLinks"] != false ||
			dig(dep, "spec", "template", "metadata", "annotations", "proxcloud.io/function-wake-token-version") != "2" {
			t.Fatal("public Deployment lost its image, replica count, scoped identity or token version")
		}
		// Two replicas run, and externalTrafficPolicy Local (below) gives all traffic to one: it allows the whole rate limit.
		env := fmt.Sprintf(`
- {name: FUNCTION_PUBLIC_DOMAIN, value: functions.example.org}
- {name: FUNCTION_PUBLIC_REPLICAS, value: "1"}
- {name: SANDBOX_TLS_DIR, value: /etc/sandbox-proxy/tls}
- {name: PROXCLOUD_FUNCTION_WAKE_URL, value: %s}
- name: PROXCLOUD_FUNCTION_PUBLIC_WAKE_TOKEN
  valueFrom: {secretKeyRef: {name: sandbox-public-proxy-wake, key: PROXCLOUD_FUNCTION_PUBLIC_WAKE_TOKEN}}
- {name: FUNCTION_DOMAIN_SNAPSHOT_NAMESPACE, valueFrom: {fieldRef: {fieldPath: metadata.namespace}}}
- {name: DRAIN_TIMEOUT, value: 120s}
`, wakeURL)
		volumes := "- {name: tls, secret: {secretName: sandbox-public-proxy-tls}}\n"
		mounts := "- {name: tls, mountPath: /etc/sandbox-proxy/tls, readOnly: true}\n"
		if ca != "" {
			env += "- {name: SSL_CERT_FILE, value: /etc/sandbox-proxy/portal-ca/ca.crt}\n"
			volumes += "- {name: portal-ca, configMap: {name: sandbox-proxy-portal-ca}}\n"
			mounts += "- {name: portal-ca, mountPath: /etc/sandbox-proxy/portal-ca, readOnly: true}\n"
			if dig(find(t, docs, "ConfigMap", "sandbox-proxy-portal-ca"), "data", "ca.crt") != ca ||
				dig(dep, "spec", "template", "metadata", "annotations", "checksum/portal-ca") == nil {
				t.Fatal("public Deployment must mount verified portal CA and roll on changes")
			}
		}
		assertEdgeYAML(t, "environment", c["env"], env)
		assertEdgeYAML(t, "volumes", pod["volumes"], volumes)
		assertEdgeYAML(t, "mounts", c["volumeMounts"], mounts)
		assertEdgeYAML(t, "node selector", pod["nodeSelector"], `{node-restriction.kubernetes.io/proxcloud-node-group: system}`)
		assertEdgeYAML(t, "pod anti-affinity", dig(pod, "affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution"),
			`[{topologyKey: kubernetes.io/hostname, labelSelector: {matchLabels: {app: sandbox-public-proxy}}}]`)
		assertEdgeYAML(t, "rolling strategy", dig(dep, "spec", "strategy"), `{type: RollingUpdate, rollingUpdate: {maxSurge: 0, maxUnavailable: 1}}`)
		assertEdgeYAML(t, "public pod labels", dig(dep, "spec", "template", "metadata", "labels"), `{app: sandbox-public-proxy}`)
		assertEdgeYAML(t, "public deployment selector", dig(dep, "spec", "selector", "matchLabels"), `{app: sandbox-public-proxy}`)
		assertEdgeYAML(t, "public container ports", c["ports"], `[{name: https, containerPort: 8443}, {name: health, containerPort: 8081}]`)
		if dig(c, "readinessProbe", "httpGet", "path") != "/readyz" || dig(c, "readinessProbe", "httpGet", "port") != "health" ||
			dig(c, "livenessProbe", "httpGet", "path") != "/healthz" || dig(c, "livenessProbe", "httpGet", "port") != "health" ||
			dig(c, "lifecycle", "preStop", "sleep", "seconds") != 5 || pod["terminationGracePeriodSeconds"] != 135 {
			t.Error("public proxy lost its health probes or drain")
		}
		assertEdgeYAML(t, "disruption budget", find(t, docs, "PodDisruptionBudget", publicProxy)["spec"],
			`{minAvailable: 1, selector: {matchLabels: {app: sandbox-public-proxy}}}`)
		svc := find(t, docs, "Service", publicProxy)
		assertEdgeYAML(t, "public VIP", dig(svc, "metadata", "annotations"), `{metallb.io/loadBalancerIPs: "192.0.2.44"}`)
		assertEdgeYAML(t, "WAN service", svc["spec"], `
  type: LoadBalancer
  ipFamilyPolicy: SingleStack
  ipFamilies: [IPv4]
  externalTrafficPolicy: Local
  allocateLoadBalancerNodePorts: false
  selector: {app: sandbox-public-proxy}
  ports: [{name: https, port: 443, targetPort: https}]
`)
		for _, kind := range []string{"Deployment", "Service", "PodDisruptionBudget", "ServiceAccount", "ClusterRole", "ClusterRoleBinding"} {
			if !reflect.DeepEqual(find(t, off, kind, "sandbox-proxy"), find(t, docs, kind, "sandbox-proxy")) {
				t.Errorf("public edge changed private sandbox-proxy %s", kind)
			}
		}
		for _, d := range docs {
			if d["kind"] == "Secret" && (d["type"] != "kubernetes.io/service-account-token" || d["data"] != nil || d["stringData"] != nil) {
				t.Errorf("chart owns an unexpected Secret: %v", d["metadata"])
			}
		}
	}
}

func TestSandboxChartPublicEdgeAccess(t *testing.T) {
	const snapshot = "sandbox-function-domains"
	docs := renderPublicEdge(t, "--set-string", "functions.wakeURL=https://portal.example.org:4443/api/v1/internal/functions")
	assertEdgeYAML(t, "public list rights", find(t, docs, "ClusterRole", publicProxy)["rules"],
		`[{apiGroups: [""], resources: [pods], verbs: [list]}, {apiGroups: [apps], resources: [deployments], verbs: [list]}]`)
	for _, r := range []struct{ kind, role, user, verbs string }{
		{"ClusterRole", publicProxy, publicProxy, ""},
		{"Role", publicProxy, publicProxy, "get"},
		{"Role", snapshot, "proxcloud-sandbox", "get, patch"},
	} {
		binding := find(t, docs, r.kind+"Binding", r.role)
		assertEdgeYAML(t, "binding role", binding["roleRef"], fmt.Sprintf(`{apiGroup: rbac.authorization.k8s.io, kind: %s, name: %s}`, r.kind, r.role))
		assertEdgeYAML(t, "binding subject", binding["subjects"], fmt.Sprintf(`[{kind: ServiceAccount, name: %s, namespace: sandbox-system}]`, r.user))
		if r.kind == "Role" {
			role := find(t, docs, r.kind, r.role)
			if dig(role, "metadata", "namespace") != "sandbox-system" || dig(binding, "metadata", "namespace") != "sandbox-system" {
				t.Error("snapshot rights must stay in sandbox-system")
			}
			assertEdgeYAML(t, "snapshot RBAC", role["rules"], fmt.Sprintf(`[{apiGroups: [""], resources: [secrets], resourceNames: [sandbox-function-domains], verbs: [%s]}]`, r.verbs))
		}
	}
	const marked = `{"k8s:io.cilium.k8s.namespace.labels.proxcloud.io/tenant": "true", "k8s:io.cilium.k8s.namespace.labels.proxcloud.io/function-tenant": "true", "k8s:proxcloud.io/function-exposure": public}`
	assertEdgeYAML(t, "edge network policy", find(t, docs, "CiliumNetworkPolicy", publicProxy)["spec"], `
endpointSelector: {matchLabels: {app: sandbox-public-proxy}}
ingress:
- fromEntities: [all]
  toPorts: [{ports: [{port: "8443", protocol: TCP}]}]
- fromEntities: [host]
  toPorts: [{ports: [{port: "8081", protocol: TCP}]}]
egress:
- toEntities: [kube-apiserver]
  toPorts: [{ports: [{port: "6443", protocol: TCP}]}]
- toEndpoints: [{matchLabels: {"k8s:io.kubernetes.pod.namespace": kube-system, "k8s:k8s-app": kube-dns}}]
  toPorts:
  - ports: [{port: "53", protocol: ANY}]
    rules: {dns: [{matchName: portal.example.org}]}
- toFQDNs: [{matchName: portal.example.org}]
  toPorts: [{ports: [{port: "4443", protocol: TCP}]}]
- toEndpoints: [{matchLabels: `+marked+`}]
`)
	assertEdgeYAML(t, "public-marked function ingress", find(t, docs, "CiliumClusterwideNetworkPolicy", "sandbox-public-functions")["spec"], `
endpointSelector: {matchLabels: `+marked+`}
ingress:
- fromEndpoints:
  - matchLabels: {"k8s:io.kubernetes.pod.namespace": sandbox-system, "k8s:app": sandbox-public-proxy}
`)
	for _, tc := range []struct{ host, cidr string }{{"192.0.2.55", "192.0.2.55/32"}, {"[2001:db8::5]", "2001:db8::5/128"}} {
		docs := renderPublicEdge(t, "--set-string", "functions.wakeURL=https://"+tc.host+"/api/v1/internal/functions")
		policy := find(t, docs, "CiliumNetworkPolicy", publicProxy)
		egress := dig(policy, "spec", "egress").([]any)
		assertEdgeYAML(t, "portal IP rule", egress[2], fmt.Sprintf(`{toCIDR: [%q], toPorts: [{ports: [{port: "443", protocol: TCP}]}]}`, tc.cidr))
	}
}
