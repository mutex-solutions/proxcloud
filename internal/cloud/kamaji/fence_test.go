package kamaji

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

const platformEtcd = "https://kamaji-etcd-0.kamaji-etcd.kamaji-system.svc.cluster.local:2379,https://kamaji-etcd-1.kamaji-etcd.kamaji-system.svc.cluster.local:2379"

func planePod(ns, stores string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"namespace": ns, "labels": map[string]any{labelControlPlane: "c-kamaji-cp"}},
		"spec": map[string]any{"containers": []any{
			map[string]any{"name": "konnectivity-server", "args": []any{"--etcd-servers=https://192.0.2.1:1"}},
			map[string]any{"name": "kube-apiserver", "command": []any{"kube-apiserver"}, "args": []any{"--v=0", "--etcd-servers=" + stores}},
		}},
	}
}

func fenced(api *fakeAPI) *Service {
	s := NewWithAPI(api, Config{ArgoNamespace: "argocd"}, "k8s")
	s.EgressSite = func(context.Context) (EgressSite, error) {
		return EgressSite{Blocked: []string{"198.18.7.0/24", "203.0.113.9", "8.8.4.0/24", "2001:db8::/32", "0.0.0.0/0"},
			SignIn: []netip.AddrPort{netip.MustParseAddrPort("10.1.2.3:8443")}}, nil
	}
	return s
}

func clusterApp(project, cluster string) map[string]any {
	return map[string]any{"metadata": map[string]any{"name": cluster, "namespace": "argocd",
		"labels": map[string]any{LabelProject: project, LabelService: "k8s", LabelManagedBy: ManagedByValue}}}
}

// reaches evaluates the policy as the CNI does for an address outside the platform cluster.
func reaches(t *testing.T, np map[string]any, addr string, port int) bool {
	t.Helper()
	a := netip.MustParseAddr(addr)
	for _, r := range dig(np, "spec", "egress").([]any) {
		rule := r.(map[string]any)
		ports, _ := rule["ports"].([]any)
		open := len(ports) == 0
		for _, p := range ports {
			open = open || p.(map[string]any)["port"] == port
		}
		for _, to := range rule["to"].([]any) {
			block, ok := to.(map[string]any)["ipBlock"].(map[string]any)
			if !ok || !open || !netip.MustParsePrefix(block["cidr"].(string)).Contains(a) {
				continue
			}
			out := false
			except, _ := block["except"].([]any)
			for _, e := range except {
				out = out || netip.MustParsePrefix(e.(string)).Contains(a)
			}
			if !out {
				return true
			}
		}
	}
	return false
}

// Every project with a cluster gets the fence at the sync: its data store, DNS, its own API servers, the sign-in and the
// internet, and nothing of the site.
func TestSyncControlPlaneFence(t *testing.T) {
	api := newFakeAPI()
	api.apps["argocd/a"], api.apps["argocd/b"] = clusterApp("p1", "a"), clusterApp("p2", "b")
	api.pods = []map[string]any{planePod("pc-p1", platformEtcd), planePod("pc-p2", "https://198.51.100.7:2390"),
		planePod("other-tool", "http://127.0.0.1:2379")}
	s := fenced(api)
	if note := s.FenceNote(t.Context()); !strings.Contains(note, "namespace pc-p1 has no NetworkPolicy "+ControlPlaneFenceName) {
		t.Fatalf("note before the sync = %q", note)
	}
	if err := s.SyncControlPlaneFence(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(api.policies) != 2 || s.FenceNote(t.Context()) != "" {
		t.Fatalf("policies %v, note %q", api.policies, s.FenceNote(t.Context()))
	}
	np := api.policies["pc-p1/"+ControlPlaneFenceName]
	planes := map[string]any{"matchExpressions": []any{map[string]any{"key": "kamaji.clastix.io/name", "operator": "Exists"}}}
	if spec := np["spec"].(map[string]any); !reflect.DeepEqual(spec["podSelector"], planes) || !reflect.DeepEqual(spec["policyTypes"], []any{"Egress"}) {
		t.Errorf("selects %v, types %v: the control planes alone, and no rule for what comes in", spec["podSelector"], spec["policyTypes"])
	}
	for addr, port := range map[string]int{"10.201.0.4": 8006, "172.30.152.33": 2379, "192.168.1.1": 22, "169.254.169.254": 80, "127.0.0.1": 443,
		"100.64.0.1": 443, "224.0.0.1": 443, "10.96.0.1": 443, "203.0.113.9": 443, "8.8.4.4": 443, "10.1.2.3": 22, "2606:4700::1111": 443, "fd00::1": 443, "198.51.100.7": 443} {
		if reaches(t, np, addr, port) {
			t.Errorf("%s port %d is open", addr, port)
		}
	}
	for addr, port := range map[string]int{"1.1.1.1": 443, "8.8.8.8": 9443, "10.1.2.3": 8443, "198.51.100.7": 2390} {
		if !reaches(t, np, addr, port) {
			t.Errorf("%s port %d is closed", addr, port)
		}
	}
	// What the platform cluster runs is named by its namespace: DNS and the etcd of the control planes, each on its port.
	b, _ := json.Marshal(np)
	for _, want := range []string{
		`{"ports":[{"port":53,"protocol":"UDP"},{"port":53,"protocol":"TCP"}],"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}]}`,
		`{"ports":[{"port":2379,"protocol":"TCP"}],"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kamaji-system"}}}]}`,
		`{"ports":[{"port":6443,"protocol":"TCP"}],"to":[{"podSelector":{"matchExpressions":[{"key":"kamaji.clastix.io/name","operator":"Exists"}]}}]}`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no rule %s in\n%s", want, b)
		}
	}
	if n := strings.Count(string(b), "namespaceSelector"); n != 2 {
		t.Errorf("%d namespaces are open, want 2", n)
	}
}

