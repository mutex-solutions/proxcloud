//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The charge reads billingConfiguration.settings.timeUnitLimits as whole numbers and caps each
// cadence at them, so the operator's writes refuse what it cannot use: a fraction (730.5 hours made
// every charge pass fail on "cannot unmarshal number 730.5"), a month above 1 (a month rule charged
// that many times), an hour above 744 or a minute above 44640 (more than a 31-day month), a unit
// that is not minute, hour or month. 0 keeps the default.
func TestAdminBillingConfigRefusesTimeUnitLimitsTheChargeCannotUse(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	id := mustInsertID(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "settings": pgdoc.M{"timeUnitLimits": pgdoc.M{"hour": 720}}})
	const iss, cid = "test-iss", "test-cid"
	h := newAdminRouter(db, iss, cid, nil)
	op := &httpx.RequestContext{Sub: "op-1", Email: "op@example.com", Issuer: iss, Azp: cid}
	body := func(limits string) string {
		return `{"baseCurrency":"USD","settings":{"timeUnitLimits":` + limits + `}}`
	}
	stored := func() map[string]int {
		t.Helper()
		limits, err := billing.NewRepo(db).TimeUnitLimits(ctx)
		if err != nil {
			t.Fatalf("the charge's read of timeUnitLimits fails: %v", err)
		}
		return limits
	}

	for _, limits := range []string{
		`{"month":2}`, `{"hour":730.5}`, `{"hour":745}`, `{"minute":44641}`, `{"hour":-1}`,
		`{"hour":"744"}`, `{"day":31}`, `[744]`,
	} {
		for _, req := range [][2]string{{http.MethodPut, "/admin/billing/configuration/" + id}, {http.MethodPost, "/admin/billing/configuration"}} {
			if w := doAdmin(h, op, req[0], req[1], body(limits)); w.Code != http.StatusBadRequest {
				t.Errorf("%s timeUnitLimits %s: status %d, want 400 (%s)", req[0], limits, w.Code, w.Body)
			}
		}
		if got := stored(); got["hour"] != 720 || len(got) != 1 {
			t.Fatalf("after a refused %s the stored limits are %v, want hour 720 alone", limits, got)
		}
		if n, _ := db.C("billingConfiguration").Count(ctx, pgdoc.M{}); n != 1 {
			t.Fatalf("a refused create with %s inserted a configuration (%d stored)", limits, n)
		}
	}

	for limits, want := range map[string]map[string]int{
		`{"hour":744}`:                          {"hour": 744},
		`{"minute":44640,"hour":744,"month":1}`: {"minute": 44640, "hour": 744, "month": 1},
		`{"hour":0,"month":0}`:                  {"hour": 0, "month": 0},
		`{"hour":null}`:                         {"hour": 0},
	} {
		if w := doAdmin(h, op, http.MethodPut, "/admin/billing/configuration/"+id, body(limits)); w.Code != http.StatusOK {
			t.Fatalf("timeUnitLimits %s: status %d, want 200 (%s)", limits, w.Code, w.Body)
		}
		got := stored()
		if len(got) != len(want) {
			t.Fatalf("timeUnitLimits %s stored as %v, want %v", limits, got, want)
		}
		for unit, n := range want {
			if got[unit] != n {
				t.Fatalf("timeUnitLimits %s stored as %v, want %v", limits, got, want)
			}
		}
	}
}
