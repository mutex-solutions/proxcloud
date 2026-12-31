package project

import (
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// Without this hook no control plane is fenced (kamaji.Service.EgressSite), and nothing else would say so.
func TestKamajiFactoryFencesControlPlanes(t *testing.T) {
	es := &externalservice.ExternalService{ID: "k8s", Config: map[string]any{"provider": "kamaji", "region": "r1",
		"argocd":  map[string]any{"chartRepo": "registry.example.com/charts", "chartName": "cluster", "chartVersion": "0.3.5"},
		"cluster": map[string]any{"versions": map[string]any{"1.36.8": "pve1=9000"}}},
		Secret: map[string]any{"kubeconfig": `{"apiVersion":"v1","kind":"Config","current-context":"c","contexts":[{"name":"c","context":{"cluster":"c","user":"u"}}],` +
			`"clusters":[{"name":"c","cluster":{"server":"https://192.0.2.1:6443"}}],"users":[{"name":"u","user":{"token":"t"}}]}`}}
	ks, err := KamajiFactory(&externalservice.Service{}, nil, nil, nil, nil, nil, "", nil)(es)
	if err != nil {
		t.Fatal(err)
	}
	if ks.EgressSite == nil {
		t.Error("the factory of the portal sets no EgressSite")
	}
}