// A namespace is fenced before its first control plane starts, also on a platform that runs none yet.
func TestNewNamespaceIsFenced(t *testing.T) {
	api := newFakeAPI()
	api.pods = []map[string]any{{"metadata": map[string]any{"namespace": "kamaji-system", "labels": map[string]any{"app.kubernetes.io/name": "kamaji-etcd"}}}}
	if err := fenced(api).EnsureProjectNamespace(t.Context(), "p1"); err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(api.policies["pc-p1/"+ControlPlaneFenceName]); !strings.Contains(string(b), `"kamaji-system"`) {
		t.Errorf("policy = %s", b)
	}
}

// Where the fence would cut a control plane off from its data, or the portal may not write it, a cluster is made as before
// and the provider's page says so. Any other failure stops the create: it is tried again.
func TestFenceThatCannotBeWritten(t *testing.T) {
	forbidden, away := &kamajik8s.APIError{Status: http.StatusForbidden}, errors.New("away")
	for name, tc := range map[string]struct {
		change func(*fakeAPI)
		create error
		note   string
	}{
		"a store behind a proxy in the pod": {change: func(f *fakeAPI) { f.pods = []map[string]any{planePod("pc-p1", "http://127.0.0.1:2379")} }, note: "127.0.0.1"},
		"a store by an outside name":        {change: func(f *fakeAPI) { f.pods = []map[string]any{planePod("pc-p1", "https://etcd.example.com:2379")} }, note: "etcd.example.com"},
		"no store in sight":                 {change: func(f *fakeAPI) { f.pods = nil }, note: "no kamaji-etcd runs yet"},
		"pods may not be read":              {change: func(f *fakeAPI) { f.podsErr = forbidden }, note: "deploy/mgmt-cluster/egress-rbac.yaml"},
		"policies may not be written":       {change: func(f *fakeAPI) { f.npErr = map[string]error{"pc-p1": forbidden} }, note: "deploy/mgmt-cluster/egress-rbac.yaml"},
		"the cluster is away":               {change: func(f *fakeAPI) { f.podsErr = away }, create: away},
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI()
			api.apps["argocd/a"] = clusterApp("p1", "a")
			api.pods = []map[string]any{planePod("pc-p1", platformEtcd)}
			tc.change(api)
			s := fenced(api)
			if err := s.EnsureProjectNamespace(t.Context(), "p1"); !errors.Is(err, tc.create) || (err == nil) != (tc.create == nil) {
				t.Errorf("create: %v, want %v", err, tc.create)
			}
			if err := s.SyncControlPlaneFence(t.Context()); err == nil {
				t.Error("the sync says nothing")
			}
			if note := s.FenceNote(t.Context()); !strings.Contains(note, tc.note) || (note == "") != (tc.note == "") {
				t.Errorf("note = %q, want %q", note, tc.note)
			}
			if len(api.policies) != 0 {
				t.Errorf("written: %v", api.policies)
			}
		})
	}
	// One project that refuses does not keep the others open.
	api := newFakeAPI()
	api.apps["argocd/a"], api.apps["argocd/b"] = clusterApp("p1", "a"), clusterApp("p2", "b")
	api.pods, api.npErr = []map[string]any{planePod("pc-p1", platformEtcd)}, map[string]error{"pc-p1": away}
	if err := fenced(api).SyncControlPlaneFence(t.Context()); !errors.Is(err, away) || api.policies["pc-p2/"+ControlPlaneFenceName] == nil {
		t.Errorf("err %v, policies %v", err, api.policies)
	}
}
