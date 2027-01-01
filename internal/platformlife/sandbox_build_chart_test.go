package platformlife

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const (
	sandboxBuildChart = "../../deploy/charts/proxcloud-sandbox"
	// runtime033 and proxy033 are the builds chart 0.3.3 pins (72e78fcc), proxy027 the one of 0.2.7 to 0.3.2 (main 29fc9e89).
	runtime033 = "ghcr.io/mutex-solutions/proxcloud-sandbox-runtime:dev-72e78fc@sha256:377d0b0c48e50e28aab0d2c21c950b732382bbde059c1ccaf307286cfae5687a"
	proxy033   = "ghcr.io/mutex-solutions/proxcloud-sandbox-proxy:dev-72e78fc@sha256:19e8109f90987352ca704376377d78f43827005fcbd82ae8d787a38db0aac0d0"
	proxy027   = "ghcr.io/mutex-solutions/proxcloud-sandbox-proxy:dev-29fc9e8@sha256:cdbb5f3c788d81bdf82c6240fbcd24da92c4d27038370b1af86efde773bdc3f4"
)

// withController109 puts agent-sandbox v1.0.9 back into a render of chart 0.3.2 (v1.0.13): the image of the controller, the
// header of the vendored file and one optional field of the SandboxWarmPool CRD, which nothing of ours sets.
func withController109(t *testing.T, out []byte) []byte {
	t.Helper()
	for _, c := range [][2]string{
		{"agent-sandbox-controller:v1.0.13\n", "agent-sandbox-controller:v1.0.9\n"},
		{"agent-sandbox v1.0.13, vendored", "agent-sandbox v1.0.9, vendored"},
		{"/releases/download/v1.0.13/", "/releases/download/v1.0.9/"},
		{"(sha256 prefix 3d474efa7e5b5dae)", "(sha256 prefix 4bf9ee5558e9a663)"},
		{sandboxGraceField, ""},
	} {
		if bytes.Count(out, []byte(c[0])) != 1 {
			t.Fatalf("the render has %q %d times, want once", c[0], bytes.Count(out, []byte(c[0])))
		}
		out = bytes.Replace(out, []byte(c[0]), []byte(c[1]), 1)
	}
	return out
}

// systemTaintRule is what chart 0.3.3 adds to the rule on the tolerations of tenant and build pods.
const systemTaintRule = ` && t.key != "proxcloud.io/sandbox-system"`

// withTolerations032 takes the taint of the system nodes, which chart 0.3.3 refuses to tenant and build pods, out of the
// policies of a render again.
func withTolerations032(t *testing.T, out []byte) []byte {
	t.Helper()
	if !bytes.Contains(out, []byte(systemTaintRule)) {
		t.Fatal("no policy of the render refuses the taint of the system nodes")
	}
	return []byte(strings.NewReplacer(systemTaintRule, "",
		"yet), proxcloud.io/sandbox-system (the nodes of the platform's own pods) or every taint\n  # at once.", "yet) or every taint at once.",
		"tolerate proxcloud.io/unsecured, proxcloud.io/sandbox-system or every taint", "tolerate proxcloud.io/unsecured or every taint",
		"tolerate unsecured nodes, system nodes or every taint", "tolerate unsecured nodes or every taint").Replace(string(out)))
}

const sandboxGraceField = `              readinessGracePeriodSeconds:
                format: int32
                minimum: 30
                type: integer
`

func TestSandboxBuildChartOff(t *testing.T) {
	helm := helmBin(t)
	// Raw 0.2.8 renders (Helm v3.21.4). Only the runtime image and agent-sandbox differ since (0.3.2), and the proxy image and
	// the taint of the system nodes (0.3.3).
	for example, want := range map[string]string{
		"separate-functions": "865627474b4e6545eb71704c0c6b7c941d2aae90e3b5857da8fcda0d149e59dc",
		"separate":           "e35040de0164d7f19e827be3e90b07b573b560ae3c864d74380bb6777cdc45ee",
		"shared-functions":   "e549dc66ad8c984ff442e502eda6e7908ac0776568b6b17d052c5815f6c447f8",
		"shared":             "5f90871a2518aca903516aababfa79ce95feb78c98eb9dee3334ec45f627ee44",
	} {
		t.Run(example, func(t *testing.T) {
			for _, extra := range [][]string{nil, {"--is-upgrade", "--set", "builds.enabled=false,builds.registryAddress=ignored,builds.importWorkerImage=ignored"}} {
				out, err := sandboxBuildRender(helm, example, extra...)
				if err != nil {
					t.Fatalf("helm template: %v\n%s", err, out)
				}
				out = withTolerations032(t, withController109(t, out))
				out = []byte(strings.NewReplacer(runtime033, runtime025, proxy033, proxy027).Replace(string(out)))
				if got := fmt.Sprintf("%x", sha256.Sum256(out)); got != want {
					t.Errorf("disabled render differs from 0.2.8: got %s, want %s", got, want)
				}
			}
		})
	}
}

