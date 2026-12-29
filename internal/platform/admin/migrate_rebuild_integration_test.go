//go:build integration

package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// An operator does not move a server away from under its rebuild: the copy of its new disk is on the node it is on.
func TestMigrateLeavesAServerThatIsRebuilt(t *testing.T) {
	ctx := t.Context()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(context.Background()) })
	if err := db.C(externalServiceCollection).Upsert(ctx, "svc", &externalservice.ExternalService{Config: pgdoc.M{"provider": "proxmox"}}); err != nil {
		t.Fatal(err)
	}
	asked := false // Proxmox was
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked = true
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	h := &Handler{esSvc: externalservice.NewService(externalservice.NewRepo(db), nil),
		pveFor: func(*externalservice.ExternalService) (*pve.Service, error) {
			return pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "")
		}}
	h.SetServerRebuilding(func(_ context.Context, service, vmid string) (bool, error) {
		return service == "svc" && vmid == "101", nil
	})
	r := chi.NewRouter()
	r.Post("/service/{id}/server/{vmid}/migrate", h.proxmoxMigrateServer)
	for vmid, want := range map[string]bool{"101": false, "102": true} {
		asked = false
		w := tuDo(r, "POST", "/service/svc/server/"+vmid+"/migrate", `{"target":"pve2"}`, &httpx.RequestContext{SigV4KeyID: "pk"})
		if w.Code != http.StatusConflict || asked != want { // 102 is refused too, but by Proxmox's list
			t.Fatalf("server %s: %d %s, Proxmox asked: %t", vmid, w.Code, w.Body.String(), asked)
		}
	}
}
