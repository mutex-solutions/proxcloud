package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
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

func TestReleaseRunnerSlotGate(t *testing.T) {
	h := &Handler{adminIssuer: "operator-realm"}
	r := chi.NewRouter()
	h.Routes(r)
	const path = "/admin/runners/slots/slot"
	if w := tuDo(r, "DELETE", path, "", &httpx.RequestContext{Sub: "tenant", Issuer: "tenant-realm"}); w.Code != http.StatusForbidden {
		t.Fatalf("tenant: %d", w.Code)
	}
	if w := tuDo(r, "DELETE", path, "", &httpx.RequestContext{Issuer: "operator-realm"}); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unwired: %d", w.Code)
	}
	if auditSkip("/api/v1" + path) {
		t.Fatal("a release leaves no audit event")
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

func TestRunnerPoolViewSaysWhyAPoolStands(t *testing.T) {
	got := runnerPoolView(runners.Pool{ID: "p1", State: runners.Draining, BootFailures: 3, DrainReason: runners.DrainPublicGroup}, map[string]int{runners.Busy: 1})
	if got["bootFailures"] != 3 || got["drainReason"] != runners.DrainPublicGroup || got["counts"].(map[string]int)[runners.Busy] != 1 {
		t.Fatalf("%v", got)
	}
	if _, ok := got["binding"]; ok {
		t.Fatal("the grant of the organization must stay out of the fleet view")
	}
}

func TestPrepareRunnerSiteGate(t *testing.T) {
	h := &Handler{adminIssuer: "operator-realm"}
	r := chi.NewRouter()
	h.Routes(r)
	const path = "/admin/runners/prepare"
	const body = `{"serviceId":"compute","nodes":["pve1"],"cidr":"10.35.2.0/24","gateway":"10.35.2.1"}`
	operator := &httpx.RequestContext{Issuer: "operator-realm"}
	if w := tuDo(r, "POST", path, body, &httpx.RequestContext{Sub: "tenant", Issuer: "tenant-realm"}); w.Code != http.StatusForbidden {
		t.Fatalf("tenant: %d", w.Code)
	}
	if w := tuDo(r, "POST", path, body[:len(body)-1]+`,"qualified":true}`, operator); w.Code != http.StatusBadRequest {
		t.Fatalf("unexpected approval input: %d", w.Code)
	}
	if w := tuDo(r, "POST", path, body, operator); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unwired: %d", w.Code)
	}
	h.SetPlatformSDNLock(func(context.Context, context.Context, time.Duration) (context.Context, func(), bool, error) {
		return nil, nil, false, nil
	})
	h.cloud, h.esSvc = &cloud.Repo{}, &externalservice.Service{}
	h.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) {
		t.Fatal("reached provider without the SDN lock")
		return nil, nil
	})
	if w := tuDo(r, "POST", path, body, operator); w.Code != http.StatusConflict || w.Header().Get("Retry-After") == "" {
		t.Fatalf("busy SDN lock: %d %v", w.Code, w.Header())
	}
}

func TestRunnerSiteDraftGate(t *testing.T) {
	h := &Handler{adminIssuer: "operator-realm"}
	r := chi.NewRouter()
	h.Routes(r)
	const path = "/admin/runners/site-draft"
	const body = `{"serviceId":"compute","nodes":["pve1"],"cidr":"10.35.2.0/24","gateway":"10.35.2.1","cases":[{"id":"S0","result":"trial"}]}`
	operator := &httpx.RequestContext{Issuer: "operator-realm"}
	for _, tc := range []struct {
		name, body string
		caller     *httpx.RequestContext
		want       int
	}{
		{"tenant", body, &httpx.RequestContext{Sub: "tenant", Issuer: "tenant-realm"}, http.StatusForbidden},
		{"own fingerprint", body[:len(body)-1] + `,"providerGeneration":"x"}`, operator, http.StatusBadRequest},
		{"unknown case field", strings.Replace(body, `"id"`, `"approved":true,"id"`, 1), operator, http.StatusBadRequest},
		{"no node", strings.Replace(body, `"pve1"`, ``, 1), operator, http.StatusBadRequest},
		{"unwired", body, operator, http.StatusServiceUnavailable},
	} {
		if w := tuDo(r, "POST", path, tc.body, tc.caller); w.Code != tc.want {
			t.Errorf("%s: %d %s", tc.name, w.Code, w.Body)
		}
	}
	h.SetRunnerSiteDraft(func(context.Context, *externalservice.ExternalService, project.RunnerSiteRequest) project.RunnerSiteDraft {
		t.Error("drafted for an unknown provider")
		return project.RunnerSiteDraft{}
	})
	if w := tuDo(r, "POST", path, body, operator); w.Code != http.StatusNotFound {
		t.Errorf("unknown provider: %d", w.Code)
	}
	if !auditSkip("/api/v1" + path) {
		t.Error("a draft changes nothing, but would be audited as a create")
	}
}

