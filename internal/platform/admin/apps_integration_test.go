//go:build integration

package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	appfiles "github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestAdminAppOffers(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pg, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	must(err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pg) })
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	must(err)
	db, err := pgdoc.Connect(ctx, dsn)
	must(err)
	t.Cleanup(func() { db.Close(context.Background()) })

	var firstHang atomic.Bool
	firstHang.Store(true)
	started := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if firstHang.CompareAndSwap(true, false) {
			close(started)
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer hung.Close()
	ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		case <-r.Context().Done():
			return
		}
		if r.URL.Query().Get("type") == "vm" {
			fmt.Fprint(w, `{"data":[{"type":"qemu","node":"pve1","vmid":9000,"pool":"pc-templates","template":1,"tags":"pc-public;pc-img-debian-13"}]}`)
			return
		}
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer ready.Close()
	missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/config") {
			http.Error(w, "template not found", http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer missing.Close()

	const name, credential = "web-server", "provider-credential-marker"
	urls := map[string]string{"hang": hung.URL, "missing": missing.URL, "ready": ready.URL}
	for id := range urls {
		cfg := pgdoc.M{"provider": "proxmox"}
		if id == "missing" {
			cfg["templates"] = pgdoc.M{"debian-13": pgdoc.M{"vmid": 9000, "node": "pve1"}}
		}
		must(db.C(externalServiceCollection).Upsert(ctx, id, &externalservice.ExternalService{
			Name: id, Type: externalservice.TypeCloud, Config: cfg, Secret: credential,
		}))
	}
	must(db.C(externalServiceCollection).Upsert(ctx, "other", &externalservice.ExternalService{
		Type: externalservice.TypeCloud, Config: pgdoc.M{"provider": "kamaji"},
	}))
	catalog, err := apps.Load(appfiles.FS)
	must(err)
	es := externalservice.NewService(externalservice.NewRepo(db), nil)
	p := project.NewHandler(nil, nil, nil, nil, nil, nil, nil, es, nil, nil, "")
	must(p.SetApps(ctx, map[string]*apps.Bundle{name: catalog[name]}, db, nil))
	must(db.C("app_offer").Upsert(ctx, "removed-app", pgdoc.M{"enabled": true}))
	p.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		return pve.NewService(pve.Config{APIURL: urls[es.ID], TokenID: "token", Secret: credential}, es.ID, "")
	})
	audits := audit.NewRepo(db)
	h := &Handler{adminIssuer: "operator", repo: NewRepo(db), audit: audit.NewService(audits, nil)}
	h.SetApps(p)
	must(db.C("adminPermission").Upsert(ctx, "reader", &AdminPermission{Sub: "reader", Role: "VIEWER", Accounts: []string{"reader"}}))
	router := chi.NewRouter()
	h.Routes(router)
	manager := &httpx.RequestContext{Sub: "manager", Issuer: "operator"}
	reader := &httpx.RequestContext{Sub: "reader", Issuer: "operator"}
	customer := &httpx.RequestContext{Sub: "customer", Issuer: "customer"}
	call := func(method, path, body string, caller *httpx.RequestContext, status int) []byte {
		t.Helper()
		w := tuDo(router, method, path, body, caller)
		if w.Code != status || strings.Contains(w.Body.String(), credential) {
			t.Fatalf("%s %s: got %d %s, want %d without credentials", method, path, w.Code, w.Body, status)
		}
		return w.Body.Bytes()
	}
	read := func(caller *httpx.RequestContext, enabled bool) project.AppAdminView {
		t.Helper()
		var reply struct{ Data []project.AppAdminView }
		must(json.Unmarshal(call("GET", "/admin/apps", "", caller, 200), &reply))
		if len(reply.Data) != 1 || reply.Data[0].Name != name || reply.Data[0].Enabled != enabled {
			t.Fatalf("expected only %s (enabled: %t), got %+v", name, enabled, reply.Data)
		}
		return reply.Data[0]
	}
	const offerPath = "/admin/apps/" + name
	call("GET", "/admin/apps", "", customer, 403)
	call("PUT", offerPath, `{"enabled":true}`, customer, 403)
	call("PUT", offerPath, `{"enabled":true}`, reader, 403)
	call("PUT", offerPath, `{}`, manager, 400)
	call("PUT", offerPath, `{"enabled":null}`, manager, 400)
	call("PUT", "/admin/apps/removed-app", `{"enabled":true}`, manager, 404)

	begin := time.Now()
	view := read(reader, false)
	if time.Since(begin) > 7*time.Second {
		t.Fatal("a hung provider held up the catalogue")
	}
	if got := view.Providers; len(got) != 3 || got[0].ServiceID != "hang" || !got[0].Unreachable || len(got[0].MissingImages) != 0 ||
		got[1].ServiceID != "missing" || got[1].Unreachable || !slices.Equal(got[1].MissingImages, []string{"debian-13"}) ||
		got[2].ServiceID != "ready" || got[2].Unreachable || len(got[2].MissingImages) != 0 {
		t.Fatalf("unexpected provider results: %+v", got)
	}
	call("PUT", offerPath, `{"enabled":true}`, manager, 200)
	read(manager, true)
	call("PUT", offerPath, `{"enabled":false}`, manager, 200)
	read(manager, false)
	var stored struct {
		By        string
		UpdatedAt time.Time
	}
	found, err := db.C("app_offer").Get(ctx, name, &stored)
	must(err)
	if !found || stored.By != "manager" || stored.UpdatedAt.IsZero() {
		t.Fatalf("offer did not record its last writer: %+v", stored)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		events, err := audits.QueryAll(ctx, audit.Filter{}, 10)
		must(err)
		if len(events) >= 2 || time.Now().After(deadline) {
			if len(events) != 2 {
				t.Fatalf("expected two offer events, got %+v", events)
			}
			for _, ev := range events {
				if ev.ResourceID != name || ev.ResourceType != "APP_OFFER" || ev.Action != audit.ActionUpdate || ev.Outcome != audit.OutcomeSuccess ||
					ev.Actor == nil || ev.Actor.ID != "manager" || len(ev.ResourceMetadata) != 0 || len(ev.Changes) != 0 {
					t.Fatalf("unexpected audit event: %+v", ev)
				}
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
}
