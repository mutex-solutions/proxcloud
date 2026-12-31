package admin

import (
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestRunnerFleetGate(t *testing.T) {
	h := &Handler{adminIssuer: "operator-realm"}
	r := chi.NewRouter()
	h.Routes(r)
	const path = "/admin/runners/fleet"
	if w := tuDo(r, "GET", path, "", &httpx.RequestContext{Sub: "tenant", Issuer: "tenant-realm"}); w.Code != http.StatusForbidden {
		t.Fatalf("tenant: %d", w.Code)
	}
	if w := tuDo(r, "GET", path, "", &httpx.RequestContext{SigV4KeyID: "pk"}); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unwired: %d", w.Code)
	}
}

func TestRunnerSiteViews(t *testing.T) {
	until := time.Date(2027, 1, 14, 0, 0, 0, 0, time.UTC)
	h := &Handler{}
	h.SetRunnerSites(map[string]time.Time{"lab": until, "measured": {}})
	got := runnerSiteViews(h.runnerSites)
	if got["lab"]["evidence"] != "trial" || got["lab"]["trialUntil"] != until || got["measured"]["evidence"] != "pass" || len(got["measured"]) != 1 {
		t.Fatalf("%v", got)
	}
}
