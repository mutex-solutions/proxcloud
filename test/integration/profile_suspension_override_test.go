//go:build integration

package integration

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
)

// The console's per-profile card "Overrides the platform suspension configuration for this billing profile only": with the
// platform policy off, a profile whose own policy is on (BALANCE, suspend at -100) and owes 150 is suspended by the pass.
func TestProfileSuspensionOverrideWithPlatformPolicyOff(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	profileID := pgdoc.NewID()
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": profileID, "status": billing.StatusActive, "currency": "USD",
		"overwriteSuspension": true,
		"suspensionConfiguration": pgdoc.M{"enabled": true, "type": "BALANCE",
			"suspendedAt": pgdoc.M{"balance": decimalOf(t, "-100"), "days": 0}}})
	mustInsert(t, db, "bill", pgdoc.M{"billingProfileId": profileID, "status": "SENT", "invoiceCurrency": "USD",
		"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "150")}}})
	repo := billing.NewRepo(db)
	n, err := billing.NewSuspensionJob(repo, nil).ExecuteDunning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := repo.FindByID(ctx, profileID)
	if n != 1 || p.Status != billing.StatusSuspended {
		t.Fatalf("suspended = %d, status = %s; want 1 and SUSPENDED (the profile's own policy is on)", n, p.Status)
	}

	// A payment of 200 brings it back within its own policy: the re-review a payment runs resumes it.
	mustInsert(t, db, "accountCredit", pgdoc.M{"billingProfileId": profileID, "amount": decimalOf(t, "200")})
	if err := billing.NewSuspensionJob(repo, nil).ReviewBillingProfile(ctx, p); err != nil {
		t.Fatal(err)
	}
	if p, _ := repo.FindByID(ctx, profileID); p.Status != billing.StatusActive {
		t.Fatalf("status after the payment = %s, want ACTIVE", p.Status)
	}
	if sp, _ := repo.FindFirstSuspensionByStatus(ctx, profileID, billing.SuspensionResolved); sp == nil {
		t.Fatal("the suspension process is not RESOLVED after the payment")
	}
}

// Who the pass suspends, platform policy on or off, for a profile owing 150 on a bill 20 days overdue. The platform's own
// policy suspends at -100.
func TestProfileSuspensionOverrideWhoIsSuspended(t *testing.T) {
	own := func(enabled bool, typ string, suspendedAt any) pgdoc.M {
		return pgdoc.M{"overwriteSuspension": true,
			"suspensionConfiguration": pgdoc.M{"enabled": enabled, "type": typ, "suspendedAt": suspendedAt}}
	}
	at := func(balance string) pgdoc.M { return pgdoc.M{"balance": decimalOf(t, balance), "days": 0} }
	reseller := own(true, "BALANCE", at("-100"))
	reseller["reseller"] = pgdoc.M{"enabled": true}
	switchedOff := own(true, "BALANCE", at("-100"))
	switchedOff["overwriteSuspension"] = false
	for _, c := range []struct {
		name       string
		platformOn bool
		profile    pgdoc.M
		want       string
	}{
		{"off, no policy of its own", false, pgdoc.M{}, billing.StatusActive},
		{"off, own BALANCE threshold reached", false, own(true, "BALANCE", at("-100")), billing.StatusSuspended},
		{"off, own DUE_DATE threshold reached", false, own(true, "DUE_DATE", pgdoc.M{"days": 10}), billing.StatusSuspended},
		{"off, own DUE_DATE threshold not reached", false, own(true, "DUE_DATE", pgdoc.M{"days": 30}), billing.StatusActive},
		{"off, own policy saved with the override switch off", false, switchedOff, billing.StatusActive},
		{"off, own policy disabled", false, own(false, "BALANCE", at("-100")), billing.StatusActive},
		{"off, own policy with no threshold", false, own(true, "BALANCE", nil), billing.StatusActive},
		{"off, own policy of an unknown mode", false, own(true, "WEEKLY", at("-100")), billing.StatusActive},
		{"off, reseller with its own policy", false, reseller, billing.StatusActive},
		{"on, no policy of its own", true, pgdoc.M{}, billing.StatusSuspended},
		{"on, own policy disabled", true, own(false, "BALANCE", at("-100")), billing.StatusActive},
		{"on, own threshold beyond the debt", true, own(true, "BALANCE", at("-200")), billing.StatusActive},
		{"on, reseller with no policy of its own", true, pgdoc.M{"reseller": pgdoc.M{"enabled": true}}, billing.StatusActive},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			db := freshPG(t)
			cfg := pgdoc.M{"baseCurrency": "USD"}
			if c.platformOn {
				cfg["suspensionConfiguration"] = pgdoc.M{"enabled": true, "type": "BALANCE", "suspendedAt": at("-100")}
			}
			mustInsert(t, db, "billingConfiguration", cfg)
			profileID := pgdoc.NewID()
			doc := pgdoc.M{"_id": profileID, "status": billing.StatusActive, "currency": "USD"}
			for k, v := range c.profile {
				doc[k] = v
			}
			mustInsert(t, db, "billingProfile", doc)
			mustInsert(t, db, "bill", pgdoc.M{"billingProfileId": profileID, "status": "SENT", "invoiceCurrency": "USD",
				"dueAt": time.Now().UTC().Add(-20 * 24 * time.Hour),
				"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "150")}}})
			repo := billing.NewRepo(db)
			if _, err := billing.NewSuspensionJob(repo, nil).ExecuteDunning(ctx); err != nil {
				t.Fatal(err)
			}
			if p, _ := repo.FindByID(ctx, profileID); p.Status != c.want {
				t.Fatalf("status = %s, want %s", p.Status, c.want)
			}
		})
	}
}

// A suspension an operator made on a profile with no warning under way, platform policy off and the profile's own policy on:
// a payment leaves it in place; it is lifted with Resume.
func TestProfileSuspensionOverridePaymentLeavesAnOperatorSuspensionWithNoWarning(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	profileID := pgdoc.NewID()
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": profileID, "status": billing.StatusActive, "currency": "USD",
		"overwriteSuspension": true,
		"suspensionConfiguration": pgdoc.M{"enabled": true, "type": "BALANCE",
			"suspendedAt": pgdoc.M{"balance": decimalOf(t, "-100"), "days": 0}}})
	repo := billing.NewRepo(db)
	p, _ := repo.FindByID(ctx, profileID)
	if err := billing.NewActivationService(repo, nil, slog.Default()).Suspend(ctx, p, billing.SourceAdmin); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, db, "accountCredit", pgdoc.M{"billingProfileId": profileID, "amount": decimalOf(t, "200")})
	if err := billing.NewSuspensionJob(repo, nil).ReviewBillingProfile(ctx, p); err != nil {
		t.Fatal(err)
	}
	if p, _ := repo.FindByID(ctx, profileID); p.Status != billing.StatusSuspended {
		t.Fatalf("status after the payment = %s, want SUSPENDED (an operator's suspension)", p.Status)
	}
}

