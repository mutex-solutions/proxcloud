//go:build integration

package integration

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// unseenRig is machineRig with a server that is no cluster's machine, a volume and a public address of it, and a token
// from which an ACL hides the VM: Proxmox lists nothing and still says that number 301 is taken.
func unseenRig(t *testing.T) (g *wfwRig, addresses func() int) {
	t.Helper()
	g = machineRig(t, "pc-c-gone")
	g.hidden, g.vms = g.vms, ""
	g.h.SetSDNLock(lock.New(g.db))
	mustInsert(t, g.db, "cloudResource", pgdoc.M{"_id": "vol", "serviceId": "pve", "projectId": "p1", "region": "r1", "type": cloud.TypeVolume,
		"externalId": "z:vm-301-disk-1", "data": pgdoc.M{"volume": pgdoc.M{"vmid": 301, "name": "data", "size": 8}}})
	mustInsert(t, g.db, "pvePublicIp", pgdoc.M{"_id": "pve/vmbr1/203.0.113.10", "serviceId": "pve", "networkId": "vmbr1", "ip": "203.0.113.10",
		"prefix": 24, "projectId": "p1", "serverId": "301", "nic": "net1", "createdAt": time.Now().UTC().Add(-time.Hour)})
	return g, func() int {
		t.Helper()
		held, err := project.NewPublicIPRepo(g.db).ForServer(context.Background(), "pve", "301")
		if err != nil {
			t.Fatal(err)
		}
		return len(held)
	}
}

func (g *wfwRig) has(id string) bool {
	g.t.Helper()
	row, err := cloud.NewRepo(g.db).FindByID(context.Background(), id)
	if err != nil {
		g.t.Fatal(err)
	}
	return row != nil
}

// A server whose VM the token cannot see is not deleted, however often it is asked: the VM runs on, so its row, which is
// its bill, its volumes and its address stay. A VM that somebody destroyed in Proxmox leaves only these, and they go.
func TestDeleteOfAServerTheTokenCannotSee(t *testing.T) {
	g, addresses := unseenRig(t)
	for _, query := range []string{"?type=SERVER", "?type=SERVER", "?type=SERVER&deleteVolumes=true", ""} {
		code, body := g.do(http.MethodDelete, "/project/p1/cloud/srv"+query, "")
		if code != http.StatusConflict || !strings.Contains(body, "cannot see the VM") || !strings.Contains(body, "301") || !strings.Contains(body, "permissions") {
			t.Fatalf("delete %q of a hidden VM: %d %s", query, code, body)
		}
		if w := g.wrote(); len(w) != 0 || !g.has("srv") || !g.has("vol") || addresses() != 1 {
			t.Fatalf("delete %q was refused, and wrote %v; server %v, volume %v, %d addresses", query, w, g.has("srv"), g.has("vol"), addresses())
		}
	}
	for _, action := range []string{"STOP", "REBUILD"} {
		code, body := g.do(http.MethodPost, "/project/p1/cloud/srv/action", `{"action":"`+action+`","data":{"imageId":"9000"}}`)
		if w := g.wrote(); code != http.StatusConflict || !strings.Contains(body, "cannot see the VM") || len(w) != 0 {
			t.Errorf("%s of a hidden VM: %d %s, wrote %v", action, code, body, w)
		}
	}
	// An image of it looks the server up by itself.
	if code, body := g.do(http.MethodPost, "/project/p1/cloud", `{"serviceId":"pve","region":"r1","type":"IMAGE","data":{"name":"img","serverId":"srv"}}`); code != http.StatusConflict || !strings.Contains(body, "cannot see the VM") || len(g.wrote()) != 0 {
		t.Errorf("image of a hidden VM: %d %s", code, body)
	}
	// Its network and its security group may be in use by the VM, which the token cannot tell.
	mustInsert(t, g.db, "cloudResource", pgdoc.M{"_id": "net", "serviceId": "pve", "projectId": "p1", "region": "r1", "type": cloud.TypeNetwork,
		"externalId": "vother", "data": pgdoc.M{"network": pgdoc.M{"name": "n"}}})
	for _, id := range []string{"net", "sg-legacy"} {
		code, body := g.do(http.MethodDelete, "/project/p1/cloud/"+id, "")
		if w := g.wrote(); code != http.StatusConflict || !strings.Contains(body, "cannot see the VM") || len(w) != 0 || !g.has(id) {
			t.Errorf("delete of %s, which a hidden VM may use: %d %s, wrote %v", id, code, body, w)
		}
	}
	g.hidden = ""
	if code, body := g.do(http.MethodDelete, "/project/p1/cloud/srv?type=SERVER", ""); code != http.StatusAccepted || g.has("srv") || g.has("vol") || addresses() != 0 {
		t.Fatalf("delete of a VM that is gone: %d %s, server %v, %d addresses", code, body, g.has("srv"), addresses())
	}
}

