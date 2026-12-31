package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestMediaCatalogRoutesDoNotReachStoreWithoutOperator(t *testing.T) {
	h := &Handler{adminIssuer: "operator-issuer", adminClientID: "operator-client"}
	r := chi.NewRouter()
	h.routeMediaCatalog(r)
	for _, test := range []struct{ method, path string }{
		{"GET", "/service/site/media-attempts"},
		{"POST", "/service/site/media-attempts/row/resolve"},
		{"GET", "/service/site/media-catalog"},
		{"PUT", "/service/site/media-catalog/row/licence"},
	} {
		for _, rc := range []*httpx.RequestContext{nil, {Sub: "tenant", Issuer: "tenant-issuer"},
			{Sub: "tenant", Issuer: "operator-issuer", Azp: "operator-client", ProjectToken: &httpx.ProjectToken{ProjectID: "tenant"}}} {
			req := httptest.NewRequest(test.method, test.path, nil)
			if rc != nil {
				req = req.WithContext(httpx.WithRC(req.Context(), rc))
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("%s %s: unauthorized status %d", test.method, test.path, w.Code)
			}
		}
	}
}

func TestMediaCatalogNoRemovalWithoutTrustedImportReceipt(t *testing.T) {
	r := chi.NewRouter()
	(&Handler{}).routeMediaCatalog(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/service/site/media-catalog/row", nil))
	if w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("unexpected catalog deletion route: %d", w.Code)
	}
}

func TestMediaCatalogLicenceRequiresExplicitAcknowledgementOnly(t *testing.T) {
	for _, body := range []string{`{}`, `{"acceptedLicence":false}`, `{"acceptedLicence":true,"sourceUrl":"https://example.invalid"}`,
		`{"acceptedLicence":true,"operator":"other"}`, `{"acceptedLicence":true,"projectId":"p"}`, `{"acceptedLicence":true} {}`} {
		if err := readCatalogLicence(httptest.NewRecorder(), httptest.NewRequest("PUT", "/", strings.NewReader(body))); err == nil {
			t.Fatalf("unsupported body accepted: %s", body)
		}
	}
	if err := readCatalogLicence(httptest.NewRecorder(), httptest.NewRequest("PUT", "/", strings.NewReader(`{"acceptedLicence":true}`))); err != nil {
		t.Fatal(err)
	}
}

func TestMediaCatalogOperatorViewAndRefusalsDoNotExposeClaims(t *testing.T) {
	p := media.CatalogProvenance{SourceURL: "private-url", ReleaseID: "test"}
	row := media.Row{ID: "row", ServiceID: "site", State: media.Ready, SHA256: "sum", Source: media.CatalogSource,
		UsedBy: []string{"private-project-server"}, PendingAttach: map[string]string{"private-project-server": "private-nonce"},
		CatalogProvenance: &p, CatalogLicence: &media.CatalogLicence{By: "operator-sub", At: time.Now(), Provenance: p, ISOSHA256: "sum"}}
	view := viewCatalogMedia(row, true)
	b, err := json.Marshal(view)
	if err != nil || !view.InUse || view.Visible || view.Approved || view.AcknowledgedBy != "operator-sub" || strings.Contains(string(b), "private-") {
		t.Fatalf("unexpected operator view: %s (%v)", b, err)
	}
	for _, test := range []struct {
		err  error
		code int
	}{{media.ErrNotFound, 404}, {media.ErrCatalogUnverified, 409}, {media.ErrState, 409}} {
		w := httptest.NewRecorder()
		if !writeCatalogError(w, test.err) || w.Code != test.code || strings.Contains(w.Body.String(), "private-") {
			t.Fatalf("err=%v result=%d %s", test.err, w.Code, w.Body.String())
		}
	}
}
