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
	h.SetPlatformSDNLock(func(context.Context) (context.Context, func(), bool, error) { return nil, nil, false, nil })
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
