package job

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// The admin job endpoints are how an operator runs a job on demand once the /debug/* triggers are
// off, so each one must reach its runner on its own, with no management-port wiring. Mounted under
// /api/v1 as the app router does.
func TestAdminJobEndpointsRunTheirJob(t *testing.T) {
	ran := map[string]string{}
	runner := func(name string) func(context.Context) error {
		return func(context.Context) error { ran[name] = "ran"; return nil }
	}
	h := NewHandler(Runners{
		Charge:           func(_ context.Context, tu string) error { ran["charge"] = tu; return nil },
		Metrics:          runner("metrics"),
		ServicesSync:     func(context.Context, string) (int, bool, error) { ran["sync"] = "ran"; return 0, false, nil },
		Collect:          runner("collect"),
		SavingsExpire:    runner("savings-expire"),
		ReminderSchedule: runner("reminder-schedule"),
		ReminderDispatch: runner("reminder-dispatch"),
		TransactionScan:  runner("txn-scan"),
	}, func(http.ResponseWriter, *http.Request, string) bool { return true })
	r := chi.NewRouter()
	r.Route("/api/v1", h.Routes)

	for _, tc := range []struct {
		path, job, want string
		code            int
	}{
		{"/api/v1/admin/job/billing/rate?timeUnit=hour", "charge", "hour", http.StatusAccepted},
		{"/api/v1/admin/job/billing/rate", "charge", "", http.StatusBadRequest}, // timeUnit is required
		{"/api/v1/admin/job/usage/metrics", "metrics", "ran", http.StatusAccepted},
		{"/api/v1/admin/job/external-service/sync", "sync", "ran", http.StatusAccepted},
		{"/api/v1/admin/job/collect", "collect", "ran", http.StatusAccepted},
		{"/api/v1/admin/job/savings-contracts/expiry-check", "savings-expire", "ran", http.StatusAccepted},
		{"/api/v1/admin/job/savings-contracts/reminder-check", "reminder-schedule", "ran", http.StatusAccepted},
		{"/api/v1/admin/job/notifications/reminder", "reminder-dispatch", "ran", http.StatusAccepted},
		{"/api/v1/admin/job/transactions/sync", "txn-scan", "ran", http.StatusAccepted},
	} {
		clear(ran)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, nil))
		if rec.Code != tc.code {
			t.Errorf("POST %s = %d, want %d", tc.path, rec.Code, tc.code)
		}
		if tc.job == "sync" && rec.Body.Len() != 0 {
			t.Errorf("unscoped sync returned %s, want an empty body", rec.Body.String())
		}
		if ran[tc.job] != tc.want {
			t.Errorf("POST %s: job %s = %q, want %q", tc.path, tc.job, ran[tc.job], tc.want)
		}
	}
}

func TestSyncReportsOnlyTheRequestedProvider(t *testing.T) {
	r := chi.NewRouter()
	NewHandler(Runners{ServicesSync: func(_ context.Context, id string) (int, bool, error) {
		return 12, id == "first", nil // the job synced resources even when it skipped the second provider
	}}, func(http.ResponseWriter, *http.Request, string) bool { return true }).Routes(r)
	for _, id := range []string{"first", "second"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/job/external-service/sync?serviceId="+id, nil))
		var body struct{ Data map[string]any }
		if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Data["serviceId"] != id || body.Data["ready"] != (id == "first") {
			t.Errorf("sync %s: %d %s", id, rec.Code, rec.Body.String())
		}
	}
}

// A trigger that the operator's role does not allow runs nothing.
func TestAdminJobEndpointsAskForAPermission(t *testing.T) {
	ran := false
	run := func(context.Context) error { ran = true; return nil }
	asked := ""
	r := chi.NewRouter()
	NewHandler(Runners{
		Charge: func(context.Context, string) error { ran = true; return nil }, Metrics: run, Collect: run, SavingsExpire: run,
		ReminderSchedule: run, ReminderDispatch: run, TransactionScan: run,
		ServicesSync:        func(context.Context, string) (int, bool, error) { ran = true; return 0, false, nil },
		CloudResourceExists: func(context.Context, string, string) (bool, error) { ran = true; return true, nil },
	}, func(w http.ResponseWriter, _ *http.Request, key string) bool {
		asked = key
		w.WriteHeader(http.StatusForbidden)
		return false
	}).Routes(r)
	n := 0
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		n++
		asked = ""
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, route+"?timeUnit=hour", nil))
		if rec.Code != http.StatusForbidden || asked == "" || ran {
			t.Errorf("%s %s = %d, asked for %q, ran %t", method, route, rec.Code, asked, ran)
		}
		return nil
	})
	if err != nil || n < 18 {
		t.Fatalf("walked %d routes: %v", n, err)
	}
}

// The operator who runs a job reads why it failed, and the log has it too. A failed lookup is no job: its error stays in the log.
func TestAFailedJobIsAnsweredAndLogged(t *testing.T) {
	var log strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	fail := errors.New("provider-one does not answer")
	r := chi.NewRouter()
	NewHandler(Runners{
		Metrics:             func(context.Context) error { return fail },
		CloudResourceExists: func(context.Context, string, string) (bool, error) { return false, fail },
	}, func(http.ResponseWriter, *http.Request, string) bool { return true }).Routes(r)
	for _, tc := range []struct{ method, path, message string }{
		{http.MethodPost, "/admin/job/usage/metrics", fail.Error()},
		{http.MethodGet, "/admin/job/cloud-resource", "internal.error"},
	} {
		log.Reset()
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"message":"`+tc.message+`"`) {
			t.Errorf("%s: %d %s, want 500 %s", tc.path, rec.Code, rec.Body, tc.message)
		}
		if !strings.Contains(log.String(), fail.Error()) {
			t.Errorf("%s: the log lacks the error: %q", tc.path, log.String())
		}
	}
}
