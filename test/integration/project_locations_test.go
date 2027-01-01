//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestSingleLocationLists(t *testing.T) {
	s := newClusterSite(t, "a")
	// Replace the fixture's generated IDs and timestamps. Leave its volumes in place to test the type filter.
	if _, err := s.db.C("cloudResource").DeleteMany(t.Context(), pgdoc.M{"type": cloud.TypeServer}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"s1", "s2"} {
		mustInsert(t, s.db, "cloudResource", pgdoc.M{"_id": id, "projectId": "p1", "serviceId": "a", "type": cloud.TypeServer,
			"data": pgdoc.M{"server": pgdoc.M{"name": id}}})
	}
	// Wire responses before location filtering: full lists in read order, cursor pages newest first.
	const first = `{"id":"s1","projectId":"p1","serviceId":"a","type":"SERVER","data":{"server":{"egressPolicy":"allow","name":"s1"}}}`
	const second = `{"id":"s2","projectId":"p1","serviceId":"a","type":"SERVER","data":{"server":{"egressPolicy":"allow","name":"s2"}}}`
	for query, want := range map[string]string{
		"type=SERVER":                  `{"data":[` + first + `,` + second + `],"paging":{"limit":50,"offset":0,"total":2}}`,
		"type=SERVER&limit=1":          `{"data":[` + second + `],"paging":{"limit":1,"offset":0,"total":0,"nextMarker":"s2"}}`,
		"type=SERVER&limit=1&after=s2": `{"data":[` + first + `],"paging":{"limit":1,"offset":0,"total":0,"prevMarker":"s1"}}`,
		"type=KEYPAIR":                 `{"data":[],"paging":{"limit":50,"offset":0,"total":0}}`,
	} {
		for _, suffix := range []string{"", "&location=a"} {
			req := httptest.NewRequest(http.MethodPost, "/project/p1/resource?"+query+suffix, nil)
			w := httptest.NewRecorder()
			s.router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner-sub"})))
			if w.Code != 200 || w.Body.String() != want+"\n" {
				t.Errorf("%s%s: %d %q, want %q", query, suffix, w.Code, w.Body.String(), want+"\n")
			}
		}
	}
}