func sandboxBuildFlags() []string {
	return []string{"--set", "builds.enabled=true,builds.registryAddress=192.0.2.40,functions.builds.enabled=true," +
		"builds.importWorkerImage=ghcr.io/mutex-solutions/proxcloud-sandbox-import:dev-0123456@sha256:" + strings.Repeat("a", 64)}
}

// The moves from the published 0.3.0, 0.3.1 and 0.3.2 to the chart in the tree with the edge off: node-setup's runtime image, so its pods
// are replaced one machine at a time, sandbox-proxy's image, so its replicas are too, and from below 0.3.2 the agent-sandbox
// controller. No other pod is replaced. From 0.3.0, with builds on, the build namespace's policy gains its deny too. The
// policies refuse the taint of the system nodes (0.3.3). The plan says the same of the pods.
func TestSandboxChartMoveFrom030(t *testing.T) {
	helm := helmBin(t)
	on := sandboxBuildFlags()
	for from, digest := range map[string]string{
		"0.3.0": "sha256:39ad26f27f82b07a27285e23128122b575112a682e75cd35eb2586bc66895a4d",
		"0.3.1": "sha256:36a6da843af23b27ad9d97ad2cffab0c9206e418831076a040989d15a3e71f87",
		"0.3.2": "sha256:7bc45a63e94a9280d1162da8235247f5c44f630ceb819daea25de399b69eaadd",
	} {
		old := pinnedChart(t, Chart{Repo: "ghcr.io/mutex-solutions/charts", Name: "proxcloud-sandbox", Version: from, Digest: digest})
		for _, example := range []string{"shared", "shared-functions", "separate", "separate-functions"} {
			for _, extra := range [][]string{nil, on} {
				name := fmt.Sprintf("%s from %s (builds %v)", example, from, extra != nil)
				render := func(chart string) map[string]map[string]any {
					out, err := sandboxRenderOf(helm, chart, example, extra...)
					if err != nil {
						t.Fatalf("%s: helm template: %v\n%s", name, err, out)
					}
					if chart == sandboxBuildChart {
						out = withTolerations032(t, out)
						if from != "0.3.2" {
							out = withController109(t, out)
						}
					}
					objects := map[string]map[string]any{}
					for _, o := range yamlObjects(t, out) {
						objects[str(o, "kind")+"/"+str(o, "metadata", "name")] = o
					}
					return objects
				}
				was, is := render(old), render(sandboxBuildChart)
				sameButRuntime(t, name, runtime033, was, is)
				sameButProxyImage(t, name, was, is)
				if extra != nil && from == "0.3.0" {
					specs, _ := is["CiliumNetworkPolicy/build-egress"]["specs"].([]any)
					if len(specs) == 0 || specs[0].(map[string]any)["ingressDeny"] == nil {
						t.Fatalf("%s: no deny in the build namespace's policy: %v", name, specs)
					}
					delete(specs[0].(map[string]any), "ingressDeny")
				}
				if diff := differing(was, is); len(diff) != 0 {
					t.Errorf("%s: the move to 0.3.3 also changes %v", name, diff)
				}
			}
		}
	}
}