// The override card saves an empty threshold field as 0. The comparison includes the limit, so with the platform policy off
// a balance threshold of 0 suspends a profile that owes nothing, and an overdue-days threshold of 0 suspends at the first
// overdue bill. This pins the product as it behaves.
func TestProfileSuspensionOverrideBlankCardFields(t *testing.T) {
	for _, c := range []struct {
		name    string
		policy  pgdoc.M
		owes    string
		dueAgo  time.Duration
		hasBill bool
	}{
		{"balance threshold 0, owes nothing", pgdoc.M{"type": "BALANCE", "suspendedAt": pgdoc.M{"balance": 0}}, "", 0, false},
		{"days threshold 0, a bill due an hour ago", pgdoc.M{"type": "DUE_DATE", "suspendedAt": pgdoc.M{"days": 0}}, "5", time.Hour, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			db := freshPG(t)
			mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
			c.policy["enabled"] = true
			profileID := pgdoc.NewID()
			mustInsert(t, db, "billingProfile", pgdoc.M{"_id": profileID, "status": billing.StatusActive, "currency": "USD",
				"overwriteSuspension": true, "suspensionConfiguration": c.policy})
			if c.hasBill {
				mustInsert(t, db, "bill", pgdoc.M{"billingProfileId": profileID, "status": "SENT", "invoiceCurrency": "USD",
					"dueAt": time.Now().UTC().Add(-c.dueAgo),
					"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, c.owes)}}})
			}
			repo := billing.NewRepo(db)
			if _, err := billing.NewSuspensionJob(repo, nil).ExecuteDunning(ctx); err != nil {
				t.Fatal(err)
			}
			if p, _ := repo.FindByID(ctx, profileID); p.Status != billing.StatusSuspended {
				t.Fatalf("status = %s, want SUSPENDED (a threshold of 0 is reached)", p.Status)
			}
		})
	}
}

// The pass's load while the platform policy is off: the ACTIVE profiles whose override switch is on, and no other.
func TestProfileSuspensionOverrideLoadsOnlyActiveOverrides(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	for _, p := range []pgdoc.M{
		{"firstName": "active-on", "status": billing.StatusActive, "overwriteSuspension": true},
		{"firstName": "active-off", "status": billing.StatusActive, "overwriteSuspension": false},
		{"firstName": "active-absent", "status": billing.StatusActive},
		{"firstName": "suspended-on", "status": billing.StatusSuspended, "overwriteSuspension": true},
	} {
		p["_id"], p["currency"] = pgdoc.NewID(), "USD"
		mustInsert(t, db, "billingProfile", p)
	}
	got, err := billing.NewRepo(db).FindByStatusOverridingSuspension(ctx, billing.StatusActive)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range got {
		names = append(names, p.FirstName)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "active-on" {
		t.Fatalf("loaded %v, want [active-on]", names)
	}
}
