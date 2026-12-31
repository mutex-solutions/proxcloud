package project

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// The tenant cluster is ready for the machine once every add-on that must stay on VMs says so and admission refuses
// both a node without the exclusion label and a pod with storage that tolerates the machine's taint.
func TestCheckMetalPlacement(t *testing.T) {
	const target, worker = "metal-1", "10.100.0.232"
	type cluster struct {
		nodeLabel, speaker, csi, provider string
		noAdvertisement                   bool
		nodeUnguarded, scratchUnguarded   bool
	}
	ready := cluster{nodeLabel: "true", speaker: "true", csi: "true", provider: "proxmox://uuid"}
	for name, tt := range map[string]struct {
		edit func(*cluster)
		ok   bool
	}{
		"ready":                       {func(*cluster) {}, true},
		"no storage driver":           {func(c *cluster) { c.csi = "none" }, true},
		"unlabelled VM":               {func(c *cluster) { c.nodeLabel = "" }, false},
		"a node that is no VM":        {func(c *cluster) { c.provider = "" }, false},
		"speaker not moved yet":       {func(c *cluster) { c.speaker = "" }, false},
		"no speaker":                  {func(c *cluster) { c.speaker = "none" }, false},
		"driver not moved yet":        {func(c *cluster) { c.csi = "" }, false},
		"announced from every node":   {func(c *cluster) { c.noAdvertisement = true }, false},
		"node policy not enforced":    {func(c *cluster) { c.nodeUnguarded = true }, false},
		"scratch policy not enforced": {func(c *cluster) { c.scratchUnguarded = true }, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := ready
			tt.edit(&c)
			set := func(v string) map[string]any {
				if v == "none" {
					return map[string]any{"items": []any{}}
				}
				selector := map[string]any{}
				if v != "" {
					selector[metalVMLabel] = v
				}
				return map[string]any{"items": []any{map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"nodeSelector": selector}}}}}}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
				deny := func(policy string) {
					w.WriteHeader(http.StatusUnprocessableEntity)
					answer(map[string]any{"kind": "Status", "message": "denied by ValidatingAdmissionPolicy '" + policy + "'"})
				}
				var body struct {
					Metadata struct{ Labels map[string]string }
					Spec     struct{ Volumes []any }
				}
				if r.Method == http.MethodPost {
					if r.URL.Query().Get("dryRun") != "All" {
						t.Error("the check wrote to the cluster")
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/nodes":
					answer(map[string]any{"items": []any{map[string]any{
						"metadata": map[string]any{"name": "vm-1", "labels": map[string]any{metalVMLabel: c.nodeLabel}},
						"spec":     map[string]any{"providerID": c.provider},
						"status":   map[string]any{"addresses": []any{map[string]any{"type": "InternalIP", "address": worker}}},
					}}})
				case "GET /apis/metallb.io/v1beta1/namespaces/metallb-system/l2advertisements/tenant":
					spec := map[string]any{}
					if !c.noAdvertisement {
						spec["nodeSelectors"] = []any{map[string]any{"matchLabels": map[string]any{metalVMLabel: "true"}}}
					}
					answer(map[string]any{"spec": spec})
				case "GET /apis/apps/v1/namespaces/metallb-system/daemonsets":
					answer(set(c.speaker))
				case "GET /apis/apps/v1/namespaces/csi-proxmox/daemonsets":
					answer(set(c.csi))
				case "GET /apis/apps/v1/namespaces/kube-system/daemonsets":
					answer(set("none"))
				case "POST /api/v1/nodes":
					if r.Header.Get("Impersonate-User") != "system:node:"+target {
						t.Error("not asked as the node")
					}
					if body.Metadata.Labels[metalLBExclude] == "" && !c.nodeUnguarded {
						deny("proxcloud-metal-node")
						return
					}
					answer(map[string]any{})
				case "POST /api/v1/namespaces/kube-system/pods":
					if len(body.Spec.Volumes) > 0 && !c.scratchUnguarded {
						deny("proxcloud-metal-scratch")
						return
					}
					answer(map[string]any{})
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			tenant, err := kamajik8s.New(strings.ReplaceAll(`{"apiVersion":"v1","kind":"Config","current-context":"c","contexts":[{"name":"c","context":{"cluster":"c","user":"u"}}],"clusters":[{"name":"c","cluster":{"server":"URL"}}],"users":[{"name":"u","user":{"token":"t"}}]}`, "URL", srv.URL))
			if err != nil {
				t.Fatal(err)
			}
			if err := checkMetalPlacement(t.Context(), tenant, target, []string{worker, "10.100.0.233"}); (err == nil) != tt.ok || !tt.ok && !errors.Is(err, metal.ErrConflict) {
				t.Fatal(err)
			}
		})
	}
}
