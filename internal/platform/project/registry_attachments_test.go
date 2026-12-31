package project

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestRegistryAttachmentScope(t *testing.T) {
	for _, x := range []struct {
		name string
		in   registryAttachmentScope
		want []string
	}{
		{"cluster", registryAttachmentScope{Scope: attachmentCluster}, []string{}},
		{"future names", registryAttachmentScope{Scope: attachmentNamespaces, Namespaces: []string{"z-future", "a", "a"}}, []string{"a", "z-future"}},
		{"63 characters", registryAttachmentScope{Scope: attachmentNamespaces, Namespaces: []string{strings.Repeat("z", 63)}}, []string{strings.Repeat("z", 63)}},
		{"unknown scope", registryAttachmentScope{Scope: "all"}, nil},
		{"cluster with names", registryAttachmentScope{Scope: attachmentCluster, Namespaces: []string{"shop"}}, nil},
		{"missing namespace", registryAttachmentScope{Scope: attachmentNamespaces}, nil},
		{"too many", registryAttachmentScope{Scope: attachmentNamespaces, Namespaces: slices.Repeat([]string{"shop"}, 101)}, nil},
		{"upper-case", registryAttachmentScope{Scope: attachmentNamespaces, Namespaces: []string{"Shop"}}, nil},
		{"path", registryAttachmentScope{Scope: attachmentNamespaces, Namespaces: []string{"a/shop"}}, nil},
		{"wildcard", registryAttachmentScope{Scope: attachmentNamespaces, Namespaces: []string{"*"}}, nil},
		{"hyphen", registryAttachmentScope{Scope: attachmentNamespaces, Namespaces: []string{"shop-"}}, nil},
		{"64 characters", registryAttachmentScope{Scope: attachmentNamespaces, Namespaces: []string{strings.Repeat("z", 64)}}, nil},
	} {
		t.Run(x.name, func(t *testing.T) {
			err := x.in.validate()
			if x.want == nil {
				var he *httpx.HTTPError
				if !errors.As(err, &he) {
					t.Fatalf("want a client error, got %v", err)
				}
			} else if err != nil || !reflect.DeepEqual(x.in.Namespaces, x.want) {
				t.Fatalf("normalized namespaces = %v, err %v; want %v", x.in.Namespaces, err, x.want)
			}
		})
	}
}

func TestRegistryAttachmentNamespaceGrant(t *testing.T) {
	used := time.Now()
	a := registryAttachment{ID: registryAttachmentID("registry", "service", "cluster"), ProjectID: "p1", ClusterProjectID: "p1",
		RegistryID: "registry", ServiceID: "service", RefID: "cluster", CreatedAt: used, CreatedBy: "creator", LastUsedAt: &used}
	tok := registryToken{ProjectID: "p1", ServiceID: "service", RefID: "cluster", Namespace: "future"}
	if a.permits(&tok, "registry") {
		t.Fatal("an empty grant must not authorize")
	}
	whole := registryAttachmentScope{Scope: attachmentCluster, Namespaces: []string{}}
	if !a.setScope(whole) || !a.permits(&tok, "registry") || a.setScope(whole) {
		t.Fatal("whole cluster should include future namespaces and repeat idempotently")
	}
	shop := registryAttachmentScope{Scope: attachmentNamespaces, Namespaces: []string{"shop"}}
	if !a.setScope(shop) || a.permits(&tok, "registry") {
		t.Fatal("replacing the scope must revoke namespaces left out")
	}
	tok.Namespace = "shop"
	if !a.permits(&tok, "registry") || a.permits(&tok, "other-registry") || a.setScope(shop) {
		t.Fatal("chosen namespace should be allowed only on the named registry")
	}
	for _, foreign := range []registryToken{
		{ProjectID: "p2", ServiceID: "service", RefID: "cluster", Namespace: "shop"},
		{ProjectID: "p1", ServiceID: "other", RefID: "cluster", Namespace: "shop"},
		{ProjectID: "p1", ServiceID: "service", RefID: "other", Namespace: "shop"},
	} {
		if a.permits(&foreign, "registry") {
			t.Fatalf("cross-project or cross-cluster grant: %+v", foreign)
		}
	}
	a.ClusterProjectID = "p2"
	if a.permits(&tok, "registry") || a.CreatedBy != "creator" || a.CreatedAt != used || a.LastUsedAt != &used {
		t.Fatal("scope edits must preserve provenance; a foreign cluster project must never authorize")
	}
}