// The end of a project waits for a VM it cannot see and says which; nothing of the provider goes before that.
func TestTeardownWaitsForAVMTheTokenCannotSee(t *testing.T) {
	ctx := t.Context()
	g, addresses := unseenRig(t)
	if _, err := g.db.C("cloudResource").DeleteMany(ctx, pgdoc.M{"serviceId": "k8s"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []any{
		pgdoc.M{"serviceId": "pve", "provider": "proxmox", "region": "r1", "pool": "pc-p1"}}}, nil); err != nil {
		t.Fatal(err)
	}
	state := func() (string, string) {
		t.Helper()
		p, err := project.NewRepo(g.db).FindByID(ctx, "p1")
		if err != nil || p == nil {
			t.Fatal(p, err)
		}
		return p.Status, p.ProvisionFailures["pve"].Message
	}
	for range 2 {
		err := g.h.TeardownProject(ctx, "p1")
		status, reason := state()
		if err == nil || status != project.StatusDeleteInProgress || !strings.Contains(reason, "VM number 301") || !strings.Contains(reason, "VM.Audit") {
			t.Fatalf("teardown while blind: %v, status %s, reason %q", err, status, reason)
		}
		if w := g.wrote(); len(w) != 0 || !g.has("srv") || !g.has("vol") || addresses() != 1 {
			t.Fatalf("teardown while blind wrote %v; server %v, volume %v, %d addresses", w, g.has("srv"), g.has("vol"), addresses())
		}
	}
	g.hidden = ""
	err := g.h.TeardownProject(ctx, "p1")
	status, reason := state()
	if w := g.wrote(); err != nil || status != project.StatusDeleted || reason != "" || !slices.Contains(w, "DELETE /pools/pc-p1") || g.has("srv") || addresses() != 0 {
		t.Fatalf("teardown of a VM that is gone: %v, status %s, reason %q, wrote %v, server %v, %d addresses", err, status, reason, w, g.has("srv"), addresses())
	}
}