func TestProjectLocations(t *testing.T) {
	for _, ids := range [][]string{{"a"}, {"a", "b"}} {
		t.Run(fmt.Sprint(ids), func(t *testing.T) {
			s := newClusterSite(t, ids...)
			set := func(col, id string, fields pgdoc.M) {
				t.Helper()
				if _, err := s.db.C(col).SetByID(t.Context(), id, fields, nil); err != nil {
					t.Fatal(err)
				}
			}
			get := func(path string, dst any) {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, path, nil)
				w := httptest.NewRecorder()
				s.router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner-sub"})))
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), dst) != nil {
					t.Fatalf("%s: %d %s", path, w.Code, w.Body)
				}
			}
			list := func(query string) string {
				t.Helper()
				code, body := s.post("/resource?"+query, "", "")
				if code != 200 {
					t.Fatalf("%s: %d %s", query, code, body)
				}
				return body
			}
			cfgID := mustInsertID(t, s.db, "platformConfiguration", pgdoc.M{"regions": []pgdoc.M{{"region": "r-a", "serviceId": "a", "order": 5}}})
			for _, id := range ids {
				set("externalService", id, pgdoc.M{"config.services": pgdoc.M{"compute": pgdoc.M{"r-" + id: true}}, "config.regions.r-" + id + ".country": "GB"})
			}
			if len(ids) == 1 {
				// Strip only the additive keys to compare the original entry.
				var places struct{ Data []map[string]any }
				get("/project/p1/resource-types", &places)
				if len(places.Data) != 1 {
					t.Fatal(places)
				}
				entry := places.Data[0]
				if entry["location"] != "a" || entry["order"] != float64(5) || entry["counts"] == nil {
					t.Errorf("location: %v", entry)
				}
				for _, k := range []string{"location", "order", "counts"} {
					delete(entry, k)
				}
				if got, _ := json.Marshal(entry); string(got) != `{"country":"GB","displayName":"City a","name":"r-a","provider":"proxmox","region":"r-a","resourceTypes":["SERVER","BAREMETAL_SERVER","KEYPAIR","SERVER_GROUP"],"serviceId":"a","serviceName":"pve-a"}` {
					t.Errorf("old fields changed: %s", got)
				}
				// Disabling the only provider leaves the cached rows readable, including the default group.
				set("externalService", "a", pgdoc.M{"status": "DISABLED"})
				s.insert(t, "a", cloud.TypeSecurityGroup, "default", nil)
				get("/project/p1/resource-types", &places)
				var raw, legacy struct{ Data map[string]int }
				get("/project/p1/resources/counts?includeDefaultGroups=true", &raw)
				get("/project/p1/resources/counts", &legacy)
				var volumes struct{ Data []cloud.CloudResource }
				if err := json.Unmarshal([]byte(list("type=VOLUME&limit=50")), &volumes); err != nil {
					t.Fatal(err)
				}
				if len(places.Data) != 0 || len(volumes.Data) == 0 || raw.Data[cloud.TypeVolume] != len(volumes.Data) ||
					raw.Data[cloud.TypeSecurityGroup] != 1 || legacy.Data[cloud.TypeSecurityGroup] != 0 {
					t.Fatalf("disabled provider: %v, volumes: %v, counts: %v, legacy: %v", places, volumes, raw, legacy)
				}
				var detail struct{ Data cloud.CloudResource }
				get("/project/p1/cloud/"+volumes.Data[0].ID, &detail)
				if detail.Data.ID != volumes.Data[0].ID {
					t.Errorf("cached volume: %v", detail)
				}
				set("externalService", "a", pgdoc.M{"status": "PUBLIC"})
				// On a site with one location an existing service still has its own label.
				mustInsert(t, s.db, "externalService", kamajiRow("managed", "r", pgdoc.M{"proxmoxServiceId": "a"}, pgdoc.M{
					"services": pgdoc.M{"kubernetes": pgdoc.M{"r": true}}, "regions": pgdoc.M{"r": pgdoc.M{"displayName": "Managed"}},
				}))
				set("project", "p1", pgdoc.M{"services": []pgdoc.M{{"serviceId": "a", "region": "r-a"}, {"serviceId": "managed"}}})
				get("/project/p1/resource-types", &places)
				if len(places.Data) != 2 || places.Data[1]["displayName"] != "Managed" || places.Data[1]["location"] != "a" {
					t.Errorf("single-location labels changed: %v", places)
				}
				// An enabled location with no offerings still belongs to the project, even before its first row.
				mustInsert(t, s.db, "externalService", proxmoxRow("b", "r-b"))
				set("project", "p1", pgdoc.M{"services": []pgdoc.M{{"serviceId": "a", "region": "r-a"}, {"serviceId": "b", "region": "r-b"}}})
				var attached struct {
					Data []struct {
						Location      string
						ResourceTypes []string
						Counts        map[string]int
					}
				}
				get("/project/p1/resource-types", &attached)
				if len(attached.Data) != 2 || attached.Data[1].Location != "b" || len(attached.Data[1].ResourceTypes) != 0 || attached.Data[1].Counts["TOTAL"] != 0 {
					t.Fatalf("empty location: %+v", attached)
				}
				if err := json.Unmarshal([]byte(list("type=VOLUME&location=b")), &volumes); err != nil || len(volumes.Data) != 0 {
					t.Fatalf("empty list: %v, %v", volumes, err)
				}
				// A detached provider's volume is counted in b just as it is listed there.
				id := s.insert(t, "detached", cloud.TypeVolume, "old", nil)
				get("/project/p1/resource-types", &attached)
				if err := json.Unmarshal([]byte(list("type=VOLUME&location=b")), &volumes); err != nil {
					t.Fatal(err)
				}
				if len(volumes.Data) != 1 || volumes.Data[0].ID != id || len(attached.Data) != 2 || attached.Data[1].Counts[cloud.TypeVolume] != len(volumes.Data) {
					t.Errorf("retained volume: %+v, locations: %+v", volumes, attached)
				}
				return
			}
			// Project search must identify the owning provider even for rows with the same region label.
			serverID, volumeID := s.id(t, "b", "101"), s.id(t, "b", twoClustersVolume)
			set("cloudResource", serverID, pgdoc.M{"region": "r-a"})
			var hits struct {
				Data []struct {
					Data struct{ ID, ServiceID string }
				}
			}
			get("/search/p1", &hits)
			owners := map[string]string{}
			for _, hit := range hits.Data {
				owners[hit.Data.ID] = hit.Data.ServiceID
			}
			if owners[serverID] != "b" || owners[volumeID] != "b" {
				t.Errorf("search providers: %+v", owners)
			}
			// Both services have rows. Only the one hidden by the operator must stay out of the menu.
			set("platformConfiguration", cfgID, pgdoc.M{"hiddenServices": []string{"compute"}})
			var init struct {
				Data struct {
					Menu struct {
						Items          map[string]any
						HiddenServices []string
					}
				}
			}
			get("/init/p1", &init)
			if menu := init.Data.Menu; menu.Items["compute"] != nil || menu.Items["volumev3"] != nil || !slices.Equal(menu.HiddenServices, []string{"compute"}) {
				t.Errorf("hidden and no longer offered must be distinguishable: %+v", menu)
			}
			// The project is bound to r-a; a second old key must not become a second choice for a.
			set("externalService", "a", pgdoc.M{"config.services.compute.old": true, "config.regions.old": pgdoc.M{}})
			mustInsert(t, s.db, "externalService", off(proxmoxRow("off", "r-off")))
			for _, id := range []string{"linked", "free"} {
				cluster := pgdoc.M{}
				if id == "linked" {
					cluster["proxmoxServiceId"] = "a"
				}
				mustInsert(t, s.db, "externalService", kamajiRow(id, "r-b", cluster, pgdoc.M{"services": pgdoc.M{"kubernetes": pgdoc.M{"r-b": true}}}))
			}
			set("project", "p1", pgdoc.M{"services": []pgdoc.M{{"serviceId": "linked"}, {"serviceId": "a", "region": "r-a"}, {"serviceId": "b", "region": "r-b"}, {"serviceId": "off"}, {"serviceId": "free"}}})
			// Interleaved ids cross page boundaries. Four rows have no active location and must be in both lists.
			want := map[string][]string{}
			for i := range 65 {
				provider := ids[i%2]
				if i >= 60 {
					provider = []string{"off", "detached", "free", "", "linked"}[i-60]
				}
				id := fmt.Sprintf("row-%02d", i)
				row := pgdoc.M{"_id": id, "type": cloud.TypeNetwork, "projectId": "p1"}
				if provider != "" {
					row["serviceId"] = provider
				}
				mustInsert(t, s.db, "cloudResource", row)
				for _, loc := range []string{"", "a", "b"} {
					if loc == "" || i >= 60 && i < 64 || provider == loc || provider == "linked" && loc == "a" {
						want[loc] = append(want[loc], id)
					}
				}
			}
			mustInsert(t, s.db, "cloudResource", pgdoc.M{"projectId": "other", "type": cloud.TypeNetwork})
			type locationEntry struct {
				ServiceID, Location, Region, Name, DisplayName, Country string
				Order                                                   int
				Counts                                                  map[string]int
				ResourceTypes                                           []string
			}
			var places struct{ Data []locationEntry }
			get("/project/p1/resource-types", &places)
			if len(places.Data) != 4 {
				t.Fatalf("entries: %+v", places)
			}
			for i, place := range places.Data {
				at := []string{"a", "a", "b", ""}[i]
				if place.ServiceID != []string{"linked", "a", "b", "free"}[i] || place.Location != at || place.Counts[cloud.TypeNetwork] != len(want[at]) {
					t.Errorf("entry %d: %+v", i, place)
				}
				if at == "a" && (place.Name != "r-a" || place.DisplayName != "City a" || place.Country != "GB" || place.Order != 5) {
					t.Errorf("label not from the bound region: %+v", place)
				}
				if i == 0 && place.Region != "r-b" || i == 1 && place.Region != "r-a" {
					t.Errorf("provider region changed: %+v", place)
				}
			}
			for at, ids := range want {
				query := "type=NETWORK"
				if at != "" {
					query += "&location=" + at
				}
				var counts struct{ Data map[string]int }
				get("/project/p1/resources/counts?"+query, &counts)
				if counts.Data[cloud.TypeNetwork] != len(ids) {
					t.Errorf("%s: counts %+v", query, counts)
				}
				for _, paging := range []string{"", "&limit=7"} {
					var got []string
					for cursor := ""; ; {
						var page struct {
							Data   []cloud.CloudResource
							Paging struct {
								NextMarker string
								Total      int
							}
						}
						if err := json.Unmarshal([]byte(list(query+paging+cursor)), &page); err != nil {
							t.Fatal(err)
						}
						for _, row := range page.Data {
							got = append(got, row.ID)
						}
						if paging == "" && page.Paging.Total != len(ids) || page.Paging.NextMarker != "" && len(page.Data) != 7 {
							t.Errorf("%s%s: page %+v", query, paging, page.Paging)
						}
						if page.Paging.NextMarker == "" || len(page.Data) == 0 || len(got) > 65 {
							break
						}
						cursor = "&after=" + url.QueryEscape(page.Paging.NextMarker)
					}
					slices.Sort(got)
					if !slices.Equal(got, ids) {
						t.Errorf("%s%s: got %v want %v", query, paging, got, ids)
					}
				}
			}
			// Removing the last offering cannot take away the only route to the provider's existing rows.
			set("externalService", "b", pgdoc.M{"config.services.compute.r-b": false})
			get("/project/p1/resource-types", &places)
			if !slices.ContainsFunc(places.Data, func(entry locationEntry) bool {
				return entry.Location == "b" && entry.Counts[cloud.TypeNetwork] == len(want["b"]) && len(entry.ResourceTypes) == 0
			}) {
				t.Errorf("rows in the closed location missing: %+v", places)
			}
			// Closing Kubernetes removes the offering, not the location of the project's existing cluster.
			s.insert(t, "linked", cloud.TypeKubernetesCluster, "existing", nil)
			set("externalService", "linked", pgdoc.M{"config.services.kubernetes.r-b": false})
			get("/project/p1/resource-types", &places)
			if !slices.ContainsFunc(places.Data, func(entry locationEntry) bool {
				return entry.Location == "a" && entry.ServiceID == "linked" && entry.Counts[cloud.TypeKubernetesCluster] == 1 && len(entry.ResourceTypes) == 0
			}) {
				t.Errorf("expected the existing cluster's location without a Kubernetes offer: %+v", places)
			}
			type service struct{ ID, Location string }
			var services struct{ Data []service }
			get("/project/p1/service", &services)
			if !slices.Contains(services.Data, service{ID: "linked", Location: "a"}) {
				t.Errorf("missing cluster location: %+v", services)
			}
			for _, invalid := range []string{"", "other", "linked"} {
				if code, _ := s.post("/resource?type=NETWORK&location="+invalid, "", ""); code != 400 {
					t.Errorf("location %q: got %d", invalid, code)
				}
			}
			if list("type=KEYPAIR&location=other") != list("type=KEYPAIR") {
				t.Error("keys are global")
			}

			// Only the database provider is attached in c. Another project's database must not keep c visible.
			mustInsert(t, s.db, "externalService", proxmoxRow("c", "r-c"))
			mustInsert(t, s.db, "externalService", pgdoc.M{"_id": "db", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{
				"provider": "dbaas", "proxmoxServiceId": "c", "regions": pgdoc.M{"r-db": pgdoc.M{}},
				"services": pgdoc.M{"database": pgdoc.M{"r-db": true}},
			}})
			set("project", "p1", pgdoc.M{"services": []pgdoc.M{{"serviceId": "a"}, {"serviceId": "b"}, {"serviceId": "db", "region": "r-db"}}})
			id := s.insert(t, "db", cloud.TypeDatabaseCluster, "orders", nil)
			for _, change := range []pgdoc.M{
				{"config.regions": pgdoc.M{}},
				{"config.regions.r-db": pgdoc.M{}, "config.services.database.r-db": false},
			} {
				set("externalService", "db", change)
				get("/project/p1/resource-types", &places)
				if !slices.ContainsFunc(places.Data, func(entry locationEntry) bool {
					return entry.Location == "c" && entry.ServiceID == "db" && entry.Counts[cloud.TypeDatabaseCluster] == 1 && len(entry.ResourceTypes) == 0
				}) {
					t.Errorf("closed database location missing after %v: %+v", change, places)
				}
			}
			var databases struct{ Data []cloud.CloudResource }
			if err := json.Unmarshal([]byte(list("type=DATABASE_CLUSTER&location=c")), &databases); err != nil || len(databases.Data) != 1 || databases.Data[0].ID != id {
				t.Fatalf("retained database: %+v, %v", databases, err)
			}
			set("cloudResource", id, pgdoc.M{"projectId": "other"})
			get("/project/p1/resource-types", &places)
			if len(places.Data) != 2 {
				t.Errorf("another project's database kept a closed location: %+v", places)
			}

			// A legacy provider takes load-balancer orders without display metadata for its region.
			set("externalService", "a", pgdoc.M{"config": pgdoc.M{"provider": "proxmox", "region": "r-a",
				"services": pgdoc.M{"compute": pgdoc.M{"r-a": true}, "network": pgdoc.M{"r-a": true}}}})
			set("externalService", "b", pgdoc.M{"config.services.compute.r-b": true, "config.services.network.r-b": true,
				"config.notOffered": []string{"load-balancer"}})
			get("/project/p1/resource-types", &places)
			var offers [][2]string
			for _, place := range places.Data {
				for _, kind := range place.ResourceTypes {
					if kind == cloud.TypeLoadBalancer {
						offers = append(offers, [2]string{place.ServiceID, place.Region})
					}
				}
			}
			if !slices.Equal(offers, [][2]string{{"a", "r-a"}}) {
				t.Errorf("load-balancer offers: got %v, want only a/r-a", offers)
			}
		})
	}
}