// Compare the full render, including every pod template, policy and grant. The chart
// puts no version metadata on these objects, so even the raw Helm output must match.
func TestSandboxChartMoveFrom033WithPublicEdgeOff(t *testing.T) {
	helm := helmBin(t)
	chart033 := Chart{Repo: "ghcr.io/mutex-solutions/charts", Name: "proxcloud-sandbox", Version: "0.3.3",
		Digest: "sha256:141c0b754fb1ed7f7d475f53c086ee297520d7dfcdf59de090a0e57936c6c235"}
	old := pinnedChart(t, chart033)
	render := func(t *testing.T, chart, example string, args ...string) []byte {
		t.Helper()
		out, err := sandboxRenderOf(helm, chart, example, args...)
		if err != nil {
			t.Fatalf("helm template %s: %v\n%s", example, err, out)
		}
		return out
	}
	compare := func(t *testing.T, chart string) {
		t.Helper()
		for _, example := range []string{"shared", "shared-functions", "separate", "separate-functions"} {
			for _, args := range [][]string{nil, sandboxBuildFlags()} {
				if !bytes.Equal(render(t, old, example, args...), render(t, chart, example, args...)) {
					t.Errorf("%s (builds %v): render differs from 0.3.3 with the public edge off", example, args != nil)
				}
			}
		}
	}
	t.Run("source", func(t *testing.T) { compare(t, sandboxBuildChart) })
	cur := functionsBOM(t)
	pin := cur.Feature(FeatureSandbox).Chart
	if pin == chart033 && strings.HasSuffix(cur.Release, "-dev") {
		t.Skip("sandbox 0.3.4 has no published pin in this BOM; the source comparison does not qualify the upgrade")
	}
	t.Run("published", func(t *testing.T) {
		if pin.Version != "0.3.4" || !sha256Digest.MatchString(pin.Digest) || pin.Digest == chart033.Digest {
			t.Fatalf("expected a published sandbox 0.3.4 pin, got %+v", pin)
		}
		candidate := pinnedChart(t, pin)
		compare(t, candidate)
		// Do not pass an image override: the published chart must supply the public proxy itself.
		const edge = "functions.publicEdge.domain=fn.example.org,functions.publicEdge.address=192.0.2.151,functions.publicEdge.tokenVersion=1"
		on := render(t, candidate, "shared-functions", "--set-string", edge)
		if !bytes.Equal(on, render(t, sandboxBuildChart, "shared-functions", "--set-string", edge)) {
			t.Fatal("the published public edge differs from the chart in the tree")
		}
		private := func(out []byte) map[string]map[string]any {
			objects := map[string]map[string]any{}
			for _, o := range yamlObjects(t, out) {
				if strings.HasPrefix(str(o, "metadata", "name"), "sandbox-proxy") {
					objects[objectKey(o)] = o
				}
			}
			return objects
		}
		if diff := differing(private(render(t, old, "shared-functions")), private(on)); len(diff) != 0 {
			t.Errorf("enabling the edge changes private proxy objects: %v", diff)
		}
		var public map[string]any
		for _, o := range yamlObjects(t, on) {
			if str(o, "kind") == "Deployment" && str(o, "metadata", "name") == "sandbox-public-proxy" {
				public = o
			}
		}
		containers, _ := podSpec(public)["containers"].([]any)
		if dig(public, "spec", "replicas") != 2 || len(containers) != 1 {
			t.Fatal("expected a separate two-replica public proxy Deployment")
		}
		if image, _ := dig(containers[0], "image").(string); image == proxy033 || !validWorkerImage(image, "proxcloud-sandbox-proxy") {
			t.Fatalf("unexpected public proxy pin: %s", image)
		}
		from := copyBOM(cur.BOM)
		from.Feature(FeatureSandbox).Chart = chart033
		for _, placement := range []string{SandboxShared, SandboxSeparate} {
			in := validInstallation(t)
			in.Spec.Sandbox, in.Status.Sandbox = &SandboxSpec{Placement: placement}, &SandboxStatus{Placement: placement}
			rows := in.featureRows(Classify(from, cur.BOM), cur.BOM)
			if len(rows) != 1 || rows[0].Class != ClassChart || rows[0].Name != FeatureSandbox || rollsSandboxProxy(rows[0]) || !strings.Contains(rows[0].Impact, "no pod is replaced") {
				t.Errorf("%s: expected a chart move alone, with no rollout: %+v", placement, rows)
			}
		}
	})
}

func sandboxBuildRender(helm, example string, extra ...string) ([]byte, error) {
	return sandboxRenderOf(helm, sandboxBuildChart, example, extra...)
}