// Proxmox lists an empty store to a token that may not see the backups of a VM. The VM is what makes them visible, so the
// project's servers stay, and the project names the right that is missing.
func TestTeardownWaitsForBackupsTheTokenCannotSee(t *testing.T) {
	ctx := t.Context()
	g, _ := unseenRig(t)
	if _, err := g.db.C("externalService").SetByID(ctx, "pve", pgdoc.M{"config.backupStorage": "nas"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.db.C("cloudResource").DeleteMany(ctx, pgdoc.M{"serviceId": "k8s"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []any{
		pgdoc.M{"serviceId": "pve", "provider": "proxmox", "region": "r1", "pool": "pc-p1"}}}, nil); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	g.vms, g.hidden = g.hidden, ""
	right := "VM.Audit"
	g.answer = func(read string) (string, bool) {
		switch {
		case strings.HasPrefix(read, "/nodes/pve1/storage/nas/content"):
			return `{"data":[]}`, true
		case read == "/nodes/pve1/storage":
			return `{"data":[{"storage":"nas","active":1,"enabled":1}]}`, true
		case read == "/nodes":
			return `{"data":[{"node":"pve1","status":"online"}]}`, true
		case strings.HasPrefix(read, "/access/permissions?path=%2Fstorage%2Fnas"):
			return `{"data":{"/storage/nas":{"Datastore.AllocateSpace":1}}}`, true
		case strings.HasPrefix(read, "/access/permissions?path=%2Fvms%2F301"):
			return `{"data":{"/vms/301":{"` + right + `":1}}}`, true
		}
		return "", false
	}
	g.mu.Unlock()
	err := g.h.TeardownProject(ctx, "p1")
	p, perr := project.NewRepo(g.db).FindByID(ctx, "p1")
	if perr != nil {
		t.Fatal(perr)
	}
	if reason := p.ProvisionFailures["pve"].Message; err == nil || p.Status != project.StatusDeleteInProgress || !strings.Contains(reason, "VM.Backup on /vms/301") {
		t.Fatalf("teardown with hidden backups: %v, status %s, reason %q", err, p.Status, reason)
	}
	if w := g.wrote(); len(w) != 0 || !g.has("srv") {
		t.Fatalf("teardown with hidden backups wrote %v, server %v", w, g.has("srv"))
	}
	g.mu.Lock()
	right = "VM.Backup"
	g.mu.Unlock()
	_ = g.h.TeardownProject(ctx, "p1") // what follows is not this test's: only that the servers go now
	if w := g.wrote(); !slices.Contains(w, "DELETE /nodes/pve1/qemu/301") {
		t.Fatalf("teardown with the right wrote %v", w)
	}
}

// A project that came back with an older database has lost its pool with its VMs. Its deletion ends, with and without a
// backup store, when Proxmox names that pool as missing. Another 400 says nothing of the pool, and nothing is given back.
func TestTeardownWithoutThePool(t *testing.T) {
	for _, store := range []string{"", "nas"} {
		t.Run("store "+store, func(t *testing.T) {
			ctx := t.Context()
			g, addresses := unseenRig(t)
			g.hidden = ""
			if _, err := g.db.C("externalService").SetByID(ctx, "pve", pgdoc.M{"config.backupStorage": store}, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := g.db.C("cloudResource").DeleteMany(ctx, pgdoc.M{"serviceId": "k8s"}); err != nil {
				t.Fatal(err)
			}
			if _, err := g.db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []any{
				pgdoc.M{"serviceId": "pve", "provider": "proxmox", "region": "r1", "pool": "pc-p1"}}}, nil); err != nil {
				t.Fatal(err)
			}
			answer := func(pool string) {
				g.mu.Lock()
				defer g.mu.Unlock()
				g.noPool = pool
				g.answer = func(read string) (string, bool) {
					switch {
					case strings.HasPrefix(read, "/nodes/pve1/storage/nas/content"):
						return `{"data":[]}`, true
					case read == "/nodes/pve1/storage":
						return `{"data":[{"storage":"nas","active":1,"enabled":1}]}`, true
					case read == "/nodes":
						return `{"data":[{"node":"pve1","status":"online"}]}`, true
					}
					return "", false
				}
			}
			for _, other := range []string{`{"errors":{"poolid":"pool 'pc-p11' does not exist"}}`, `{"errors":{"poolid":"invalid format"}}`} {
				answer(other)
				err := g.h.TeardownProject(ctx, "p1")
				p, perr := project.NewRepo(g.db).FindByID(ctx, "p1")
				if perr != nil || err == nil || p.Status != project.StatusDeleteInProgress || !g.has("srv") || addresses() != 1 {
					t.Fatalf("after %s: %v, project %+v %v, server %v, %d addresses", other, err, p, perr, g.has("srv"), addresses())
				}
			}
			answer(`{"errors":{"poolid":"pool 'pc-p1' does not exist"}}`)
			err := g.h.TeardownProject(ctx, "p1")
			p, perr := project.NewRepo(g.db).FindByID(ctx, "p1")
			if perr != nil || err != nil || p.Status != project.StatusDeleted || g.has("srv") || g.has("vol") || addresses() != 0 {
				t.Fatalf("without the pool: %v, project %+v %v, server %v, %d addresses", err, p, perr, g.has("srv"), addresses())
			}
		})
	}
}
