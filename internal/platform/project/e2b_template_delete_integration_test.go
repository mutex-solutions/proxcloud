//go:build integration

package project

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// A template whose files the build storage did not delete keeps its record, so that the next try can go on: the owner's for a
// template, the minutely job's for the snapshot of a paused sandbox, which nobody else sees.
func TestTemplateDeletionGoesOnAfterAStoreError(t *testing.T) {
	h, ctx, _ := consoleSessionFixture(t)
	f := &pagedS3{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	ss := sandbox.NewWithAPI(&portImportAPI{pods: map[string]map[string]any{}}, sandbox.Config{Envd: true, Domain: "sandbox.example.org", TemplateRegistry: "registry.example.org/t",
		BuildStorage: sandbox.BuildStorage{Endpoint: srv.URL, Bucket: "b", AccessKey: "a", SecretKey: "s"}}, "svc")
	h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) { return ss, nil }
	for _, internal := range []bool{false, true} {
		f.keys, f.refuse = []string{"p/t/a.tar", "p/t/b.tar"}, map[string]bool{"GET p/t/a.tar": true}
		doc := &sandboxTemplateDoc{ID: "t", Name: "app", ProjectID: "p", ServiceID: "svc", Internal: internal}
		if internal {
			doc.Kind = "snapshot"
		}
		if err := h.sbTemplates.Upsert(ctx, doc.ID, doc); err != nil {
			t.Fatal(err)
		}
		if err := h.deleteTemplate(ctx, ss, doc); !errors.Is(err, errContextsLeft) {
			t.Fatalf("internal %v: the second page was refused: %v", internal, err)
		}
		var kept sandboxTemplateDoc
		if found, err := h.sbTemplates.Get(ctx, "t", &kept); err != nil || !found || !kept.Deleting || strings.Join(f.keys, " ") != "p/t/b.tar" {
			t.Fatalf("internal %v: after the error: found %v, %+v, %v, files %v", internal, found, kept, err, f.keys)
		}
		f.refuse = nil
		h.SyncSandboxBuilds(ctx)
		if !internal {
			if found, _ := h.sbTemplates.Get(ctx, "t", &kept); !found {
				t.Fatal("the job deleted a template that is its owner's to delete")
			}
			if err := h.deleteTemplate(ctx, ss, &kept); err != nil {
				t.Fatal(err)
			}
		}
		if found, err := h.sbTemplates.Get(ctx, "t", &kept); err != nil || found || len(f.keys) != 0 {
			t.Errorf("internal %v: after the next try: found %v, %v, files %v", internal, found, err, f.keys)
		}
	}
}

// An upload that began before its template was deleted ends after the first try: the record stays until the file it stored is
// gone too. Meanwhile the template gives no upload URL and takes no other upload.
func TestTemplateDeletionWaitsForARunningUpload(t *testing.T) {
	h, ctx, _ := consoleSessionFixture(t)
	h.sandboxGates = func(context.Context, *externalservice.ExternalService) []sandbox.Gate {
		return []sandbox.Gate{{Name: "fixture", OK: true}}
	}
	f := &pagedS3{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	ss := sandbox.NewWithAPI(&portImportAPI{pods: map[string]map[string]any{}}, sandbox.Config{Envd: true, Domain: "sandbox.example.org", TemplateRegistry: "registry.example.org/t",
		BuildStorage: sandbox.BuildStorage{Endpoint: srv.URL, Bucket: "b", AccessKey: "a", SecretKey: "s"}}, "svc")
	h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) { return ss, nil }
	doc := &sandboxTemplateDoc{ID: "t", Name: "app", ProjectID: "p", ServiceID: "svc", UploadKey: "test"}
	if err := h.sbTemplates.Upsert(ctx, doc.ID, doc); err != nil {
		t.Fatal(err)
	}
	proj, err := h.svc.repo.FindByID(ctx, "p")
	if err != nil || proj == nil {
		t.Fatal(proj, err)
	}
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil || es == nil {
		t.Fatal(es, err)
	}
	router := chi.NewRouter()
	router.Put("/templates/{templateID}/files/{hash}/upload", h.e2bTemplateUpload)
	router.With(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), e2bCtxKey{}, &e2bCaller{proj: proj, es: es, ss: ss})))
		})
	}).Get("/templates/{templateID}/files/{hash}", h.e2bTemplateFile)
	api := httptest.NewServer(router)
	defer api.Close()
	call := func(method, path string, body io.Reader) int {
		req, _ := http.NewRequest(method, api.URL+"/templates/t/files/"+path, body)
		if body != nil {
			req.ContentLength = 2
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return 0
		}
		defer res.Body.Close()
		return res.StatusCode
	}
	put := func(hash string, body io.Reader) int {
		expires := time.Now().Add(time.Minute).Unix()
		return call(http.MethodPut, fmt.Sprintf("%s/upload?expires=%d&token=%s", hash, expires, uploadSignature(doc, hash, expires)), body)
	}
	if code := call(http.MethodGet, "0123456789", nil); code != http.StatusCreated {
		t.Errorf("an upload URL of a template in use: %d", code)
	}

	body, rest := io.Pipe()
	defer rest.Close()
	stored := make(chan int, 1)
	go func() { stored <- put("0123456789", struct{ io.Reader }{body}) }()
	if _, err := rest.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if n, err := h.sbTemplates.DB().C(contextUploads).Count(ctx, nil); err != nil || time.Now().After(end) {
			t.Fatal("the upload did not begin", err)
		} else if n == 1 {
			break
		}
	}
	deletes := func() error {
		cur := *doc
		return h.deleteTemplate(ctx, ss, &cur)
	}
	if err := deletes(); !errors.Is(err, errContextRunning) {
		t.Errorf("a delete beside an upload: %v", err)
	}
	if code := call(http.MethodGet, "abcdefghij", nil); code != http.StatusConflict {
		t.Errorf("an upload URL of a template that is being deleted: %d, want 409", code)
	}
	if code := put("abcdefghij", strings.NewReader("xy")); code != http.StatusConflict {
		t.Errorf("an upload to a template that is being deleted: %d, want 409", code)
	}
	if _, err := rest.Write([]byte("b")); err != nil {
		t.Fatal(err)
	}
	if code := <-stored; code != http.StatusOK {
		t.Errorf("the upload that had begun: %d", code)
	}
	if len(f.keys) != 1 {
		t.Errorf("files %v, want the one of the upload", f.keys)
	}
	if err := deletes(); err != nil {
		t.Errorf("the delete after the upload: %v", err)
	}
	if found, err := h.sbTemplates.Get(ctx, "t", &sandboxTemplateDoc{}); err != nil || found || len(f.keys) != 0 {
		t.Errorf("after the delete: found %v, %v, files %v", found, err, f.keys)
	}
}