func TestRegistryAttachmentViewUsesResourceID(t *testing.T) {
	cr := &cloud.CloudResource{ID: "row", ExternalID: "pc-c-1"}
	v := registryAttachmentViewOf(cr, registryAttachment{Scope: attachmentCluster})
	b, err := json.Marshal(v)
	if err != nil || string(b) != `{"scope":"cluster","namespaces":[],"clusterId":"row","clusterName":"pc-c-1","readyNodes":0,"totalNodes":0,"state":"unreachable"}` {
		t.Fatalf("attachment response: %s: %v", b, err)
	}
}

type identityRBACFake struct {
	role, binding map[string]any
	applied       []string
	onGet         func(string) error
	onApply       func(string, map[string]any) (saved map[string]any, err error)
}

func (f *identityRBACFake) GetClusterScoped(_ context.Context, group, version, plural, name string) (map[string]any, error) {
	if group != identityRBACGroup || version != "v1" || name != identityRBACName {
		return nil, errors.New("unexpected RBAC resource")
	}
	if f.onGet != nil {
		if err := f.onGet(plural); err != nil {
			return nil, err
		}
	}
	switch plural {
	case "clusterroles":
		return f.role, nil
	case "clusterrolebindings":
		return f.binding, nil
	default:
		return nil, errors.New("unexpected RBAC kind")
	}
}

func (f *identityRBACFake) ApplyClusterScoped(_ context.Context, group, version, plural string, obj map[string]any) error {
	if group != identityRBACGroup || version != "v1" || obj["apiVersion"] != group+"/"+version {
		return errors.New("unexpected apply target")
	}
	var err error
	if f.onApply != nil {
		obj, err = f.onApply(plural, obj)
	}
	f.applied = append(f.applied, plural)
	if obj == nil {
		return err
	}
	switch plural {
	case "clusterroles":
		f.role = obj
	case "clusterrolebindings":
		f.binding = obj
	default:
		return errors.New("unexpected RBAC kind")
	}
	return err
}

func TestRegistryAttachmentRepair(t *testing.T) {
	f := &identityRBACFake{}
	present := func(want bool) {
		t.Helper()
		if got, err := registryIdentityRulePresent(t.Context(), f); got != want || err != nil {
			t.Fatalf("present = %v, %v; want %v", got, err, want)
		}
	}
	present(false)
	if err := repairRegistryIdentityRule(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.applied, []string{"clusterroles", "clusterrolebindings"}) {
		t.Fatalf("unexpected writes: %v", f.applied)
	}
	if !reflect.DeepEqual(f.role["rules"], []any{map[string]any{"apiGroups": []any{""}, "resources": []any{registry.ClusterAudience}, "verbs": []any{"request-serviceaccounts-token-audience"}}}) ||
		!reflect.DeepEqual(f.binding["subjects"], []any{map[string]any{"apiGroup": identityRBACGroup, "kind": "Group", "name": "system:nodes"}}) {
		t.Fatal("repair did not write exactly the audience rule and node group binding")
	}
	present(true)
	if err := repairRegistryIdentityRule(t.Context(), f); err != nil || len(f.applied) != 2 {
		t.Fatalf("an already-correct rule must not be rewritten: writes %v, error %v", f.applied, err)
	}
	f.binding["roleRef"] = map[string]any{"name": "unrelated"}
	present(false)
	if err := repairRegistryIdentityRule(t.Context(), f); err == nil || len(f.applied) != 2 {
		t.Fatalf("expected conflict without overwriting unrelated binding: writes %v, error %v", f.applied, err)
	}
}

func TestRegistryAttachmentRepairResumesAfterInterruptedBinding(t *testing.T) {
	const role, binding = "clusterroles", "clusterrolebindings"
	f := &identityRBACFake{onApply: func(kind string, obj map[string]any) (map[string]any, error) {
		if kind == binding {
			return nil, errors.New("interrupted before binding was stored")
		}
		return obj, nil
	}}
	requireUnconfirmedRepair(t, repairRegistryIdentityRule(t.Context(), f))
	if f.role == nil || f.binding != nil || !slices.Equal(f.applied, []string{role, binding}) {
		t.Fatalf("want partial Repair, role present %t, binding present %t, writes %v", f.role != nil, f.binding != nil, f.applied)
	}
	f.onApply = nil
	if err := repairRegistryIdentityRule(t.Context(), f); err != nil || !slices.Equal(f.applied, []string{role, binding, binding}) {
		t.Fatalf("retry should write only the missing binding: writes %v, error %v", f.applied, err)
	}
}

