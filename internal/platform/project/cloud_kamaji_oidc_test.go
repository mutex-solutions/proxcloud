package project

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// oneApp is a management cluster with one Application. Any other call panics.
type oneApp struct {
	kamaji.K8sAPI
	app    map[string]any
	writes int
}

func (a *oneApp) GetApplication(context.Context, string, string) (map[string]any, error) {
	return a.app, nil
}

func (a *oneApp) ApplyApplication(_ context.Context, app map[string]any) error {
	a.app, a.writes = app, a.writes+1
	return nil
}

// The sign-in block of a cluster is checked before anything is written, by the action and by the create alike, and a cluster
// that has a value the rule refuses can be corrected or have its sign-in turned off.
func TestKamajiOIDCIsCheckedOnBothPaths(t *testing.T) {
	const old = "http://old.example.com"
	send := func(oidc map[string]any) (int, any, int) {
		api := &oneApp{app: map[string]any{
			"metadata": map[string]any{"name": "pc-c-1", "labels": map[string]any{"app.kubernetes.io/managed-by": "proxcloud"}},
			"spec": map[string]any{"source": map[string]any{"targetRevision": "0.3.3", "helm": map[string]any{"valuesObject": map[string]any{
				"oidc": map[string]any{"issuerUrl": old, "clientId": "a b", "signingAlgs": "RS256\nkey: value"}}}}},
		}}
		ks := kamaji.NewWithAPI(api, kamaji.Config{ArgoNamespace: "argocd"}, "k8s")
		h := &Handler{kamajiFor: func(*externalservice.ExternalService) (*kamaji.Service, error) { return ks, nil }}
		es := &externalservice.ExternalService{ID: "k8s", Config: map[string]any{"provider": "kamaji"}}
		cr := &cloud.CloudResource{ExternalID: "pc-c-1", ServiceID: "k8s", ProjectID: "p1", Type: cloud.TypeKubernetesCluster}
		w := httptest.NewRecorder()
		if !h.kamajiAction(w, httptest.NewRequest(http.MethodPost, "/", nil), &Project{ID: "p1"}, es, cr, "SET_OIDC", map[string]any{"oidc": oidc}) {
			t.Fatal("the action is not the cluster's")
		}
		values := api.app["spec"].(map[string]any)["source"].(map[string]any)["helm"].(map[string]any)["valuesObject"].(map[string]any)
		return w.Code, values["oidc"], api.writes
	}
	create := func(oidc map[string]any) error {
		spec, err := kamajiSpecFromData("p1", map[string]any{"name": "a", "version": "1.35.4", "oidc": oidc,
			"nodeGroups": []any{map[string]any{"name": "workers", "flavorId": "f", "count": 1, "rootVolumeGiB": 30}}})
		if err != nil {
			t.Fatal(err)
		}
		ks := kamaji.NewWithAPI(nil, kamaji.Config{Defaults: kamaji.ClusterDefaults{Versions: map[string]string{"1.35.4": "pve1=1"}}}, "k8s")
		return kamajiCreateAllowed(ks, &spec)
	}

	good := map[string]any{"issuerUrl": "https://[2001:db8::1]:8443/realms/main", "clientId": "kube", "usernamePrefix": "oidc:"}
	for key, bad := range map[string]string{
		"issuerUrl": "http://id.example.com", "clientId": "a: b", "usernameClaim": "a #b", "usernamePrefix": "a\nb", "groupsClaim": "a b", "groupsPrefix": `"a`,
		"signingAlgs": "RS256\n---\nkey: value",
	} {
		oidc := map[string]any{"issuerUrl": good["issuerUrl"], "clientId": good["clientId"]}
		oidc[key] = bad
		if code, _, writes := send(oidc); code != http.StatusBadRequest || writes != 0 {
			t.Errorf("SET_OIDC with %s %q: %d, %d writes", key, bad, code, writes)
		}
		if create(oidc) == nil {
			t.Errorf("create with %s %q is accepted", key, bad)
		}
	}
	if err := create(good); err != nil {
		t.Errorf("create: %v", err)
	}
	if code, block, writes := send(good); code != http.StatusOK || writes != 1 || !reflect.DeepEqual(block, good) {
		t.Errorf("a stored block that the rule refuses is not corrected: %d, %d writes, %v", code, writes, block)
	}
	if code, block, writes := send(map[string]any{}); code != http.StatusOK || writes != 1 || block != nil {
		t.Errorf("sign-in is not turned off: %d, %d writes, %v", code, writes, block)
	}
}
