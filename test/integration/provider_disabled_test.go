//go:build integration

package integration

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const locationOff = "This location takes no new work now."

// Nothing new is ordered on a provider that is DISABLED, whatever its type, and all of it is offered again once the
// provider is back. An SSH key is the account's.
func TestProviderDisabledOrders(t *testing.T) {
	f := newSbxFixture(t, gatesHold)
	for i, c := range []struct{ provider, kind, data string }{
		{"proxmox", "SERVER", `{}`},
		{"proxmox", "SERVER", `{"backupId":"b1"}`},
		{"proxmox", "SERVER", `{"import":{"disks":[{"format":"qcow2","uploadBytes":4}]}}`},
		{"proxmox", "VOLUME", `{"sizeGiB":5}`},
		{"proxmox", "VOLUME", `{"snapshotId":"s1"}`},
		{"proxmox", "LOAD_BALANCER", `{}`},
		{"proxmox", "NETWORK", `{}`},
		{"proxmox", "SECURITY_GROUP", `{}`},
		{"proxmox", "IMAGE", `{}`},
		{"kamaji", "KUBERNETES_CLUSTER", `{}`},
		{"dbaas", "DATABASE_CLUSTER", `{}`},
		{"dbaas", "DATABASE_CLUSTER", `{"restoreFrom":{"databaseId":"d1"}}`},
		{"ceph-s3", "BUCKET", `{}`},
		{"rustfs", "BUCKET", `{}`},
		{"truenas", "SHARE", `{}`},
		{"powerdns", "DNS_ZONE", `{}`},
		{"dns-hosted", "DNS_ZONE", `{}`},
	} {
		t.Run(c.provider+"/"+c.kind+c.data, func(t *testing.T) {
			id := fmt.Sprintf("off-%d", i)
			mustInsert(t, f.db, "externalService", pgdoc.M{"_id": id, "name": "Rack 7", "type": "CLOUD", "status": externalservice.StatusDisabled, "config": pgdoc.M{"provider": c.provider}})
			if ok, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"services": []pgdoc.M{{"serviceId": id, "provider": c.provider}}}, nil); err != nil || !ok {
				t.Fatal(err)
			}
			order := func() (int, string) {
				return f.do(sbxA, "POST", "/project/pa/cloud?serviceId="+id, fmt.Sprintf(`{"type":%q,"data":%s}`, c.kind, c.data))
			}
			if code, out := order(); code != http.StatusServiceUnavailable || !strings.Contains(out, locationOff) || strings.Contains(out, "Rack 7") {
				t.Errorf("DISABLED: %d %s", code, out)
			}
			if c.provider == "proxmox" {
				if code, out := f.do(sbxA, "POST", "/project/pa/cloud?serviceId="+id, `{"type":"KEYPAIR","data":{}}`); strings.Contains(out, locationOff) {
					t.Errorf("SSH key: %d %s", code, out)
				}
			}
			if ok, err := f.db.C("externalService").SetByID(t.Context(), id, pgdoc.M{"status": externalservice.StatusPublic}, nil); err != nil || !ok {
				t.Fatal(err)
			}
			if code, out := order(); strings.Contains(out, locationOff) {
				t.Errorf("PUBLIC again: %d %s", code, out)
			}
		})
	}
}

// Actions that make something for a resource that is there are orders too; the others pass.
func TestProviderDisabledActions(t *testing.T) {
	f := newSbxFixture(t, gatesHold)
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "off", "name": "West", "type": "CLOUD", "status": externalservice.StatusDisabled, "config": pgdoc.M{"provider": "proxmox"}})
	if ok, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"services": []pgdoc.M{{"serviceId": "off", "provider": "proxmox"}}}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	f.h.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) { return nil, errors.New("not asked here") })
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "server", "type": "SERVER", "projectId": "pa", "serviceId": "off", "externalId": "101"})
	for body, refused := range map[string]bool{
		`{"action":"CREATE_SNAPSHOT","data":{"name":"s"}}`:                     true,
		`{"action":"INVOKEACTION","data":{"action":"create_backup"}}`:          true,
		`{"action":"ATTACH_PUBLIC_NETWORK"}`:                                   true,
		`{"action":"STOP"}`:                                                    false,
		`{"action":"DELETE_SNAPSHOT","data":{"snapshotId":"s"}}`:               false,
		`{"action":"DETACH_PUBLIC_NETWORK","data":{"address":"198.51.100.7"}}`: false,
	} {
		code, out := f.do(sbxA, "POST", "/project/pa/cloud/server/action", body)
		if got := code == http.StatusServiceUnavailable && strings.Contains(out, locationOff); got != refused {
			t.Errorf("%s: %d %s", body, code, out)
		}
	}
}

// A cluster gets no node more while its own provider or the one of its workers is DISABLED. It can shrink and be deleted.
func TestProviderDisabledWorkers(t *testing.T) {
	r := newGPURig(t, pgdoc.M{"servers": 20})
	row, _, code, out := r.make("before", scaled("s2-medium", 1, 4))
	r.ok("create", code, out)
	refused := func(what string, code int, out string) {
		t.Helper()
		if code != http.StatusServiceUnavailable || !strings.Contains(out, locationOff) {
			t.Errorf("%s: %d %s", what, code, out)
		}
	}
	most := 4
	for _, id := range []string{"k8s", "pve"} {
		r.set("externalService", id, pgdoc.M{"status": externalservice.StatusDisabled})
		_, _, code, out = r.make("new-"+id, cpu1)
		refused(id+" off, new cluster", code, out)
		code, out = r.edit(row, scaled("s2-medium", 1, most+1))
		refused(id+" off, higher maximum", code, out)
		code, out = r.edit(row, scaled("s2-big", 1, most))
		refused(id+" off, larger nodes", code, out)
		code, out = r.edit(row, scaled("s2-medium", 1, most)+","+gpu1)
		refused(id+" off, new group", code, out)
		most--
		code, out = r.edit(row, scaled("s2-medium", 1, most))
		r.ok(id+" off, lower maximum", code, out)
		r.set("externalService", id, pgdoc.M{"status": externalservice.StatusPublic})
	}
	code, out = r.edit(row, scaled("s2-medium", 1, 5))
	r.ok("both on again", code, out)
	r.set("externalService", "k8s", pgdoc.M{"status": externalservice.StatusDisabled})
	if code, out := r.call(http.MethodDelete, "/project/p1/cloud/"+row, ""); code != http.StatusAccepted && code != http.StatusOK {
		t.Errorf("delete: %d %s", code, out)
	}
}
