package policy

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/utils/ptr"
)

const buildPolicyValues = "builds.enabled=true,builds.registryAddress=192.0.2.40"

func TestSandboxBuildPodCEL(t *testing.T) {
	v := compile(t, sandboxPoliciesOf(t, "shared", "--set", buildPolicyValues)["proxcloud-build-pods"])
	gvk := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	good := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "build-fixture", Namespace: "sbx-build"}, Spec: corev1.PodSpec{
		RuntimeClassName: ptr.To("gvisor"), AutomountServiceAccountToken: ptr.To(false),
		Containers: []corev1.Container{{Name: "build", Image: "example.test/fixture"}},
		Volumes: []corev1.Volume{
			{Name: "output", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "recipe", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}},
			{Name: "login", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "build-fixture-login"}}},
		},
	}}
	for _, tc := range []struct {
		message string
		change  func(*corev1.PodSpec)
	}{
		{"", func(s *corev1.PodSpec) {}},
		{"must use runtimeClassName gvisor", func(s *corev1.PodSpec) { s.RuntimeClassName = nil }},
		{"may not use host namespaces", func(s *corev1.PodSpec) { s.HostNetwork = true }},
		{"may not set nodeName", func(s *corev1.PodSpec) { s.NodeName = "fixture" }},
		{"may not tolerate unsecured nodes", func(s *corev1.PodSpec) {
			s.Tolerations = []corev1.Toleration{{Key: "proxcloud.io/unsecured", Operator: corev1.TolerationOpExists}}
		}},
		{"system nodes", func(s *corev1.PodSpec) {
			s.Tolerations = []corev1.Toleration{{Key: "proxcloud.io/sandbox-system", Operator: corev1.TolerationOpExists}}
		}},
		{"must disable service account token mounting", func(s *corev1.PodSpec) { s.AutomountServiceAccountToken = nil }},
		{"may use only emptyDir", func(s *corev1.PodSpec) {
			s.Volumes[0].VolumeSource = corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{}}
		}},
		{"may not be privileged or add capabilities", func(s *corev1.PodSpec) {
			s.InitContainers = []corev1.Container{{Name: "init", SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)}}}
		}},
		{"may not use hostPort", func(s *corev1.PodSpec) {
			s.Containers[0].Ports = []corev1.ContainerPort{{HostPort: 8080, ContainerPort: 8080}}
		}},
		{"may not claim cluster devices", func(s *corev1.PodSpec) {
			s.Containers[0].Resources.Limits = corev1.ResourceList{"example.test/device": resource.MustParse("1")}
		}},
	} {
		t.Run(tc.message, func(t *testing.T) {
			pod := good.DeepCopy()
			tc.change(&pod.Spec)
			allow, message := decideSbx(t, v, sbxRequest{op: admission.Create, gvk: gvk, resource: "pods", ns: pod.Namespace, name: pod.Name, user: sbxPortal, obj: pod})
			if allow != (tc.message == "") || !strings.Contains(message, tc.message) {
				t.Fatalf("admitted=%t, message=%q, want denial %q unless empty", allow, message, tc.message)
			}
		})
	}
}

func TestSandboxBuildSecretCEL(t *testing.T) {
	for _, example := range []string{"shared", "shared-functions", "separate", "separate-functions"} {
		t.Run(example, func(t *testing.T) {
			v := compile(t, sandboxPoliciesOf(t, example, "--set", buildPolicyValues)["proxcloud-function-objects"])
			for _, tc := range []struct {
				ns, name string
				kind     corev1.SecretType
				tenant   bool
				owner    string
				allow    bool
			}{
				{"sb-project", "sandbox-template-pull", corev1.SecretTypeDockerConfigJson, true, "", true},
				{"sb-project", "sandbox-template-pull", corev1.SecretTypeDockerConfigJson, false, "", false},
				{"sb-project", "different", corev1.SecretTypeDockerConfigJson, true, "", false},
				{"sb-project", "sandbox-template-pull", corev1.SecretTypeServiceAccountToken, true, "", false},
				{"sbx-build", "build-fixture-login", corev1.SecretTypeDockerConfigJson, false, "build-fixture", true},
				{"sbx-build", "build-fixture-login", corev1.SecretTypeDockerConfigJson, false, "other-pod", false},
				{"sbx-build", "build-fixture-login", corev1.SecretTypeDockerConfigJson, false, "", false},
				{"sbx-build", "build-fixture-login", corev1.SecretTypeOpaque, false, "build-fixture", false},
				{"sandbox-system", "sandbox-import-worker", corev1.SecretTypeDockerConfigJson, false, "build-fixture", false},
				{"fn-project", "environment", corev1.SecretTypeOpaque, true, "", strings.HasSuffix(example, "-functions")},
			} {
				s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: tc.ns}, Type: tc.kind}
				if tc.owner != "" {
					s.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: tc.owner, UID: "fixture-uid"}}
				}
				var labels map[string]string
				if tc.tenant {
					labels = tenantLabels
				}
				r := sbxRequest{op: admission.Create, gvk: schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, resource: "secrets", ns: tc.ns, nsLabels: labels, name: tc.name, user: sbxPortal, obj: s}
				if got, msg := decideSbx(t, v, r); got != tc.allow {
					t.Errorf("%+v: admitted=%t (%s), want %t", tc, got, msg, tc.allow)
				}
			}
		})
	}
}

