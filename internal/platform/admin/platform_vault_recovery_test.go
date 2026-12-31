package admin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestVaultRecoveryRouteFences(t *testing.T) {
	const operator = "operator"
	h := Handler{adminIssuer: operator, adminClientID: "console", platform: &platformlife.Store{}}
	for name, tc := range map[string]struct {
		rc   *httpx.RequestContext
		want int
	}{
		"anonymous":      {nil, 403},
		"sigv4":          {&httpx.RequestContext{Sub: "admin", SigV4KeyID: "a"}, 403},
		"project":        {&httpx.RequestContext{Sub: "admin", ProjectToken: &httpx.ProjectToken{}}, 403},
		"pat":            {&httpx.RequestContext{Sub: "admin", PAT: true}, 403},
		"customer realm": {&httpx.RequestContext{Sub: "user", Issuer: "customer"}, 403},
		"no Vault":       {&httpx.RequestContext{Sub: "user", Issuer: operator, Azp: "console"}, 503},
	} {
		for _, route := range []func(*httptest.ResponseRecorder){
			func(w *httptest.ResponseRecorder) { h.platformVaultRecovery(w, vaultRecoveryCall(tc.rc, "GET", "")) },
			func(w *httptest.ResponseRecorder) { h.platformVaultRecover(w, vaultRecoveryCall(tc.rc, "POST", "{}")) },
			func(w *httptest.ResponseRecorder) {
				h.platformVaultRecoverContinue(w, vaultRecoveryCall(tc.rc, "POST", "{}"))
			},
			func(w *httptest.ResponseRecorder) {
				h.platformVaultRecoverAbandon(w, vaultRecoveryCall(tc.rc, "POST", "{}"))
			},
		} {
			w := httptest.NewRecorder()
			if route(w); w.Code != tc.want || w.Header().Get("Cache-Control") != "no-store" {
				t.Error(name, w.Code, w.Header())
			}
		}
	}
	for _, path := range []string{"recovery", "recovery/continue", "recovery/abandon"} {
		if !auditSkip("/api/v1/admin/platform/installations/pi-0123abcd/vault/" + path) {
			t.Error("generic audit would add a second row", path)
		}
	}
}

func vaultRecoveryCall(rc *httpx.RequestContext, method, body string) *http.Request {
	route := chi.NewRouteContext()
	route.URLParams.Add("id", "pi-1234abcd")
	req := httptest.NewRequest(method, "/", strings.NewReader(body))
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, route)
	if rc != nil {
		ctx = httpx.WithRC(ctx, rc)
	}
	return req.WithContext(ctx)
}

type fakeVaultRecovery struct {
	vaultRecovery
	action platformlife.VaultRecoveryAction
	err    error
	busy   bool
	calls  []string
}

func (f *fakeVaultRecovery) VaultRecovery(context.Context, string) (platformlife.VaultRecoveryView, error) {
	f.calls = append(f.calls, "read")
	return platformlife.VaultRecoveryView{ClusterID: "cluster"}, f.err
}

func (f *fakeVaultRecovery) RestoreVault(_ context.Context, _, _ string, begin func() error) (platformlife.VaultRecoveryAction, error) {
	if f.busy {
		return "", platformlife.ErrVaultBusy
	}
	if err := begin(); err != nil {
		return "", err
	}
	f.calls = append(f.calls, "restore")
	return f.action, f.err
}

func TestVaultRecoveryRequests(t *testing.T) {
	f := &fakeVaultRecovery{}
	h := Handler{adminIssuer: "operator", adminClientID: "console", platform: &platformlife.Store{}, audit: audit.NewService(nil, nil), vaultRecovery: f}
	rc := &httpx.RequestContext{Sub: "user", Issuer: "operator", Azp: "console"}
	const at = "2026-12-31T06:00:00.123456Z"
	for name, body := range map[string]string{
		"nothing":       `{}`,
		"other confirm": `{"rev":1,"snapshot":"` + at + `","kitChallenge":"x","confirm":"RESTORE VAULT pi-1234abcd FROM 2026-12-31T00:00:00Z"}`,
		"no kit":        `{"rev":1,"snapshot":"` + at + `","confirm":"RESTORE VAULT pi-1234abcd FROM ` + at + `"}`,
		"unknown field": `{"rev":1,"force":true}`,
	} {
		w := httptest.NewRecorder()
		if h.platformVaultRecover(w, vaultRecoveryCall(rc, "POST", body)); w.Code != 400 {
			t.Error(name, w.Code, w.Body)
		}
	}
	for name, body := range map[string]string{
		"nothing":       `{}`,
		"no word":       `{"caseId":"case","confirm":"ABANDON RECOVERY OF VAULT pi-1234abcd","portalUntouched":true}`,
		"other confirm": `{"caseId":"case","confirm":"ABANDON VAULT pi-1234abcd","portalUntouched":true,"journalUntouched":true}`,
	} {
		w := httptest.NewRecorder()
		if h.platformVaultRecoverAbandon(w, vaultRecoveryCall(rc, "POST", body)); w.Code != 400 {
			t.Error("abandon:", name, w.Code, w.Body)
		}
	}
	w := httptest.NewRecorder()
	if h.platformVaultRecoverContinue(w, vaultRecoveryCall(rc, "POST", `{}`)); w.Code != 400 || len(f.calls) != 0 {
		t.Error("no case", w.Code, f.calls)
	}
	w = httptest.NewRecorder()
	if h.platformVaultRecovery(w, vaultRecoveryCall(rc, "GET", "")); w.Code != 200 || !strings.Contains(w.Body.String(), `"clusterId":"cluster"`) {
		t.Error("preview", w.Code, w.Body)
	}
	f.err = errors.New("upstream-private")
	w = httptest.NewRecorder()
	if h.platformVaultRecovery(w, vaultRecoveryCall(rc, "GET", "")); w.Code != 409 || strings.Contains(w.Body.String(), "upstream-private") {
		t.Error("failed preview", w.Code, w.Body)
	}
}

// The background restore starts only with its audit row and writes how it ended.
func TestVaultRestoreAudit(t *testing.T) {
	for name, tc := range map[string]struct {
		f     fakeVaultRecovery
		lose  bool
		order []string
	}{
		"done":     {fakeVaultRecovery{action: platformlife.VaultRebuildGrants}, false, []string{"INTENT:", audit.OutcomeSuccess + ":rebuild_grants"}},
		"failed":   {fakeVaultRecovery{err: errors.New("lost reply")}, false, []string{"INTENT:", audit.OutcomeFailure + ":"}},
		"busy":     {fakeVaultRecovery{busy: true}, false, nil},
		"no audit": {fakeVaultRecovery{}, true, []string{"INTENT:", audit.OutcomeFailure + ":"}},
	} {
		var order []string
		restoreVault(t.Context(), &tc.f, func(_ context.Context, outcome, phase string) error {
			if order = append(order, outcome+":"+phase); tc.lose {
				return errors.New("audit store")
			}
			return nil
		}, "pi-1234abcd", "case")
		if !slices.Equal(order, tc.order) || (len(tc.f.calls) == 1) != (name == "done" || name == "failed") {
			t.Error(name, order, tc.f.calls)
		}
	}
}
