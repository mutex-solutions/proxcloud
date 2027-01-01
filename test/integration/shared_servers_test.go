//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sse"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type serverShare struct {
	*authzFixture
	orgID, projectID, grants string
	cloud                    *cloud.Repo
	server                   *cloud.CloudResource
}

func newServerShare(t *testing.T) *serverShare {
	t.Helper()
	f, o, p := grantAPI(t)
	f.orgs.SetAccessSwitches(f.projSvc.AccessSwitches)
	s := &serverShare{authzFixture: f, orgID: o, projectID: p, grants: "/project/" + p + "/grants", cloud: cloud.NewRepo(f.db)}
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "proxmox"}})
	s.set("project", p, pgdoc.M{"name": "private-project", "services": []pgdoc.M{{"serviceId": "pve"}}})
	s.server = s.row("101", cloud.TypeServer)
	return s
}

func (s *serverShare) set(table, id string, fields pgdoc.M) {
	s.t.Helper()
	if ok, err := s.db.C(table).SetByID(s.t.Context(), id, fields, nil); err != nil || !ok {
		s.t.Fatalf("set %s: %v %v", table, ok, err)
	}
}

func (s *serverShare) row(number, kind string) *cloud.CloudResource {
	s.t.Helper()
	data := pve.ServerData(pve.ClusterResource{Name: "db", Status: "stopped", Node: "hidden-node", MaxCPU: 4, MaxMem: 8 << 30, MaxDisk: 32 << 30},
		map[string]any{"private": []any{pgdoc.M{"addr": "192.0.2.1", "version": 4}, pgdoc.M{"addr": "2001:db8::1", "version": 6}}}, nil)
	data["metadata"] = pgdoc.M{"value": "not-shared"}
	cr, err := s.cloud.Insert(s.t.Context(), &cloud.CloudResource{ProjectID: s.projectID, ServiceID: "pve", Type: kind, ExternalID: number, Data: data})
	if err != nil {
		s.t.Fatal(err)
	}
	return cr
}

func serverGrant(id, level string) string {
	return fmt.Sprintf(`{"principal":{"type":"user","id":"target"},"level":%q,"resourceId":%q}`, level, id)
}

func (s *serverShare) shared(level string) {
	s.t.Helper()
	path := "/shared-servers/" + s.server.ID
	code, body := s.do("target", "GET", "/shared-servers", "")
	var list struct {
		Data   []map[string]any
		Paging struct{ Total int }
	}
	if code != 200 || json.Unmarshal([]byte(body), &list) != nil || list.Data == nil || len(list.Data) != list.Paging.Total {
		s.t.Fatalf("list: %d %s", code, body)
	}
	if level == "" {
		if len(list.Data) != 0 {
			s.t.Fatalf("still shared: %s", body)
		}
		s.want("target", "GET", path, "", 404)
		s.want("target", "POST", path+"/action", `{}`, 404)
		return
	}
	code, body = s.doRC(&httpx.RequestContext{Sub: "target", PAT: true}, "GET", path, "")
	var detail struct{ Data map[string]any }
	want := map[string]any{"id": s.server.ID, "level": level, "projectName": "private-project", "organizationName": "one", "name": "db", "status": "SHUTOFF",
		"vcpus": float64(4), "memoryMB": float64(8192), "diskGB": float64(32), "addresses": []any{"192.0.2.1", "2001:db8::1"}}
	if code != 200 || json.Unmarshal([]byte(body), &detail) != nil || !reflect.DeepEqual(detail.Data, want) || len(list.Data) != 1 || !reflect.DeepEqual(list.Data[0], want) {
		s.t.Fatalf("detail: %d %s, list: %+v, want exactly %+v", code, body, list, want)
	}
}