// sandboxRenderOf renders a sandbox chart with the values of an example of the tree's chart.
func sandboxRenderOf(helm, chart, example string, extra ...string) ([]byte, error) {
	cmd := []string{"template", "sandbox", chart, "-n", "sandbox-system", "-f", sandboxBuildChart + "/examples/values-" + example + ".yaml"}
	return exec.Command(helm, append(cmd, extra...)...).CombinedOutput()
}

func TestSandboxBuildChart(t *testing.T) {
	helm := helmBin(t)
	const enabled = "builds.enabled=true,builds.registryAddress=192.0.2.40"
	worker := "ghcr.io/mutex-solutions/proxcloud-sandbox-import:dev-0123456@sha256:" + strings.Repeat("a", 64)
	for _, example := range []string{"shared", "shared-functions", "separate", "separate-functions"} {
		t.Run(example, func(t *testing.T) {
			out, err := sandboxBuildRender(helm, example, "--set", enabled+",builds.importWorkerImage="+worker)
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, out)
			}
			docs := yamlObjects(t, out)
			objects := map[string]map[string]any{}
			for _, o := range docs {
				objects[str(o, "kind")+"/"+str(o, "metadata", "name")] = o
			}
			check := func(obj string, want any, path ...string) {
				t.Helper()
				if got := dig(objects[obj], path...); !sameJSON(got, want) {
					t.Errorf("%s %v = %#v, want %#v", obj, path, got, want)
				}
			}
			check("Namespace/sbx-build", "sbx-build", "metadata", "name")
			check("Namespace/sbx-build", nil, "metadata", "labels", "proxcloud.io/tenant")
			check("ResourceQuota/builds", map[string]any{"pods": "40", "requests.cpu": "64", "requests.memory": "256Gi"}, "spec", "hard")
			check("PriorityClass/proxcloud-build", "Never", "preemptionPolicy")
			check("PriorityClass/proxcloud-build", false, "globalDefault")
			check("PriorityClass/proxcloud-build", -10, "value")
			check("Secret/sandbox-import-worker", worker, "stringData", "image")
			check("Secret/sandbox-import-worker", "sandbox-system", "metadata", "namespace")
			check("Role/proxcloud-import-worker", []any{map[string]any{"apiGroups": []string{""}, "resources": []string{"secrets"}, "resourceNames": []string{"sandbox-import-worker"}, "verbs": []string{"get"}}}, "rules")
			check("Role/proxcloud-builds", "sbx-build", "metadata", "namespace")
			check("Role/proxcloud-builds", []any{
				map[string]any{"apiGroups": []string{""}, "resources": []string{"pods", "configmaps"}, "verbs": []string{"get", "list", "watch", "create", "patch", "delete"}},
				map[string]any{"apiGroups": []string{""}, "resources": []string{"pods/log"}, "verbs": []string{"get"}},
				map[string]any{"apiGroups": []string{""}, "resources": []string{"secrets"}, "verbs": []string{"create", "patch"}},
				map[string]any{"apiGroups": []string{"cilium.io"}, "resources": []string{"ciliumnetworkpolicies"}, "resourceNames": []string{"build-egress"}, "verbs": []string{"get"}},
			}, "rules")
			for _, name := range []string{"proxcloud-builds", "proxcloud-import-worker"} {
				check("RoleBinding/"+name, []any{map[string]any{"kind": "ServiceAccount", "name": "proxcloud-sandbox", "namespace": "sandbox-system"}}, "subjects")
				check("RoleBinding/"+name, name, "roleRef", "name")
				check("RoleBinding/"+name, "Role", "roleRef", "kind")
			}
			checkSandboxBuildRBAC(t, docs, strings.HasSuffix(example, "-functions"))
			for _, policy := range []string{"proxcloud-build-pods", "proxcloud-function-objects", "proxcloud-build-fence", "proxcloud-sandbox-rolebindings"} {
				if policy == "proxcloud-build-fence" && strings.HasPrefix(example, "shared") {
					continue
				}
				check("ValidatingAdmissionPolicy/"+policy, "Fail", "spec", "failurePolicy")
				check("ValidatingAdmissionPolicyBinding/"+policy, []string{"Deny"}, "spec", "validationActions")
				check("ValidatingAdmissionPolicyBinding/"+policy, policy, "spec", "policyName")
			}
			check("ValidatingAdmissionPolicy/proxcloud-build-pods", "sbx-build", "spec", "matchConstraints", "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name")

			const policy = "CiliumNetworkPolicy/build-egress"
			check(policy, "sbx-build", "metadata", "namespace")
			peers := func(namespace, key, value, port, protocol string) any {
				return map[string]any{
					"toEndpoints": []any{map[string]any{"matchLabels": map[string]string{"k8s:io.kubernetes.pod.namespace": namespace, key: value}}},
					"toPorts":     []any{map[string]any{"ports": []any{map[string]string{"port": port, "protocol": protocol}}}},
				}
			}
			address := func(cidr, port, protocol string) any {
				return map[string]any{
					"toCIDR":  []string{cidr},
					"toPorts": []any{map[string]any{"ports": []any{map[string]string{"port": port, "protocol": protocol}}}},
				}
			}
			egress := []any{peers("kube-system", "k8s:k8s-app", "kube-dns", "53", "ANY"), address("192.0.2.40/32", "443", "TCP")}
			if strings.HasPrefix(example, "shared") {
				egress = append(egress, peers("registry", "k8s:app", "proxcloud-registry", "8443", "TCP"))
			}
			check(policy, []any{
				map[string]any{"endpointSelector": map[string]any{}, "ingress": []any{map[string]any{}}, "egress": egress,
					"egressDeny": []any{map[string]any{"toEntities": []string{"host", "remote-node", "kube-apiserver"}}, address("0.0.0.0/0", "25", "ANY")}},
				map[string]any{
					"endpointSelector": map[string]any{"matchExpressions": []any{map[string]any{"key": "k8s:proxcloud.io/sandbox-import", "operator": "NotIn", "values": []string{"true"}}}},
					"egress": []any{map[string]any{"toCIDRSet": []any{map[string]any{"cidr": "0.0.0.0/0", "except": []string{
						"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3", "192.0.2.40/32", "192.0.2.0/24",
					}}}}},
				},
			}, "specs")
		})
	}
	for _, example := range []string{"separate", "separate-functions"} {
		out, err := sandboxBuildRender(helm, example, "--is-upgrade", "--set", enabled)
		if err == nil {
			t.Errorf("%s upgrade enabled builds without existing build resources", example)
		} else if !bytes.Contains(out, []byte("builds.enabled must stay false on existing separate sites")) {
			t.Errorf("%s upgrade failed for the wrong reason: %v\n%s", example, err, out)
		}
	}
	withoutWorker, err := sandboxBuildRender(helm, "shared", "--is-upgrade", "--set", enabled)
	if err != nil || bytes.Contains(withoutWorker, []byte("sandbox-import-worker")) {
		t.Fatalf("optional worker without a pin: %v\n%s", err, withoutWorker)
	}
	for _, tc := range []struct{ values, message string }{
		{"builds.enabled=true", "builds.registryAddress is required"},
		{"builds.enabled=true,builds.registryAddress=198.51.100.0/24", "must be a unicast IPv4 address"},
		{"builds.enabled=true,builds.registryAddress=169.254.169.254", "must be a unicast IPv4 address"},
		{enabled + ",builds.importWorkerImage=example.org/sandbox-import:latest", "must pin the published sandbox import worker"},
	} {
		if out, err := sandboxBuildRender(helm, "shared", "--set", tc.values); err == nil || !bytes.Contains(out, []byte(tc.message)) {
			t.Errorf("invalid values %q: %v\n%s", tc.values, err, out)
		}
	}
}

