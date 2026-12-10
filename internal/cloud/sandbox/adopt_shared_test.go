package sandbox

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// PrepullRole is the chart's Role, and its RoleBinding, that lets the portal's identity list the pods of the release
// namespace in mode shared (deploy/charts/proxcloud-sandbox/templates/identities.yaml, chart 0.2.3).
const prepullRole = "proxcloud-sandbox-prepull"

// portalMayListPods reads a render of the chart as the API server's authorizer would for one question: may the
// portal's identity list pods in ns? Yes through its ClusterRole (bound cluster-wide by the chart), or through a Role
// of ns that a RoleBinding of ns gives to it.
func portalMayListPods(t *testing.T, docs []map[string]any, ns string) bool {
	t.Helper()
	lists := func(role map[string]any) bool {
		rs, _ := role["rules"].([]any)
		return slices.ContainsFunc(rs, func(r any) bool {
			m := r.(map[string]any)
			return slices.Contains(m["apiGroups"].([]any), any("")) && slices.Contains(m["resources"].([]any), any("pods")) &&
				slices.Contains(m["verbs"].([]any), any("list")) && m["resourceNames"] == nil
		})
	}
	if lists(find(t, docs, "ClusterRole", SharedAccount)) {
		return true
	}
	self := map[string]any{"kind": "ServiceAccount", "name": SharedAccount, "namespace": SharedAccountNS}
	for _, d := range docs {
		if d["kind"] != "RoleBinding" || digStr(d, "metadata", "namespace") != ns || digStr(d, "roleRef", "kind") != "Role" {
			continue
		}
		subjects, _ := d["subjects"].([]any)
		if !slices.ContainsFunc(subjects, func(s any) bool { return reflect.DeepEqual(s, self) }) {
			continue
		}
		for _, r := range docs {
			if r["kind"] == "Role" && digStr(r, "metadata", "namespace") == ns && digStr(r, "metadata", "name") == digStr(d, "roleRef", "name") && lists(r) {
				return true
			}
		}
	}
	return false
}

// The rule itself, from helm's render. Shared, with functions and without: one Role in the release namespace with one
// rule, a list of pods (no get, no watch, no subresource, no write, no Secret), bound there to the portal's identity
// and to nobody else. Separate: no such object, because the identity's cluster-wide rules hold the pod read.
func TestSandboxChartPrepullRead(t *testing.T) {
	for _, mode := range []string{"shared", "shared-functions"} {
		docs := yamlDocs(t, renderSandboxChart(t, mode))
		role, rb := find(t, docs, "Role", prepullRole), find(t, docs, "RoleBinding", prepullRole)
		want := []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"pods"}, "verbs": []any{"list"}}}
		if !reflect.DeepEqual(role["rules"], want) || digStr(role, "metadata", "namespace") != SharedAccountNS {
			t.Errorf("%s: Role %s in %s grants %v, want a list of pods in %s alone", mode, prepullRole, digStr(role, "metadata", "namespace"), role["rules"], SharedAccountNS)
		}
		if !reflect.DeepEqual(rb["roleRef"], map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": prepullRole}) ||
			digStr(rb, "metadata", "namespace") != SharedAccountNS ||
			!reflect.DeepEqual(rb["subjects"], []any{map[string]any{"kind": "ServiceAccount", "name": SharedAccount, "namespace": SharedAccountNS}}) {
			t.Errorf("%s: RoleBinding %s: %v to %v", mode, prepullRole, rb["roleRef"], rb["subjects"])
		}
		if !portalMayListPods(t, docs, PrepullNamespace) || portalMayListPods(t, docs, "kube-system") {
			t.Errorf("%s: the identity must list pods in %s and in no other namespace the chart binds", mode, PrepullNamespace)
		}
	}
	for _, mode := range []string{"separate", "separate-functions"} {
		docs := yamlDocs(t, renderSandboxChart(t, mode))
		for _, d := range docs {
			if digStr(d, "metadata", "name") == prepullRole {
				t.Errorf("%s: a %v %s renders", mode, d["kind"], prepullRole)
			}
		}
		if !portalMayListPods(t, docs, PrepullNamespace) {
			t.Errorf("%s: the identity's cluster-wide rules no longer hold the pod list image adoption makes", mode)
		}
	}
}

// Image adoption on a shared cluster, with the API server answering by the chart's render (the golden, which
// TestSandboxChartGolden keeps equal to helm's output). With the render as it is the read passes and the template is
// ready to move. With the render chart 0.2.2 gave (the same without the Role's binding) the read is refused, which is
// what a platform with placement shared answered every five minutes: no template moved there.
func TestAdoptionOnASharedCluster(t *testing.T) {
	raw, err := os.ReadFile("testdata/chart-shared.golden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	docs := yamlDocs(t, string(raw))
	chart022 := slices.DeleteFunc(slices.Clone(docs), func(d map[string]any) bool { return digStr(d, "metadata", "name") == prepullRole })
	if len(chart022) != len(docs)-2 {
		t.Fatalf("the render has %d documents named %s, want the Role and its RoleBinding", len(docs)-len(chart022), prepullRole)
	}
	const (
		old = "ghcr.io/mutex-solutions/sandbox-base:a@sha256:111"
		neu = "ghcr.io/mutex-solutions/sandbox-base:b@sha256:222"
	)
	adopt := func(render []map[string]any) ([]Adoption, *sharedRBAC, error) {
		api := newSharedAPI()
		api.prepullRead = portalMayListPods(t, render, PrepullNamespace)
		api.nodes = []map[string]any{{"metadata": map[string]any{"name": "n1"}, "status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}}
		api.core["pods/"+PrepullNamespace+"/template-prepull-x"] = prepullPod("n1", "Running", map[string]string{"p0": neu}, map[string]string{"p0": "ghcr.io/mutex-solutions/sandbox-base@sha256:222"})
		cfg := testConfig()
		cfg.Shared = true
		cfg.Templates = map[string]Template{"base": {Image: old}}
		got, err := NewWithAPI(api, cfg, "svc").TemplateAdoptions(context.Background())
		return got, api, err
	}

	got, api, err := adopt(docs)
	if err != nil || len(api.refused) != 0 {
		t.Fatalf("with the chart's Role the read of the prepull pods is refused: %v %v", err, api.refused)
	}
	if want := []Adoption{{Template: "base", From: old, To: neu, Pulled: 1, Total: 1, Ready: true}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("adoptions = %+v, want %+v", got, want)
	}

	got, api, err = adopt(chart022)
	var refused *kamajik8s.APIError
	if !errors.As(err, &refused) || refused.Status != 403 || len(got) != 0 || !slices.Equal(api.refused, []string{"list pods in " + PrepullNamespace}) {
		t.Fatalf("without the Role: %+v, %v, refused %v; want the one 403 on the pod list of %s", got, err, api.refused, PrepullNamespace)
	}
}