func TestSharedServerScope(t *testing.T) {
	s := newServerShare(t)
	id := s.server.ID
	read := serverGrant(id, "read")
	operate := serverGrant(id, "operate")
	s.want("owner", "POST", "/organizations/"+s.orgID+"/grants", read, 400)
	s.want("owner", "POST", s.grants, serverGrant(id, "manage"), 400)
	s.want("owner", "POST", s.grants, serverGrant(id, "full"), 400)
	s.want("owner", "POST", s.grants, grantBody("target", "operate"), 400)
	s.want("limited", "POST", s.grants, operate, 403)
	s.want("owner", "POST", "/project/"+s.newProject(s.orgID, nil)+"/grants", read, 404)
	worker := s.row("102", cloud.TypeServer)
	s.set("cloudResource", worker.ID, pgdoc.M{"data.server." + pve.DataK8sCluster: "k8s"})
	pending := s.row("103", cloud.TypeServer)
	s.set("cloudResource", pending.ID, pgdoc.M{"pendingMigration": "migration"})
	for _, bad := range []string{"missing", "101", worker.ID, pending.ID, s.row("vol", cloud.TypeVolume).ID, s.row(cloud.BuildNamePrefix+"1", cloud.TypeServer).ID} {
		s.want("owner", "POST", s.grants, serverGrant(bad, "read"), 404)
	}
	s.set("externalService", "pve", pgdoc.M{"config.provider": "ceph-s3"})
	s.want("owner", "POST", s.grants, read, 404)
	s.set("externalService", "pve", pgdoc.M{"config.provider": "proxmox"})
	s.shared("")
	s.want("limited", "POST", s.grants, read, 200)
	s.shared("read")
	code, body := s.do("target", "POST", "/shared-servers/"+id+"/action", `{"action":"START"}`)
	if code != 403 || !strings.Contains(body, rbac.ServerPower) || !strings.Contains(body, `"roleIn":"grant"`) || strings.Contains(body, "private-project") || strings.Contains(body, s.projectID) {
		t.Fatalf("read refusal: %d %s", code, body)
	}
	s.want("owner", "POST", s.grants, operate, 200)
	s.shared("operate")
	for _, path := range []string{s.grants, "/organizations/" + s.orgID + "/grants?all=true"} {
		code, body = s.do("owner", "GET", path, "")
		if code != 200 || !strings.Contains(body, `"resourceName":"db"`) || !strings.Contains(body, `"resourceId":"`+id+`"`) {
			t.Fatalf("grants: %d %s", code, body)
		}
	}
	other := "/shared-servers/" + s.row("104", cloud.TypeServer).ID
	s.want("target", "GET", other, "", 404)
	s.want("target", "POST", other+"/action", `{"action":"START"}`, 404)
	s.want("owner", "GET", "/shared-servers/"+id, "", 404)
	// Even a project member's cloud wildcard is not a server power grant.
	s.want("owner", "POST", s.grants, strings.Replace(read, "target", "member", 1), 200)
	s.want("member", "POST", "/shared-servers/"+id+"/action", `{"action":"STOP"}`, 403)
	if code, body := s.do("target", "GET", "/project", ""); code != 200 || strings.Contains(body, s.projectID) {
		t.Fatalf("project list: %d %s", code, body)
	}
	stream := sse.NewHandler(sse.NewPool())
	stream.SetMembership(func(ctx context.Context, sub, id string) (bool, error) {
		return s.projSvc.IsProjectMember(ctx, id, sub)
	})
	stream.Routes(s.router)
	base := "/project/" + s.projectID
	action := base + "/cloud/" + id + "/action"
	for _, tc := range []struct{ method, path, body string }{
		{"GET", base, ""}, {"GET", base + "/cloud/" + id, ""}, {"POST", base + "/resource", `{"type":"SERVER"}`},
		{"GET", base + "/resources/counts", ""}, {"GET", "/search/" + s.projectID, ""}, {"GET", base + "/quota-usage", ""},
		{"POST", action, `{"action":"START"}`}, {"POST", action, `{"action":"REMOTECONTROL"}`}, {"POST", action, `{"action":"SERIAL_CONSOLE"}`},
		{"POST", base + "/resource", `{"type":"VOLUME"}`}, {"GET", base + "/members", ""}, {"GET", s.grants, ""},
	} {
		if code := s.sameAsMissing("target", tc.method, tc.path, tc.body, s.projectID); code != 404 {
			t.Errorf("%s: %d", tc.path, code)
		}
	}
	// The stream returns 403 even for an unknown project.
	if code := s.sameAsMissing("target", "GET", "/events/"+s.projectID, "", s.projectID); code != 403 && code != 404 {
		t.Errorf("events: %d", code)
	}
	restore := unreadable(t, s.db, "access_grants")
	s.want("target", "GET", "/shared-servers", "", 503)
	s.want("target", "GET", "/shared-servers/"+id, "", 503)
	restore()
}