func TestRegistryAttachmentRepairChecksObservedState(t *testing.T) {
	const role, binding = "clusterroles", "clusterrolebindings"
	for _, tc := range []struct {
		name, changed   string
		observationLost bool
		wantErr         bool
		writes          []string
	}{
		{"role response lost after storage", role, false, false, []string{role, binding}},
		{"binding response lost after storage", binding, false, false, []string{role, binding}},
		{"admission dropped role rules", role, false, true, []string{role}},
		{"admission dropped binding subjects", binding, false, true, []string{role, binding}},
		{"lost role read-back", role, true, true, []string{role}},
		{"lost final binding read-back", binding, true, true, []string{role, binding}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &identityRBACFake{}
			f.onApply = func(kind string, obj map[string]any) (map[string]any, error) {
				if kind != tc.changed || tc.observationLost {
					return obj, nil
				}
				if !tc.wantErr {
					return obj, errors.New("lost apply response")
				}
				// The API acknowledged the write but left a different stored object.
				replacement := map[string]any{}
				if kind == binding {
					replacement["roleRef"] = obj["roleRef"]
				}
				return replacement, nil
			}
			if tc.observationLost {
				f.onGet = func(kind string) error {
					if kind == tc.changed && slices.Contains(f.applied, kind) {
						return errors.New("read-back unavailable")
					}
					return nil
				}
			}
			err := repairRegistryIdentityRule(t.Context(), f)
			if tc.wantErr {
				requireUnconfirmedRepair(t, err)
			} else if err != nil {
				t.Fatalf("exact state should confirm a lost response: %v", err)
			}
			if !slices.Equal(f.applied, tc.writes) {
				t.Fatalf("unexpected writes %v, want %v", f.applied, tc.writes)
			}
		})
	}
}

func requireUnconfirmedRepair(t *testing.T, err error) {
	t.Helper()
	var he *httpx.HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusConflict || !strings.Contains(he.Msg, "Could not confirm") {
		t.Fatalf("want unconfirmed Repair conflict, got %v", err)
	}
}

func TestRegistryAttachmentReadyNodes(t *testing.T) {
	const first, second = "north.example.org", "south.example.org"
	node := func(status string, hosts ...string) map[string]any {
		labels := map[string]any{}
		for _, h := range hosts {
			labels[kamaji.RegistryIdentityNodeLabel(h)] = "1"
		}
		return map[string]any{
			"metadata": map[string]any{"labels": labels},
			"status":   map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": status}}},
		}
	}
	deleting := node("True", first, second)
	deleting["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-30T00:00:00Z"
	old, renewed := node("True", first), node("True", first, second)
	for _, tc := range []struct {
		name         string
		host         string
		nodes        []map[string]any
		ready, total int
	}{
		{"one registry", first, []map[string]any{old, node("False", first), node("True"), deleting}, 1, 3},
		// A second registry: the workers of the first are Ready, but their kubelet does not know the new host.
		{"second registry, old workers", second, []map[string]any{old, old}, 0, 2},
		{"second registry, new worker still starting", second, []map[string]any{old, node("False", first, second)}, 0, 2},
		{"second registry, half way", second, []map[string]any{old, renewed}, 1, 2},
		{"second registry, all replaced", second, []map[string]any{renewed, renewed, deleting}, 2, 2},
		{"first registry meanwhile", first, []map[string]any{old, renewed}, 2, 2},
	} {
		if ready, total := registryReadyNodeCounts(tc.nodes, tc.host); ready != tc.ready || total != tc.total {
			t.Errorf("%s: ready/total = %d/%d, want %d/%d", tc.name, ready, total, tc.ready, tc.total)
		}
	}
	for _, s := range []string{"v1.35.0", "1.36.8", "1.37.4"} {
		if supported, known := identityKubernetesVersion(s); !supported || !known {
			t.Errorf("version %s should support registry identity", s)
		}
	}
	if supported, known := identityKubernetesVersion("1.34.8"); supported || !known {
		t.Error("Kubernetes before 1.35 must be reported as too old")
	}
}
