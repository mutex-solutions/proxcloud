package project

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// SET_ALLOWED_CIDRS of a cluster replaces the customer's list and nothing else. The maintenance addresses beside it are in the
// integration test TestKubernetesPlatformCIDRs.
func TestKamajiSetAllowedCIDRs(t *testing.T) {
	const old = "192.168.0.5/24" // stored before the rule against host bits
	for name, tc := range map[string]struct {
		send    any
		code    int
		message string
		want    []any // the customer's list after it
	}{
		"replaced":                {[]any{"192.0.2.0/24"}, 200, "", []any{"192.0.2.0/24"}},
		"the stored list grows":   {[]any{old, "192.0.2.0/24"}, 200, "", []any{old, "192.0.2.0/24"}},
		"no restriction":          {[]any{}, 200, "", []any{}},
		"a new entry's host bits": {[]any{"192.0.2.7/24"}, 400, "use 192.0.2.0/24", nil},
		"an empty entry":          {[]any{""}, 400, "empty entry", nil}, // was read as "no restriction"
		"not a CIDR":              {[]any{"office"}, 400, "is not a CIDR", nil},
		"not a list":              {"192.0.2.0/24", 400, "must be an array", nil},
		"left out":                {nil, 400, "must be an array", nil}, // never read as "open the API"
	} {
		network := map[string]any{"serviceType": "LoadBalancer", "loadBalancerSourceRanges": []any{old}}
		api := &oneApp{app: map[string]any{
			"metadata": map[string]any{"name": "pc-c-1", "labels": map[string]any{"app.kubernetes.io/managed-by": "proxcloud"}},
			"spec": map[string]any{"source": map[string]any{"targetRevision": "0.3.3", "helm": map[string]any{"valuesObject": map[string]any{
				"kamajiControlPlane": map[string]any{"replicas": 1, "network": network}}}}},
		}}
		ks := kamaji.NewWithAPI(api, kamaji.Config{ArgoNamespace: "argocd"}, "k8s")
		h := &Handler{kamajiFor: func(*externalservice.ExternalService) (*kamaji.Service, error) { return ks, nil }}
		es := &externalservice.ExternalService{ID: "k8s", Config: map[string]any{"provider": "kamaji"}}
		cr := &cloud.CloudResource{ExternalID: "pc-c-1", ServiceID: "k8s", ProjectID: "p1", Type: cloud.TypeKubernetesCluster}
		w := httptest.NewRecorder()
		if !h.kamajiAction(w, httptest.NewRequest(http.MethodPost, "/", nil), &Project{ID: "p1"}, es, cr, "SET_ALLOWED_CIDRS", map[string]any{"allowedCidrs": tc.send}) {
			t.Fatal("the action is not the cluster's")
		}
		want := map[string]any{"serviceType": "LoadBalancer", "loadBalancerSourceRanges": []any{old}}
		writes := 0
		if tc.code == 200 {
			want["clientAllowedCidrs"], want["loadBalancerSourceRanges"], writes = tc.want, tc.want, 1
			if len(tc.want) == 0 {
				want["loadBalancerSourceRanges"] = []any{"0.0.0.0/0"} // an empty list would leave the old one in force
			}
		}
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.message) || api.writes != writes || !reflect.DeepEqual(network, want) {
			t.Errorf("%s: %d %s, %d writes, %v", name, w.Code, w.Body, api.writes, network)
		}
	}
}
