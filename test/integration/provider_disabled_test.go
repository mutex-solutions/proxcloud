//go:build integration

package integration

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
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

// The live quota, not the cached bucket size, decides whether either limit grows.
func TestProviderDisabledBucketQuota(t *testing.T) {
	for _, provider := range []string{"ceph-s3", "rustfs"} {
		t.Run(provider, func(t *testing.T) {
			f := newSbxFixture(t, nil)
			var writes atomic.Int32
			store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method != "GET":
					writes.Add(1)
				case r.URL.Path == "/bucket":
					fmt.Fprint(w, `{"owner":"pc-pa","bucket_quota":{"enabled":true,"max_size":100,"max_objects":10}}`)
				case strings.HasSuffix(r.URL.Path, "/info-canned-policy"):
					fmt.Fprint(w, `{"policy":{"Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::photos"]}]}}`)
				case strings.HasSuffix(r.URL.Path, "/quota/photos"):
					fmt.Fprint(w, `{"quota":100}`)
				case r.URL.Query().Has("lifecycle"):
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `<Error><Code>NoSuchLifecycleConfiguration</Code></Error>`)
				default:
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `<Error><Code>ObjectLockConfigurationNotFoundError</Code></Error>`)
				}
			}))
			defer store.Close()
			creds := cephcred.New(f.db, textcrypt.New("test-key"))
			f.h.SetCephCreds(creds, nil)
			if err := creds.Save(t.Context(), &cephcred.Credential{ProjectID: "pa", ServiceID: "s3", RGWUID: "pc-pa", AccessKey: "test", SecretKey: "test"}); err != nil {
				t.Fatal(err)
			}
			mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "s3", "type": externalservice.TypeCloud, "status": externalservice.StatusDisabled,
				"config": pgdoc.M{"provider": provider, "s3Endpoint": store.URL, "adminApiUrl": store.URL}})
			if _, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"services": []pgdoc.M{{"serviceId": "s3", "provider": provider}}}, nil); err != nil {
				t.Fatal(err)
			}
			mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "bucket", "type": "BUCKET", "projectId": "pa", "serviceId": "s3", "externalId": "photos"})
			set := func(size, count int, enabled, refused bool) {
				t.Helper()
				before := writes.Load()
				body := fmt.Sprintf(`{"action":"SET_QUOTA","data":{"maxSizeBytes":%d,"maxObjects":%d,"enabled":%t}}`, size, count, enabled)
				code, out := f.do(sbxA, "POST", "/project/pa/cloud/bucket/action", body)
				if refused {
					if code != http.StatusServiceUnavailable || !strings.Contains(out, locationOff) || writes.Load() != before {
						t.Errorf("expected refusal before write for %s: %d %s", body, code, out)
					}
				} else if code != http.StatusOK || writes.Load() != before+1 {
					t.Errorf("expected write for %s: %d %s", body, code, out)
				}
			}
			objects := 0
			if provider == "ceph-s3" {
				objects = 10
				set(90, 11, true, true)
				set(90, -1, true, true)
				set(0, 9, true, true)
			}
			set(101, objects, true, true)
			set(0, 0, false, true)
			set(100, objects, true, false)
			set(90, objects, true, false)
			if _, err := f.db.C("externalService").SetByID(t.Context(), "s3", pgdoc.M{"status": externalservice.StatusPublic}, nil); err != nil {
				t.Fatal(err)
			}
			set(101, objects, true, false)
		})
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