// What the registry's account sync may write on a cluster the installer built (deploy/sandbox-cluster/registry.yaml).
func TestRegistrySyncSecretCEL(t *testing.T) {
	v := compile(t, policyIn(t, "../../deploy/sandbox-cluster/registry.yaml"))
	for _, tc := range []struct {
		ns, name string
		kind     corev1.SecretType
		allow    bool
	}{
		{"sb-a1", "sandbox-template-pull", corev1.SecretTypeDockerConfigJson, true},
		{"sbx-build", "registry-build-a1", corev1.SecretTypeDockerConfigJson, true},
		{"sbx-build", "registry-import-pull-a1", corev1.SecretTypeDockerConfigJson, true},
		{"sbx-build", "sandbox-registry-nodes", corev1.SecretTypeDockerConfigJson, true},
		{"sbx-build", "registry-import-pull-a1", corev1.SecretTypeServiceAccountToken, false},
		{"sbx-build", "registry-import-pull-", corev1.SecretTypeDockerConfigJson, false},
		{"sbx-build", "build-b1-base", corev1.SecretTypeDockerConfigJson, false},
		{"sb-a1", "registry-import-pull-a1", corev1.SecretTypeDockerConfigJson, false},
		{"kube-system", "registry-import-pull-a1", corev1.SecretTypeDockerConfigJson, false},
	} {
		s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: tc.ns}, Type: tc.kind}
		r := sbxRequest{op: admission.Create, gvk: schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, resource: "secrets", ns: tc.ns, name: tc.name, user: "system:serviceaccount:sandbox-system:sandbox-registry-users", obj: s}
		if got, msg := decideSbx(t, v, r); got != tc.allow {
			t.Errorf("%+v: admitted=%t (%s)", tc, got, msg)
		}
	}
}

func TestSandboxBuildFenceCEL(t *testing.T) {
	const controller = "system:serviceaccount:kube-system:namespace-controller"
	for _, example := range []string{"separate", "separate-functions"} {
		t.Run(example, func(t *testing.T) {
			p := sandboxPoliciesOf(t, example, "--set", buildPolicyValues)["proxcloud-build-fence"]
			if p == nil || p.Spec.MatchConstraints == nil {
				t.Fatal("missing build fence match constraints")
			}
			v := compile(t, p)
			for _, tc := range []struct {
				gvk                   schema.GroupVersionKind
				resource, subresource string
				ops                   []admission.Operation
			}{
				{schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, "namespaces", "", []admission.Operation{admission.Create, admission.Update, admission.Delete}},
				{schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}, "ciliumnetworkpolicies", "", []admission.Operation{admission.Create, admission.Update, admission.Delete}},
				{schema.GroupVersionKind{Version: "v1", Kind: "PodExecOptions"}, "pods", "exec", []admission.Operation{admission.Connect}},
			} {
				for _, op := range tc.ops {
					for _, ns := range []string{"sb-project", "sbx-build"} {
						for _, actor := range []string{sbxPortal, controller} {
							r := sbxRequest{op: op, gvk: tc.gvk, resource: tc.resource, subresource: tc.subresource, ns: ns, name: "fixture", user: actor}
							if tc.resource == "namespaces" {
								r.ns, r.name = "", ns
							}
							attr := admission.NewAttributesRecord(nil, nil, r.gvk, r.ns, r.name,
								r.gvk.GroupVersion().WithResource(r.resource), r.subresource, r.op, nil, false, &user.DefaultInfo{Name: actor})
							matched := false
							for _, rule := range p.Spec.MatchConstraints.ResourceRules {
								m := rules.Matcher{Rule: rule.RuleWithOperations, Attr: attr}
								matched = matched || m.Matches()
							}
							if !matched {
								t.Errorf("%s %s/%s in %s is not covered by the build fence", op, tc.resource, tc.subresource, ns)
								continue
							}
							deny := ns == "sbx-build" && actor == sbxPortal
							ok, msg := decideSbx(t, v, r)
							if ok == deny || (deny && !strings.Contains(msg, "may not change the build fence")) {
								t.Errorf("%s %s/%s in %s as %s: admitted=%t (%s), want %t", op, tc.resource, tc.subresource, ns, actor, ok, msg, !deny)
							}
						}
					}
				}
			}
		})
	}
}
