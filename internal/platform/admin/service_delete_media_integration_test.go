//go:build integration

package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Only the provider can settle and remove its ISO copies, and a catalog import belongs to no project the other guards see.
func TestProviderWithISOFilesIsNotDeleted(t *testing.T) {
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
	repo := media.NewRepo(db)
	h := &Handler{repo: NewRepo(db)}
	h.SetMediaCatalog(repo, nil)
	for _, c := range []string{externalServiceCollection, "project", "users", "cloudResource", "pveCustomerMedia"} {
		if err := db.C(c).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"svc", "other"} {
		if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, pgdoc.M{"_id": id, "config": map[string]any{"provider": "proxmox"}}); err != nil {
			t.Fatal(err)
		}
	}
	r := chi.NewRouter()
	r.Delete("/service/{id}", h.externalServiceDelete)
	remove := func(id string) *httptest.ResponseRecorder {
		return tuDo(r, http.MethodDelete, "/service/"+id, "", &httpx.RequestContext{SigV4KeyID: "pk"})
	}
	refused := func(why string, w *httptest.ResponseRecorder) {
		t.Helper()
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, "svc")
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "ISO files") || err != nil || doc == nil {
			t.Fatalf("%s: %d %s, provider %v %v", why, w.Code, w.Body, doc, err)
		}
	}

	// An import that is being admitted holds the lock: the delete waits for it and then sees its row.
	row := media.Row{ID: pgdoc.NewID(), ServiceID: "svc", State: media.Fetching, Source: media.CatalogSource}
	answer := make(chan *httptest.ResponseRecorder, 1)
	if err := db.WithTx(ctx, func(tx context.Context) error {
		if err := db.LockXact(tx, media.AdmissionLock); err != nil {
			return err
		}
		go func() { answer <- remove("svc") }()
		select {
		case w := <-answer:
			t.Errorf("the delete did not wait for the import: %d %s", w.Code, w.Body)
		case <-time.After(500 * time.Millisecond):
		}
		return repo.Insert(tx, &row)
	}); err != nil || t.Failed() {
		t.Fatal(err)
	}
	refused("an import admitted at the same time", <-answer)
	if w := remove("other"); w.Code != http.StatusOK {
		t.Fatalf("another provider: %d %s", w.Code, w.Body)
	}
	for _, state := range []string{media.Checking, media.Ready, media.Failed} {
		if _, err := repo.Edit(ctx, "svc", "", row.ID, func(m *media.Row) error { m.State = state; return nil }); err != nil {
			t.Fatal(err)
		}
		refused(state, remove("svc"))
	}
	if _, err := db.C("pveCustomerMedia").DeleteByID(ctx, row.ID); err != nil {
		t.Fatal(err)
	}
	if w := remove("svc"); w.Code != http.StatusOK {
		t.Fatalf("without ISO files: %d %s", w.Code, w.Body)
	}
}
