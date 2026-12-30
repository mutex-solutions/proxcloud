package kamajik8s

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestClusterObjectsLeft(t *testing.T) {
	kinds := map[string]string{"clusters": "Cluster", "kamajicontrolplanes": "KamajiControlPlane", "tenantcontrolplanes": "TenantControlPlane", "machinedeployments": "MachineDeployment", "machinesets": "MachineSet", "machines": "Machine", "machinehealthchecks": "MachineHealthCheck", "proxmoxclusters": "ProxmoxCluster", "proxmoxmachines": "ProxmoxMachine"}
	for _, mode := range []string{"empty", "forbidden", "incomplete", "clusters", "kamajicontrolplanes", "tenantcontrolplanes", "machines", "proxmoxclusters", "proxmoxmachines"} {
		t.Run(mode, func(t *testing.T) {
			c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				parts := strings.Split(r.URL.Path, "/")
				plural := parts[len(parts)-1]
				kind := kinds[plural]
				if r.Method != "GET" || kind == "" || r.URL.Query().Has("labelSelector") {
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(400)
					return
				}
				if mode == "forbidden" {
					w.WriteHeader(403)
					return
				}
				items := `[]`
				if mode == "incomplete" {
					items = `null`
				} else if mode == plural {
					items = `[{"metadata":{"name":"pc-c-abcd1234","namespace":"pc-p1","uid":"abc","resourceVersion":"4"}}]`
				}
				fmt.Fprintf(w, `{"apiVersion":%q,"kind":%q,"metadata":{"resourceVersion":"5"},"items":%s}`, parts[2]+"/"+parts[3], kind+"List", items)
			})
			left, err := c.ClusterObjectsLeft(t.Context(), "pc-p1", "pc-c-abcd1234")
			if (err != nil) != (mode == "forbidden" || mode == "incomplete") || left != (kinds[mode] != "") {
				t.Fatalf("left=%v err=%v", left, err)
			}
		})
	}
}
