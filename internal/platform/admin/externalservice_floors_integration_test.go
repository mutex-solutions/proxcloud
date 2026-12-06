//go:build integration

package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// F2-b of the rc.1 drill, the operator's side: a save of a sandbox provider hands the project handler its functions
// block as it was and as it is now (SetFunctionFloors), after the save is stored, so the functions whose floor it
// lowers have the lowering on record. A refused save and another provider kind hand nothing.
func TestProviderSaveHandsOverTheFunctionFloors(t *testing.T) {
	ctx := context.Background()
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
	t.Cleanup(func() { db.Close(ctx) })
	if err := db.C(externalServiceCollection).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h := &Handler{repo: NewRepo(db)}
	type handed struct {
		id        string
		was, next sandbox.FunctionsConfig
		stored    int // the provider's minInstances in the store when it was handed over
	}
	var got []handed
	// The strip of public marks a save takes away: handed the provider after the save was stored.
	var marked []string
	h.SetFunctionMarks(func(ctx context.Context, id string) error {
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, id)
		if err != nil {
			return err
		}
		f, _ := functionsBlock(doc)
		marked = append(marked, fmt.Sprintf("%s public=%v", id, f.Public.Enabled))
		return nil
	})
	h.SetFunctionFloors(func(ctx context.Context, id string, was, next sandbox.FunctionsConfig) error {
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, id)
		if err != nil {
			return err
		}
		f, _ := functionsBlock(doc)
		got = append(got, handed{id, was, next, f.MinInstances})
		return nil
	})
	for _, doc := range []pgdoc.M{
		{"_id": "sbx", "name": "s", "status": "DISABLED", "config": map[string]any{"provider": "sandbox", "sandbox": map[string]any{
			"domain": "fn.example", "functions": map[string]any{"enabled": false, "minInstances": 1, "maxMinInstances": 1}}}},
		{"_id": "pve", "name": "p", "status": "DISABLED", "config": map[string]any{"provider": "proxmox"}},
	} {
		if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, doc); err != nil {
			t.Fatal(err)
		}
	}
	r := chi.NewRouter()
	r.Put("/service/{id}", h.externalServiceUpdate)
	rc := httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "pk-test"})
	put := func(id, body string) int {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/service/"+id, strings.NewReader(body)).WithContext(rc))
		return w.Code
	}

	if code := put("sbx", `{"config":{"sandbox":{"domain":"fn.example","functions":{"enabled":false,"minInstances":0,"maxMinInstances":0}}}}`); code != 200 {
		t.Fatalf("save: %d", code)
	}
	if len(got) != 1 || got[0].id != "sbx" || got[0].was.MinInstances != 1 || got[0].was.MaxMinInstances != 1 ||
		got[0].next.MinInstances != 0 || got[0].next.MaxMinInstances != 0 || got[0].stored != 0 {
		t.Fatalf("handed over: %+v, want sbx from floor 1 / 1 to 0 / 0, after the save was stored", got)
	}
	if code := put("sbx", `{"config":{"sandbox":"not a block"`); code != 400 {
		t.Fatalf("a refused save: %d", code)
	}
	if code := put("pve", `{"name":"p2"}`); code != 200 {
		t.Fatalf("another provider kind: %d", code)
	}
	if len(got) != 1 {
		t.Fatalf("a refused save or another provider kind handed something over: %+v", got[1:])
	}
	if code := put("sbx", `{"config":{"sandbox":{"domain":"fn.example","functions":{"enabled":false,"public":{"enabled":true,"allowedProjects":["p1"]}}}}}`); code != 200 {
		t.Fatalf("a save with a public block: %d", code)
	}
	// A public block with no project list but "every project", or a rate limit out of bounds, is refused at the save,
	// on or off.
	for _, public := range []string{`{"enabled":true,"allowedProjects":["*"]}`, `{"enabled":true,"allowedProjects":["all"]}`, `{"enabled":true,"allowedProjects":["p1"],"rateLimit":{"rps":100001}}`,
		`{"enabled":true,"allowedProjects":["p1"],"rateLimit":{"rps":-1,"burst":5}}`, `{"enabled":false,"allowedProjects":["*"]}`, `{"enabled":false,"allowedProjects":["p1"],"rateLimit":{"burst":-1}}`} {
		if code := put("sbx", `{"config":{"sandbox":{"domain":"fn.example","functions":{"enabled":false,"public":`+public+`}}}}`); code != 400 {
			t.Errorf("public %s: %d, want 400", public, code)
		}
	}
	if want := []string{"sbx public=false", "sbx public=true"}; !slices.Equal(marked, want) {
		t.Fatalf("the marks were handed %v, want %v: after every stored save of the sandbox provider, and of no other", marked, want)
	}
}