func TestSharedServerLifetime(t *testing.T) {
	s := newServerShare(t)
	id, o, p := s.server.ID, s.orgID, s.projectID
	g := access.GrantID(o, p, id, "user", "target")
	m := s.grantMembership(o, "target")
	store := s.orgs.Access()
	mustInsert(t, s.db, store.Groups.Name(), access.Group{ID: "team", OrganizationID: o, Name: "Team"})
	mustInsert(t, s.db, store.Members.Name(), access.GroupMember{ID: "team/" + m.ID, GroupID: "team", OrganizationID: o, MembershipID: m.ID, Sub: "target"})
	s.want("owner", "POST", s.grants, serverGrant(id, "read"), 200)
	end := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	group := fmt.Sprintf(`{"principal":{"type":"group","id":"team"},"level":"operate","resourceId":%q,"expiresAt":%q}`, id, end.Format(time.RFC3339))
	s.want("owner", "POST", s.grants, group, 200)
	for _, path := range []string{"/shared-servers", "/shared-servers/" + id} {
		if code, body := s.do("target", "GET", path, ""); code != 200 || !strings.Contains(body, `"level":"operate"`) || !strings.Contains(body, end.Format(time.RFC3339)) || strings.Count(body, id) != 1 {
			t.Fatalf("overlap: %d %s", code, body)
		}
	}
	s.set(store.Grants.Name(), access.GrantID(o, p, id, "group", "team"), pgdoc.M{"expiresAt": end.Add(-2 * time.Hour)})
	s.shared("read")
	s.want("lead", "DELETE", s.grants+"/"+g, "", 200)
	s.shared("")
	s.want("owner", "POST", s.grants, serverGrant(id, "operate"), 200)
	s.set("platformConfiguration", "site", pgdoc.M{"access.grants": false})
	s.want("owner", "POST", s.grants, serverGrant(id, "read"), 403)
	s.shared("operate")
	s.set("platformConfiguration", "site", pgdoc.M{"access.grants": true})
	s.want("owner", "DELETE", "/organizations/"+o+"/member/target", "", 200)
	s.join("owner", o, "target", `{"email":"target@example.invalid","role":"Basic"}`)
	s.shared("")
	s.want("owner", "POST", s.grants, serverGrant(id, "read"), 200)
	second := s.org("second", map[string]string{"target": rbac.RoleBasic})
	s.set("project", p, pgdoc.M{"organizationId": second})
	s.shared("")
	s.set("project", p, pgdoc.M{"organizationId": o})
	if err := s.projects.Delete(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	s.shared("")
}

func TestSharedServerPower(t *testing.T) {
	s := newServerShare(t)
	id := s.server.ID
	s.want("owner", "POST", s.grants, serverGrant(id, "operate"), 200)
	fake := newFakePVEAPI()
	fake.vms[101] = &fakeVMRow{node: "pve1", cfg: map[string]string{"name": "db", "tags": "proxcloud", "pool": "pc-" + s.projectID}}
	var calls atomic.Int32
	var refuse, failTask atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if strings.Contains(r.URL.Path, "/tasks/") && failTask.Load() {
			fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"got timeout"}}`)
			return
		}
		if r.Method == "POST" && strings.Contains(r.URL.Path, "/status/") {
			if refuse.Load() {
				http.Error(w, "provider-only", 500)
				return
			}
			// The lifecycle fake knows start and stop; shutdown and reboot are the same changes here.
			r.URL.Path = strings.NewReplacer("/shutdown", "/stop", "/reboot", "/start").Replace(r.URL.Path)
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "pve", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	s.projH.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		if es.ID != "pve" {
			t.Fatalf("used another provider: %s", es.ID)
		}
		return ps, nil
	})
	if err := s.projH.SetServerJobs(t.Context(), durablejobs.New(s.db), s.db); err != nil {
		t.Fatal(err)
	}
	path := "/shared-servers/" + id + "/action"
	normal := "/project/" + s.projectID + "/cloud/" + id + "/action"
	s.shared("operate")
	for _, body := range []string{`{"action":"REMOTECONTROL"}`, `{"action":"RESIZE"}`, `{"action":"INVOKEACTION","data":{"action":"START"}}`,
		`{"action":"START","data":{}}`, `{"action":"START"}{}`, `{"action":"START","action":"STOP"}`, `{"action":"start"}`, `{"action":"SHUTDOWN"}`} {
		s.want("target", "POST", path, body, 400)
	}
	if calls.Load() != 0 {
		t.Fatal("provider called on a read or invalid action")
	}
	const start = `{"action":"START"}`
	const reboot = `{"action":"REBOOT"}`
	const stop = `{"action":"STOP"}`
	for i, action := range []string{"START", "REBOOT", "STOP"} {
		body := `{"action":"` + action + `"}`
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("X-Service-Id", "other")
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "target"})))
		if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "{}" {
			t.Fatalf("shared %s: %d %s", action, w.Code, w.Body)
		}
		e := orgEvents(t, s.db, s.orgID, "CLOUD_RESOURCE_ACTION", cloud.TypeServer, i+1)[i]
		if e.Actor.ID != "target" || e.ResourceID != "101" || e.ResourceDisplayName != "db" {
			t.Fatalf("audit: %+v", e)
		}
		wantMeta(t, e, map[string]any{"verb": action, "cacheId": id})
	}
	if got := fake.mutationsOf(101); !slices.Equal(got, []string{"start 101", "start 101", "stop 101"}) {
		t.Fatalf("provider actions: %v", got)
	}
	for i, action := range []string{"START", "REBOOT", "STOP"} {
		code, body := s.do("owner", "POST", normal, `{"action":"`+action+`"}`)
		var out struct {
			Data struct{ Result cloud.CloudResource }
		}
		if code != 200 || json.Unmarshal([]byte(body), &out) != nil || out.Data.Result.ID != id || out.Data.Result.Data["server"] == nil || out.Data.Result.PowerTask == "" {
			t.Fatalf("project %s: %d %s", action, code, body)
		}
		e := orgEvents(t, s.db, s.orgID, "CLOUD_RESOURCE_ACTION", cloud.TypeServer, i+4)[i+3]
		if e.Actor.ID != "owner" || e.ResourceID != "101" {
			t.Fatalf("audit: %+v", e)
		}
		wantMeta(t, e, map[string]any{"verb": action, "cacheId": id})
	}
	for _, flag := range []*atomic.Bool{&refuse, &failTask} {
		flag.Store(true)
		code, body := s.do("target", "POST", path, start)
		flag.Store(false)
		if code < 400 || flag == &failTask && code != 409 || strings.Contains(body, "provider-only") || strings.Contains(body, "db") || strings.Contains(body, "UPID") || strings.Contains(body, `"data"`) || strings.Contains(body, id) {
			t.Fatalf("failed action: %d %s", code, body)
		}
	}
	s.set("project", s.projectID, pgdoc.M{"status": project.StatusDisabled})
	s.want("target", "POST", path, start, 409)
	s.want("target", "POST", path, reboot, 409)
	s.want("target", "POST", path, stop, 200)
	s.set("project", s.projectID, pgdoc.M{"status": project.StatusScheduledForDeletion})
	s.want("target", "POST", path, stop, 409)
	s.set("project", s.projectID, pgdoc.M{"status": project.StatusEnabled})
	mustInsert(t, s.db, "pveServerRebuild", pgdoc.M{"serviceId": "pve", "projectId": s.projectID, "externalId": "101"})
	before := calls.Load()
	for _, body := range []string{start, reboot, stop} {
		code, got := s.do("target", "POST", path, body)
		wantCode, want := s.do("owner", "POST", normal, body)
		if code != 409 || code != wantCode || got != want || calls.Load() != before {
			t.Fatalf("rebuild: %d %s vs %d %s", code, got, wantCode, want)
		}
	}
}

func TestSharedServerRetirement(t *testing.T) {
	for _, mode := range []string{"customer", "inventory", "bulk"} {
		t.Run(mode, func(t *testing.T) {
			s := newServerShare(t)
			ctx := t.Context()
			id := s.server.ID
			s.want("owner", "POST", s.grants, serverGrant(id, "operate"), 200)
			s.want("owner", "POST", s.grants, grantBody("editor", "read"), 200)
			s.listedGrants("owner", s.grants, 2)
			now := time.Now().UTC()
			switch mode {
			case "customer":
				if err := s.cloud.DeleteAndArchive(ctx, s.server, now); err != nil {
					t.Fatal(err)
				}
			case "inventory":
				stored, err := s.cloud.FindByID(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if ok, err := s.cloud.DeleteAndArchiveIfUnchanged(ctx, stored, now); err != nil || !ok {
					t.Fatalf("inventory: %v %v", ok, err)
				}
			case "bulk":
				vol := s.row("vol1", cloud.TypeVolume)
				putDecisionGrant(t, s.orgs.Access(), access.Grant{OrganizationID: s.orgID, ProjectID: s.projectID, ResourceID: vol.ID, Principal: access.Principal{Type: "user", ID: "editor"}, Level: "read"})
				if n, err := s.cloud.EndRows(ctx, pgdoc.M{"projectId": s.projectID}, now); err != nil || n != 2 {
					t.Fatalf("bulk: %d %v", n, err)
				}
			}
			s.shared("")
			want := 1
			if mode == "bulk" {
				want++
			}
			s.listedGrants("owner", s.grants, want)
			s.server = s.row("101", cloud.TypeServer)
			if s.server.ID == id {
				t.Fatal("retired id reused")
			}
			s.shared("")
		})
	}
}

func TestSharedServerGrantAndRetirementSerialize(t *testing.T) {
	for _, first := range []string{"grant", "retire"} {
		t.Run(first, func(t *testing.T) {
			s := newServerShare(t)
			ctx := t.Context()
			result := make(chan int, 1)
			grant := func() {
				code, _ := s.do("owner", "POST", s.grants, serverGrant(s.server.ID, "operate"))
				result <- code
			}
			retire := func(ctx context.Context) error { return s.cloud.DeleteAndArchive(ctx, s.server, time.Now().UTC()) }
			done := make(chan error, 1)
			err := s.db.WithTx(ctx, func(tc context.Context) error {
				if first == "retire" {
					if err := retire(tc); err != nil {
						return err
					}
					go grant() // the deleted row is still visible until commit
				} else {
					// Hold the insert after the grant has locked the server.
					tx, err := s.db.Tx(tc)
					if err != nil {
						return err
					}
					if _, err = tx.Exec(tc, `LOCK TABLE "access_grants" IN SHARE MODE`); err != nil {
						return err
					}
					go grant()
					waitBlocked(t, s.db, "relation")
					go func() { done <- retire(ctx) }()
				}
				waitBlocked(t, s.db, "transactionid")
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			want := 404
			if first == "grant" {
				want = 200
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if code := <-result; code != want {
				t.Fatalf("grant: %d, want %d", code, want)
			}
			s.listedGrants("owner", s.grants, 0)
		})
	}
}