func checkSandboxBuildRBAC(t *testing.T, docs []map[string]any, functions bool) {
	t.Helper()
	list := func(v any) []any { a, _ := v.([]any); return a }
	portal := map[string]any{"kind": "ServiceAccount", "name": "proxcloud-sandbox", "namespace": "sandbox-system"}
	grants := map[string][]any{}
	addBinding := func(binding map[string]any) {
		kind := str(binding, "kind")
		if kind != "RoleBinding" && kind != "ClusterRoleBinding" {
			return
		}
		if !slices.ContainsFunc(list(binding["subjects"]), func(s any) bool { return sameJSON(s, portal) }) {
			return
		}
		ns := str(binding, "metadata", "namespace") // Empty for a ClusterRoleBinding.
		for _, role := range docs {
			if str(role, "kind") != str(binding, "roleRef", "kind") || str(role, "metadata", "name") != str(binding, "roleRef", "name") {
				continue
			}
			if str(role, "kind") == "ClusterRole" || str(role, "metadata", "namespace") == ns {
				grants[ns] = append(grants[ns], list(role["rules"])...)
			}
		}
	}
	check := func(want bool, ns, verb, group, resource, name string) {
		t.Helper()
		matches := func(rule any, key, value string) bool {
			values := list(dig(rule, key))
			return slices.Contains(values, any(value)) || slices.Contains(values, any("*"))
		}
		allows := func(rule any) bool {
			names := list(dig(rule, "resourceNames"))
			return matches(rule, "verbs", verb) && matches(rule, "apiGroups", group) && matches(rule, "resources", resource) &&
				(len(names) == 0 || (name != "" && slices.Contains(names, any(name))))
		}
		if got := slices.ContainsFunc(grants[""], allows) || slices.ContainsFunc(grants[ns], allows); got != want {
			t.Errorf("portal %s %s/%s %q in %s: authorized=%t, want %t", verb, group, resource, name, ns, got, want)
		}
	}
	for _, doc := range docs {
		addBinding(doc)
	}
	const rbacGroup = "rbac.authorization.k8s.io"
	check(false, "sb-project", "bind", rbacGroup, "clusterroles", "other-role")
	if !functions {
		check(false, "fn-project", "bind", rbacGroup, "clusterroles", "proxcloud-function-namespace")
	}
	// Check bootstrap rights before modeling the resulting tenant RoleBindings.
	for ns, role := range map[string]string{"sb-project": "proxcloud-sandbox-namespace", "fn-project": "proxcloud-function-namespace"} {
		if ns == "fn-project" && !functions {
			continue
		}
		check(true, ns, "create", rbacGroup, "rolebindings", "")
		check(true, ns, "patch", rbacGroup, "rolebindings", "proxcloud-sandbox")
		check(true, ns, "bind", rbacGroup, "clusterroles", role)
		addBinding(map[string]any{
			"kind": "RoleBinding", "metadata": map[string]any{"namespace": ns},
			"roleRef":  map[string]any{"kind": "ClusterRole", "name": role},
			"subjects": []any{portal},
		})
	}
	for _, ns := range []string{"sb-project", "sbx-build", "fn-project"} {
		for _, verb := range []string{"create", "patch", "get", "list", "watch", "update", "delete", "deletecollection"} {
			check((ns != "fn-project" || functions) && (verb == "create" || verb == "patch"), ns, verb, "", "secrets", "sandbox-template-pull")
		}
	}
	check(true, "sb-project", "patch", "", "resourcequotas", "proxcloud-sandbox")
	check(true, "sb-project", "patch", "cilium.io", "ciliumnetworkpolicies", "fixture")
	check(true, "sb-project", "get", "", "pods/exec", "fixture")
	check(functions, "fn-project", "list", "apps", "deployments", "")
	check(true, "sbx-build", "get", "cilium.io", "ciliumnetworkpolicies", "build-egress")
	check(false, "sbx-build", "get", "cilium.io", "ciliumnetworkpolicies", "other-policy")
	for _, verb := range []string{"list", "watch", "create", "patch", "update", "delete"} {
		check(false, "sbx-build", verb, "cilium.io", "ciliumnetworkpolicies", "build-egress")
	}
	for _, verb := range []string{"get", "list", "create", "patch"} {
		check(false, "sbx-build", verb, "", "resourcequotas", "builds")
		check(false, "sbx-build", verb, "", "limitranges", "fixture")
		check(false, "sbx-build", verb, "apps", "deployments", "fixture")
		check(false, "sbx-build", verb, "agents.x-k8s.io", "sandboxes", "fixture")
	}
	check(false, "sbx-build", "get", "", "pods/exec", "fixture")
	check(false, "sbx-build", "create", "", "pods/exec", "fixture")
	// Only the bootstrap writes are authorized; admission restricts those to tenant namespaces.
	check(false, "sbx-build", "get", "rbac.authorization.k8s.io", "rolebindings", "proxcloud-builds")
	check(false, "sbx-build", "delete", "rbac.authorization.k8s.io", "rolebindings", "proxcloud-builds")
}
