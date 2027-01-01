package kamaji

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

const apiAddress = "203.0.113.9"

// planesAPI holds TenantControlPlanes and takes patches of their KamajiControlPlanes, as the Cluster API provider does.
type planesAPI struct {
	*fakeAPI
	tcps    []map[string]any
	listErr error
	old     bool // a provider that does not know the field
	patches map[string]map[string]any
}

func (f *planesAPI) ListCRsAllNamespaces(_ context.Context, group, _, plural, _ string) ([]map[string]any, error) {
	if group != "kamaji.clastix.io" || plural != "tenantcontrolplanes" {
		return nil, errors.New("wrong list")
	}
	return f.tcps, f.listErr
}

func (f *planesAPI) MergePatchCR(_ context.Context, group, version, plural, ns, name string, patch map[string]any) (map[string]any, error) {
	if group != "controlplane.cluster.x-k8s.io" || version != "v1alpha2" || plural != "kamajicontrolplanes" {
		return nil, errors.New("wrong merge patch target")
	}
	f.patches[ns+"/"+name] = patch
	if f.patchErr != nil || f.old {
		return map[string]any{}, f.patchErr
	}
	for _, tcp := range f.tcps {
		if digStr(tcp, "metadata", "namespace") == ns && digStr(tcp, "metadata", "name") == name {
			maps.Copy(dig(tcp, "spec", "networkProfile").(map[string]any), dig(patch, "spec", "network").(map[string]any))
		}
	}
	return patch, nil
}

func controlPlane(ns, name, endpoint, advertised string, ranges ...any) map[string]any {
	network := map[string]any{apiSourceRanges: ranges}
	if advertised != "" {
		network["advertiseAddress"] = advertised
	}
	return map[string]any{
		"metadata": map[string]any{"namespace": ns, "name": name, "ownerReferences": []any{map[string]any{"kind": "KamajiControlPlane", "name": name, "uid": "uid-" + name}}},
		"spec":     map[string]any{"networkProfile": network},
		"status":   map[string]any{"controlPlaneEndpoint": endpoint},
	}
}

// controllerAccessAPI holds restricted clusters of project p1, by id.
func controllerAccessAPI(t *testing.T, ids ...string) (*planesAPI, *Service) {
	t.Helper()
	api, cfg := &planesAPI{fakeAPI: newFakeAPI(), patches: map[string]map[string]any{}}, testCfg()
	for _, id := range ids {
		spec := testSpec()
		spec.ID, spec.ProjectID, spec.AllowedCIDRs, spec.PlatformCIDRs = id, "p1", []string{"192.0.2.10/32"}, []string{"192.0.2.20/32"}
		api.apps[cfg.ArgoNamespace+"/"+id] = jsonCopy(BuildApplication(cfg, spec, "svc-1", "0.3.3", BuildValues(cfg, spec)))
		api.tcps = append(api.tcps, controlPlane("pc-p1", ControlPlaneName(id), apiAddress+":6443", "", "192.0.2.10/32", "192.0.2.20/32"))
	}
	return api, NewWithAPI(api, cfg, "svc-1")
}

