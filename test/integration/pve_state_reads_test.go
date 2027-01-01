//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveincident"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A site's check (2026-12-01, finding 2): the per-minute pveStateSync made about 80 GETs a minute for three tenant
// VMs, each VM's config 8 to 12 times and /access/permissions 12 to 20 times. The SERVER and IMAGE inventories and the
// incident observation of one pass each read and re-proved every VM. One pass now reads each VM's config (current and
// merged) and pending list once, and each permission path once; the census is still read by every proof.
func TestPVEStateSyncReadsEachVMOncePerPass(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	vms := []int{111, 112, 113}
	uuid := func(id int) string { return fmt.Sprintf("00000000-0000-4000-8000-000000000%d", id) }
	var mu sync.Mutex
	gets := map[string]int{}
	mutations := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != "GET" {
			mutations++
			w.WriteHeader(500)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/api2/json")
		gets[path+"?"+r.URL.Query().Encode()]++
		write := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
		switch {
		case path == "/nodes":
			write([]any{map[string]any{"node": "n1", "status": "online"}})
		case path == "/cluster/status":
			write([]any{map[string]any{"type": "cluster", "quorate": 1}, map[string]any{"type": "node", "name": "n1", "online": 1}})
		case path == "/access/acl":
			write([]any{})
		case path == "/access/permissions":
			write(map[string]any{r.URL.Query().Get("path"): map[string]int{"Sys.Audit": 1, "VM.Audit": 1}})
		case path == "/cluster/resources":
			page := []any{}
			for _, id := range vms {
				page = append(page, map[string]any{"id": fmt.Sprintf("qemu/%d", id), "type": "qemu", "vmid": id, "node": "n1", "name": fmt.Sprintf("vm-%d", id), "status": "running", "pool": "pc-default", "maxcpu": 1, "maxmem": 1 << 30, "maxdisk": 8 << 30, "tags": ""})
			}
			write(page)
		case path == "/pools/pc-default":
			members := []any{}
			for _, id := range vms {
				members = append(members, map[string]any{"id": fmt.Sprintf("qemu/%d", id), "type": "qemu", "vmid": id, "node": "n1"})
			}
			write(map[string]any{"poolid": "pc-default", "members": members})
		case path == "/cluster/replication":
			write([]any{})
		case strings.HasSuffix(path, "/config"):
			var id int
			_, _ = fmt.Sscanf(path, "/nodes/n1/qemu/%d/config", &id)
			write(map[string]any{"name": fmt.Sprintf("vm-%d", id), "smbios1": "uuid=" + uuid(id), "scsi0": fmt.Sprintf("z:vm-%d-disk-0,size=8G", id), "tags": ""})
		case strings.HasSuffix(path, "/pending"):
			write([]any{})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	mustInsert(t, db, "project", pgdoc.M{"_id": "default", "status": "ENABLED", "services": []any{pgdoc.M{"serviceId": "provider"}}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "provider", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{"provider": "proxmox", "notOffered": []string{"compute"}, "apiUrl": srv.URL, "region": "region", "services": pgdoc.M{"compute": pgdoc.M{"region": true}}}})
	repo := cloud.NewRepo(db)
	for _, id := range vms {
		if _, err := repo.Insert(ctx, &cloud.CloudResource{ID: fmt.Sprintf("row%d", id), ServiceID: "provider", ProjectID: "default", Region: "region", Type: cloud.TypeServer, ExternalID: fmt.Sprint(id), Data: map[string]any{"pveUUID": uuid(id), "server": map[string]any{"status": "ACTIVE"}}}); err != nil {
			t.Fatal(err)
		}
	}
	c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "fixture@pve!portal", Secret: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	recorder := &wireRecorder{}
	job := syncjob.New(project.NewRepo(db), externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("fixture")), repo, nil).WithProxmoxFactory(func(es *externalservice.ExternalService) (*pve.Service, error) {
		return &pve.Service{C: c, ServiceID: es.ID, PoolPrefix: "pc-"}, nil
	}).WithPVEIncidents(recorder).WithServerUse(func(_ context.Context, use []cloud.ServerUse) error {
		if len(use) != 0 { // the page above has no cpu, mem and uptime
			t.Errorf("figures that Proxmox did not send: %+v", use)
		}
		return nil
	})
	for pass := 1; pass <= 2; pass++ {
		mu.Lock()
		clear(gets)
		mu.Unlock()
		if _, err := job.RunPVEState(ctx); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		total, keys := 0, make([]string, 0, len(gets))
		for k, n := range gets {
			total += n
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			t.Logf("pass %d: %2d x GET %s", pass, gets[k], k)
		}
		t.Logf("pass %d: %d GETs", pass, total)
		for _, k := range keys {
			if (strings.HasPrefix(k, "/access/permissions?") || strings.Contains(k, "/qemu/")) && gets[k] != 1 {
				t.Errorf("pass %d: GET %s %d times, want once", pass, k, gets[k])
			}
		}
		for _, id := range vms {
			for _, k := range []string{"/config?current=0", "/config?current=1", "/pending?"} {
				if n := gets[fmt.Sprintf("/nodes/n1/qemu/%d%s", id, k)]; n != 1 {
					t.Errorf("pass %d: VM %d %s read %d times, want once", pass, id, k, n)
				}
			}
		}
		if mutations != 0 {
			t.Fatalf("the sampler wrote to Proxmox: %d", mutations)
		}
		mu.Unlock()
		// What the pass proves is unchanged: three verified links, the rows kept.
		x := recorder.snapshots[pass-1]
		if x.Trust.Nodes != pveincident.Verified || x.Trust.VMs != pveincident.Verified || x.Trust.Protection != pveincident.Verified || len(x.Links) != 3 {
			t.Fatalf("pass %d: observation %+v", pass, x)
		}
		rows, err := repo.FindByServiceProjectAndType(ctx, "provider", "default", cloud.TypeServer)
		if err != nil || len(rows) != 3 {
			t.Fatalf("pass %d: rows %d %v", pass, len(rows), err)
		}
	}
}