// A location says what this caller can do with the HTTP rules of its load balancers, by the provider's own setting.
func TestProjectLocationsHTTPRouting(t *testing.T) {
	s := newClusterSite(t, "a", "b")
	set := func(col, id string, fields pgdoc.M) {
		t.Helper()
		if ok, err := s.db.C(col).SetByID(t.Context(), id, fields, nil); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	// rita reads p1 and owns p2. otto is in the organization and in neither project.
	mustInsert(t, s.db, "roleDefinition", pgdoc.M{"organizationId": "o1", "name": "READER", "permissions": []string{rbac.ProjectCloudResourceRead}})
	mustInsert(t, s.db, "roleDefinition", pgdoc.M{"organizationId": "o1", "name": "WRITER", "permissions": []string{rbac.ProjectCloudResourceRead, rbac.ProjectCloudResourceManage, rbac.ProjectCloudResourceAPIAcc}})
	for sub, role := range map[string]string{"rita": "READER", "walt": "WRITER", "otto": "READER"} {
		mustInsert(t, s.db, "users", pgdoc.M{"sub": sub, "email": sub + "@example.org"})
		mustInsert(t, s.db, "organization_members", pgdoc.M{"_id": "member-" + sub, "organizationId": "o1", "sub": sub, "roles": []string{role}})
	}
	for _, id := range []string{"a", "b"} {
		set("externalService", id, pgdoc.M{"config.services": pgdoc.M{"compute": pgdoc.M{"r-" + id: true}, "network": pgdoc.M{"r-" + id: true}}})
	}
	// The key means nothing on another kind of provider.
	mustInsert(t, s.db, "externalService", kamajiRow("k8s", "r-k", pgdoc.M{"proxmoxServiceId": "a"}, pgdoc.M{"lbHttpRouting": true, "services": pgdoc.M{"kubernetes": pgdoc.M{"r-k": true}}}))
	mustInsert(t, s.db, "externalService", pgdoc.M{"_id": "s3", "name": "s3", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{
		"provider": "ceph-s3", "region": "r-s", "s3Endpoint": "https://s3.example.invalid", "services": pgdoc.M{"object-store": pgdoc.M{"r-s": true}}}})
	set("project", "p1", pgdoc.M{
		"services":    []pgdoc.M{{"serviceId": "a", "region": "r-a"}, {"serviceId": "b", "region": "r-b"}, {"serviceId": "k8s", "region": "r-k"}, {"serviceId": "s3", "region": "r-s"}},
		"memberships": []pgdoc.M{{"sub": "owner-sub", "role": project.RoleOwner}, {"sub": "rita", "role": project.RoleMember}, {"sub": "walt", "role": project.RoleMember}},
	})
	mustInsert(t, s.db, "project", pgdoc.M{"_id": "p2", "name": "p2", "status": project.StatusEnabled, "organizationId": "o1",
		"memberships": []pgdoc.M{{"sub": "rita", "role": project.RoleOwner}}, "services": []pgdoc.M{{"serviceId": "b", "region": "r-b"}}})

	get := func(rc httpx.RequestContext, path string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("x-service-id", "a") // selects nothing here
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &rc)))
		return w.Code, w.Body.String()
	}
	// read answers the field by provider, and the locations without it.
	read := func(rc httpx.RequestContext, pid string) (can map[string]any, rest string) {
		t.Helper()
		code, body := get(rc, "/project/"+pid+"/resource-types")
		var places struct{ Data []map[string]any }
		if code != 200 || json.Unmarshal([]byte(body), &places) != nil {
			t.Fatalf("%s: %d %s", pid, code, body)
		}
		can = map[string]any{}
		for _, place := range places.Data {
			if v, ok := place["lbHttpRouting"]; ok {
				can[place["serviceId"].(string)] = v
				delete(place, "lbHttpRouting")
			}
			types := place["resourceTypes"].([]any) // in the order of a Go map
			slices.SortFunc(types, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
		}
		out, _ := json.Marshal(places.Data)
		return can, string(out)
	}
	expect := func(name string, rc httpx.RequestContext, pid string, want map[string]any) {
		t.Helper()
		if got, _ := read(rc, pid); !maps.Equal(got, want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	token := func(sub, pid, level string) httpx.RequestContext {
		return httpx.RequestContext{Sub: sub, ProjectToken: &httpx.ProjectToken{ProjectID: pid, Level: level, ReadRequest: true, MembershipID: "member-" + sub}}
	}
	owner, rita, walt, none := httpx.RequestContext{Sub: "owner-sub"}, httpx.RequestContext{Sub: "rita"}, httpx.RequestContext{Sub: "walt"}, map[string]any{}

	expect("never set", owner, "p1", none)
	_, before := read(owner, "p1")
	if strings.Count(before, cloud.TypeLoadBalancer) != 2 {
		t.Fatalf("fixture: %s", before)
	}
	op := &attachRig{router: chi.NewRouter()}
	admin.NewHandler(admin.NewRepo(s.db), nil, nil, nil, nil, nil, nil, nil, nil, nil, "r", attachIss, attachCid).Routes(op.router)
	offer := func(id string, on bool) {
		t.Helper()
		if code, _ := op.do(t, "PUT", "/admin/service/"+id+"/offer", fmt.Sprintf(`{"service":"load-balancer-http","offered":%t}`, on)); code != http.StatusOK {
			t.Fatalf("set HTTP routing for %s to %t: %d", id, on, code)
		}
	}
	offer("b", false)
	expect("closing a never-enabled location", owner, "p1", none)
	offer("a", true)
	expect("only a is open", owner, "p1", map[string]any{"a": "edit"})
	expect("opening a does not reach a project on b", rita, "p2", none)
	offer("b", true)
	offer("b", false)
	both := map[string]any{"a": "edit", "b": "clear"}
	expect("owner", owner, "p1", both)
	expect("a role that manages", walt, "p1", both)
	expect("a role that reads", rita, "p1", none)
	expect("the same person as owner of another project", rita, "p2", map[string]any{"b": "clear"})
	expect("read token", token("walt", "p1", "read"), "p1", none)
	expect("manage token", token("walt", "p1", "manage"), "p1", both)
	expect("manage token of a reader", token("rita", "p1", "manage"), "p1", none)
	for name, rc := range map[string]httpx.RequestContext{"not a member": {Sub: "otto"}, "a member of another project": walt, "token of another project": token("rita", "p1", "full")} {
		if code, body := get(rc, "/project/p2/resource-types"); code != 404 && code != 403 || strings.Contains(body, "lbHttpRouting") {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if _, after := read(owner, "p1"); after != before {
		t.Errorf("the setting changed what can be created:\n%s\n%s", before, after)
	}

	// A permission that could not be read is an error, never a page that says more or less.
	fault := faultReads(t, s.db)
	for n, reads := 1, 0; ; n++ {
		var code int
		var body string
		if !fault.during("organization_members", n, func() { code, body = get(walt, "/project/p1/resource-types") }) {
			if reads < 4 { // the project twice, manage, and the S3 endpoint
				t.Errorf("only %d reads failed", reads)
			}
			break
		}
		if reads++; code != http.StatusServiceUnavailable {
			t.Errorf("read %d fails: %d %s", n, code, body)
		}
	}

	// Existing load balancers keep their rules when new ones are no longer sold.
	set("externalService", "a", pgdoc.M{"config.notOffered": []string{"load-balancer"}})
	expect("new load balancers closed", owner, "p1", both)
	for _, v := range []any{nil, "true", 1, pgdoc.M{"offered": true}} {
		set("externalService", "a", pgdoc.M{"config.lbHttpRouting": v})
		expect(fmt.Sprintf("setting %v", v), owner, "p1", map[string]any{"b": "clear"})
	}
	set("externalService", "a", pgdoc.M{"config.lbHttpRouting": true, "status": "DISABLED"})
	expect("disabled provider", owner, "p1", map[string]any{"b": "clear"})
	set("externalService", "a", pgdoc.M{"status": "PUBLIC"})
	expect("enabled again", owner, "p1", both)
	for _, status := range []string{project.StatusDisabled, project.StatusScheduledForDeletion} {
		set("project", "p1", pgdoc.M{"status": status})
		expect(status, owner, "p1", none)
	}
}