func TestAddressToAdvertise(t *testing.T) {
	const endpoint = apiAddress + ":6443"
	for name, tt := range map[string]struct {
		tcp  map[string]any
		want string
	}{
		"restricted":                     {controlPlane("n", "c", endpoint, "", "192.0.2.10/32"), apiAddress},
		"IPv6":                           {controlPlane("n", "c", "[2001:db8::9]:6443", "", "2001:db8:1::/64"), "2001:db8::9"},
		"settled":                        {controlPlane("n", "c", endpoint, apiAddress, "192.0.2.10/32"), ""},
		"open":                           {controlPlane("n", "c", endpoint, ""), ""},
		"list cleared":                   {controlPlane("n", "c", endpoint, "", openRange), ""},
		"no address yet":                 {controlPlane("n", "c", "", "", "192.0.2.10/32"), ""},
		"a name":                         {controlPlane("n", "c", "api.example.com:6443", "", "192.0.2.10/32"), ""},
		"another address":                {controlPlane("n", "c", endpoint, "203.0.113.1", "192.0.2.10/32"), apiAddress},
		"another address, open now":      {controlPlane("n", "c", endpoint, "203.0.113.1", openRange), apiAddress},
		"another address, away now":      {controlPlane("n", "c", "", "203.0.113.1", "192.0.2.10/32"), ""},
		"a control plane with no status": {map[string]any{"spec": map[string]any{}}, ""},
	} {
		if got := addressToAdvertise(tt.tcp); got != tt.want {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
}

func TestSyncControllerAccess(t *testing.T) {
	api, s := controllerAccessAPI(t, "pc-c-restricted", "pc-c-gone", "pc-c-open")
	api.apps["argocd/pc-c-gone"]["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-31T00:00:00Z"
	api.tcps[2] = controlPlane("pc-p1", ControlPlaneName("pc-c-open"), apiAddress+":6443", "")
	// Not clusters of this provider, in the same namespace and in another.
	api.tcps = append(api.tcps, controlPlane("pc-p1", "other-kamaji-cp", apiAddress+":6443", "", "192.0.2.10/32"),
		controlPlane("other", ControlPlaneName("pc-c-restricted"), apiAddress+":6443", "", "192.0.2.10/32"))
	before := jsonCopy(api.apps["argocd/pc-c-restricted"])
	if err := s.SyncControllerAccess(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Nothing but the address the API has. With an annotation of Kamaji's kubeconfig key in here, or an address that is not
	// the load balancer's, Kamaji writes into cluster-info what no worker can join by.
	want := map[string]map[string]any{"pc-p1/pc-c-restricted-kamaji-cp": {
		"metadata": map[string]any{"uid": "uid-pc-c-restricted-kamaji-cp"},
		"spec":     map[string]any{"network": map[string]any{"advertiseAddress": apiAddress}},
	}}
	if !reflect.DeepEqual(api.patches, want) {
		t.Errorf("patches = %v, want %v", api.patches, want)
	}
	// No source range, chart pin or worker changed, and the customer sees the list as before.
	if !reflect.DeepEqual(before, jsonCopy(api.apps["argocd/pc-c-restricted"])) {
		t.Error("the Application of a cluster changed")
	}
	c := clusterData(api.apps["argocd/pc-c-restricted"], nil, nil)["cluster"].(map[string]any)
	if !reflect.DeepEqual(c["allowed_cidrs"], []any{"192.0.2.10/32"}) || !reflect.DeepEqual(dig(c, "platform_access", "cidrs"), []string{"192.0.2.20/32"}) {
		t.Errorf("answer: %v, %v", c["allowed_cidrs"], c["platform_access"])
	}
	clear(api.patches)
	if err := s.SyncControllerAccess(t.Context()); err != nil || len(api.patches) != 0 {
		t.Errorf("a settled provider: %v, patches %v", err, api.patches)
	}
}

func TestSyncControllerAccessErrors(t *testing.T) {
	api, s := controllerAccessAPI(t, "pc-c-a", "pc-c-b")
	away := errors.New("away")
	api.listErr = away
	if err := s.SyncControllerAccess(t.Context()); !errors.Is(err, away) || len(api.patches) != 0 {
		t.Errorf("control planes that cannot be read: %v, patches %v", err, api.patches)
	}
	api.listErr, api.patchErr = nil, away
	if err := s.SyncControllerAccess(t.Context()); err == nil || strings.Count(err.Error(), "away") != 2 {
		t.Errorf("one refusal must not keep the other cluster waiting: %v", err)
	}
	api.patchErr = kamajik8s.ErrUnreachable
	if err := s.SyncControllerAccess(t.Context()); err == nil || strings.Count(err.Error(), "control plane ") != 1 {
		t.Errorf("no further write to a cluster that does not answer: %v", err)
	}
	api.patchErr, api.old = nil, true
	if err := s.SyncControllerAccess(t.Context()); err == nil || strings.Count(err.Error(), "v0.20.0") != 2 {
		t.Errorf("a provider that drops the field: %v", err)
	}
}

func TestControllerAccessNote(t *testing.T) {
	api, s := controllerAccessAPI(t, "pc-c-a")
	if note := s.ControllerAccessNote(t.Context()); !strings.Contains(note, " 1 cluster(s)") || !strings.Contains(note, "deploy/mgmt-cluster/rbac.yaml") ||
		!strings.Contains(note, "Cluster API provider for Kamaji is v0.20.0 or later") || !strings.Contains(note, "clusterAPIAccess") {
		t.Errorf("not repaired yet: %q", note)
	}
	api.listErr = errors.New("away")
	if note := s.ControllerAccessNote(t.Context()); note != "" {
		t.Errorf("does not answer: %q", note)
	}
	api.listErr = nil
	if err := s.SyncControllerAccess(t.Context()); err != nil {
		t.Fatal(err)
	}
	if note := s.ControllerAccessNote(t.Context()); note != "" {
		t.Errorf("repaired: %q", note)
	}
}

// A new cluster, restricted, open and with the provider's default: the Service admits the customer's entries and the
// Platform addresses alone. The chart names no address, or ArgoCD would take the portal's back, and no kubeconfig key:
// Kamaji would write that one's server into cluster-info, and no worker could join.
func TestChartControllerAccess(t *testing.T) {
	for name, tt := range map[string]struct {
		own, def []string
		ranges   string
	}{
		"restricted":       {own: []string{"192.0.2.10/32"}, ranges: `loadBalancerSourceRanges: ["192.0.2.10/32","192.0.2.20/32"]`},
		"provider default": {def: []string{"198.51.100.0/24"}, ranges: `loadBalancerSourceRanges: ["198.51.100.0/24","192.0.2.20/32"]`},
		"open":             {},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, spec := testCfg(), testSpec()
			cfg.Defaults.AllowedCIDRs, spec.AllowedCIDRs, spec.PlatformCIDRs = tt.def, tt.own, []string{"192.0.2.20/32"}
			out := helmTemplate(t, spec.ID, NamespaceFor(spec.ProjectID), mustJSON(map[string]any{"kamajiControlPlane": BuildValues(cfg, spec)["kamajiControlPlane"]}))
			docs := strings.Split(out, "\n---\n")
			i := slices.IndexFunc(docs, func(d string) bool { return strings.Contains(d, "\nkind: KamajiControlPlane\n") })
			if i < 0 {
				t.Fatal("no control plane")
			}
			if strings.Contains(docs[i], "kubeconfig-secret-key") || strings.Contains(docs[i], "advertiseAddress") {
				t.Errorf("the chart sets what the portal or Kamaji decides:\n%s", docs[i])
			}
			if tt.ranges == "" && strings.Contains(docs[i], apiSourceRanges+":") || !strings.Contains(docs[i], tt.ranges) {
				t.Errorf("source ranges, want %q in:\n%s", tt.ranges, docs[i])
			}
		})
	}
}
