//go:build integration

package integration

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type providerPage struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
	NextMarker *string `json:"next_marker"`
}

func getProviderPage(t *testing.T, db *pgdoc.DB, query string) providerPage {
	t.Helper()
	h := adminapi.NewHandler(db, org.NewRepo(db), user.NewRepo(db), externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("dev-key")),
		audit.NewService(audit.NewRepo(db), slog.Default()), "", "")
	r := chi.NewRouter()
	h.Routes(r)
	req := httptest.NewRequest(http.MethodGet, "/service_providers?"+query, nil)
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /service_providers?%s: %d %s", query, w.Code, w.Body.String())
	}
	var out providerPage
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (p providerPage) ids() string {
	ids := make([]string, 0, len(p.Data))
	for _, d := range p.Data {
		ids = append(ids, d.ID)
	}
	return strings.Join(ids, ",")
}

// Following next_marker visits each provider once, in id order, and ends.
func TestServiceProviderPagingVisitsEachOnceInIDOrder(t *testing.T) {
	db := freshPG(t)
	for _, id := range []string{"sp-c", "sp-e", "sp-a", "sp-d", "sp-b"} {
		mustInsert(t, db, "externalService", pgdoc.M{"_id": id, "type": externalservice.TypeCloud, "name": id, "config": pgdoc.M{}})
	}
	for _, limit := range []int{1, 2, 5} {
		var seen []string
		marker := ""
		for i := 0; ; i++ {
			if i > 5 {
				t.Fatalf("limit %d: still a next_marker after %d pages, seen %v", limit, i, seen)
			}
			p := getProviderPage(t, db, "limit="+strconv.Itoa(limit)+"&marker="+marker)
			if p.ids() != "" {
				seen = append(seen, p.ids())
			}
			if p.NextMarker == nil {
				break
			}
			marker = *p.NextMarker
		}
		if got := strings.Join(seen, ","); got != "sp-a,sp-b,sp-c,sp-d,sp-e" {
			t.Errorf("limit %d: pages visited %q, want sp-a,sp-b,sp-c,sp-d,sp-e", limit, got)
		}
	}

	// The marker is inclusive, as on every other list: the last id is a last page of one.
	if p := getProviderPage(t, db, "limit=1&marker=sp-e"); p.ids() != "sp-e" || p.NextMarker != nil {
		t.Errorf("marker=sp-e: %q next_marker %v, want sp-e and none", p.ids(), p.NextMarker)
	}
	// A marker that is no id starts at the next id after it, or is past them all.
	if p := getProviderPage(t, db, "limit=2&marker=sp-bb"); p.ids() != "sp-c,sp-d" || p.NextMarker == nil || *p.NextMarker != "sp-e" {
		t.Errorf("marker=sp-bb: %q next_marker %v, want sp-c,sp-d and sp-e", p.ids(), p.NextMarker)
	}
	if p := getProviderPage(t, db, "limit=2&marker=zzz"); p.ids() != "" || p.NextMarker != nil {
		t.Errorf("marker=zzz: %q next_marker %v, want an empty page and none", p.ids(), p.NextMarker)
	}
}