func TestRunnerPrepareErrKeepsReason(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		want   string
	}{
		{&pve.ConflictError{Msg: "grant Sys.Audit"}, http.StatusConflict, "grant Sys.Audit"},
		{errors.Join(pve.ErrRunnerVMIdentity, &pve.ConflictError{Msg: "the pool changed"}), http.StatusConflict, "the pool changed"},
		{fmt.Errorf("apply: %w", &pve.ApplyRefused{Reason: "node pve1 has a network edit"}), http.StatusConflict, "node pve1 has a network edit"},
		{pve.ErrRunnerVMIdentity, http.StatusConflict, "Cannot verify"},
		{fmt.Errorf("create the runner zone: %w", &pve.APIError{Status: 403, Message: "Permission check failed"}), http.StatusServiceUnavailable, "create the runner zone: pve: 403 Permission check failed"},
	} {
		got := runnerPrepareErr(tc.err)
		if got.Status != tc.status || !strings.Contains(got.Msg, tc.want) || got.Cause != tc.err { // the cause is what gets logged
			t.Errorf("%v: %+v", tc.err, got)
		}
	}
}

// The fleet names a slot whose clone nobody saw, so that the operator can look for the VM and then give the slot back.
func TestPGReleaseRunnerSlot(t *testing.T) {
	db := templateUpdatesDB(t)
	if err := runners.NewStore(db).Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	v := runners.VM{ID: "lost", PoolID: "pool", State: runners.Removing, VMID: 150, Cluster: "ca", BuildName: "pc-build-1800000000-0123456789ab", CloneAt: time.Now().UTC().Add(-time.Hour),
		Placement: runners.Placement{ServiceID: "compute", Node: "pve1"}}
	seen := v
	seen.ID, seen.UUID = "seen", "owned"
	for id, doc := range map[string]runners.VM{v.ID: v, seen.ID: seen} {
		if err := db.C("runner_vm").Upsert(t.Context(), id, doc); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.C("runner_pool").Upsert(t.Context(), "pool", runners.Pool{ID: "pool", ProjectID: "p", State: runners.Draining, Config: runners.Config{Name: "pool", ServiceID: "compute"}}); err != nil {
		t.Fatal(err)
	}
	h := &Handler{adminIssuer: "operator-realm", cloud: cloud.NewRepo(db)}
	r := chi.NewRouter()
	h.Routes(r)
	do := func(method, path string) (int, string) {
		w := tuDo(r, method, "/admin/runners/"+path, "", &httpx.RequestContext{Issuer: "operator-realm"})
		return w.Code, w.Body.String()
	}
	if code, body := do("GET", "fleet"); code != http.StatusOK || strings.Count(body, `"vmid":150`) != 1 || !strings.Contains(body, `"id":"lost"`) || !strings.Contains(body, v.BuildName) {
		t.Fatal(code, body)
	}
	for id, want := range map[string]int{"seen": http.StatusConflict, "lost": http.StatusOK, "another": http.StatusNotFound} {
		if code, body := do("DELETE", "slots/"+id); code != want {
			t.Fatal(id, code, body)
		}
	}
	if code, body := do("GET", "fleet"); code != http.StatusOK || !strings.Contains(body, `"unproven":[]`) || !strings.Contains(body, `"live":1`) {
		t.Fatal(code, body)
	}
}
