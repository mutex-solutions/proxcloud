//go:build integration

package integration

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
)

// TestAutoSuspensionAndReview exercises the auto-suspension state machine
// (executeBillingProfile + reviewBillingProfile) on the real store:
// an over-limit ACTIVE profile is suspended (process + profile flip), then once its
// balance recovers, reviewBillingProfile resumes it and resolves the process.
func TestAutoSuspensionAndReview(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)

	// BALANCE-type auto-suspension: notify at balance < -50, suspend at balance ≤ -100.
	mustInsert(t, db, "billingConfiguration", pgdoc.M{
		"baseCurrency": "USD",
		"suspensionConfiguration": pgdoc.M{
			"enabled":       true,
			"type":          "BALANCE",
			"suspendedAt":   pgdoc.M{"balance": decimalOf(t, "-100"), "days": 0},
			"notifications": []any{pgdoc.M{"balance": decimalOf(t, "-50"), "days": 0}},
		},
	})

	// ACTIVE profile owing 150 (one SENT bill, no credits) → balance -150.
	profileID := pgdoc.NewID()
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": profileID, "status": billing.StatusActive, "currency": "USD"})
	mustInsert(t, db, "bill", pgdoc.M{
		"billingProfileId": profileID, "status": "SENT", "invoiceCurrency": "USD",
		"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "150")}},
	})

	repo := billing.NewRepo(db)
	job := billing.NewSuspensionJob(repo, nil)

	// --- suspend ---
	n, err := job.ExecuteDunning(ctx)
	if err != nil {
		t.Fatalf("ExecuteDunning: %v", err)
	}
	if n != 1 {
		t.Fatalf("suspended count = %d, want 1", n)
	}
	if p, _ := repo.FindByID(ctx, profileID); p == nil || p.Status != billing.StatusSuspended {
		t.Fatalf("profile status = %v, want SUSPENDED", p)
	}
	if sp, _ := repo.FindFirstSuspensionByStatus(ctx, profileID, billing.SuspensionSuspended); sp == nil {
		t.Fatalf("no SUSPENDED suspension process created")
	}

	// idempotent: a second run does not re-suspend.
	if n2, err := job.ExecuteDunning(ctx); err != nil || n2 != 0 {
		t.Fatalf("second ExecuteDunning = %d (err %v), want 0", n2, err)
	}

	// --- recover: add 200 credit → balance +50 → no longer eligible ---
	mustInsert(t, db, "accountCredit", pgdoc.M{"billingProfileId": profileID, "amount": decimalOf(t, "200")})
	suspended, _ := repo.FindByID(ctx, profileID)
	if err := job.ReviewBillingProfile(ctx, suspended); err != nil {
		t.Fatalf("ReviewBillingProfile: %v", err)
	}
	if p, _ := repo.FindByID(ctx, profileID); p == nil || p.Status != billing.StatusActive {
		t.Fatalf("profile status after review = %v, want ACTIVE", p)
	}
	if sp, _ := repo.FindFirstSuspensionByStatus(ctx, profileID, billing.SuspensionResolved); sp == nil {
		t.Fatalf("suspension process not RESOLVED after review")
	}
}

// TestAutoSuspensionNotEligible: a profile within its limit is left ACTIVE.
func TestAutoSuspensionNotEligible(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	mustInsert(t, db, "billingConfiguration", pgdoc.M{
		"baseCurrency": "USD",
		"suspensionConfiguration": pgdoc.M{
			"enabled": true, "type": "BALANCE",
			"suspendedAt":   pgdoc.M{"balance": decimalOf(t, "-100"), "days": 0},
			"notifications": []any{pgdoc.M{"balance": decimalOf(t, "-50"), "days": 0}},
		},
	})
	pid := pgdoc.NewID()
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": pid, "status": billing.StatusActive, "currency": "USD"})
	// owes only 10 → balance -10, above the -50 start limit.
	mustInsert(t, db, "bill", pgdoc.M{
		"billingProfileId": pid, "status": "SENT", "invoiceCurrency": "USD",
		"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "10")}},
	})

	repo := billing.NewRepo(db)
	n, err := billing.NewSuspensionJob(repo, nil).ExecuteDunning(ctx)
	if err != nil || n != 0 {
		t.Fatalf("ExecuteDunning = %d (err %v), want 0", n, err)
	}
	if p, _ := repo.FindByID(ctx, pid); p == nil || p.Status != billing.StatusActive {
		t.Fatalf("profile status = %v, want ACTIVE (not eligible)", p)
	}
}

// warningMails is a mail service that says what became of each mail.
type warningMails struct {
	up    bool
	err   error
	slow  time.Duration // how long a warning takes
	tried int           // warnings
	sent  []string
}

func (m *warningMails) TrySendTemplate(_ context.Context, key string, _ []string, _ map[string]any) (bool, error) {
	if strings.HasPrefix(key, "notify_customer_before_suspension") {
		m.tried++
		time.Sleep(m.slow)
	}
	if m.up && m.err == nil {
		m.sent = append(m.sent, key)
	}
	return m.up && m.err == nil, m.err
}

func (m *warningMails) SendTemplate(ctx context.Context, key string, to []string, vars map[string]any) error {
	_, err := m.TrySendTemplate(ctx, key, to, vars)
	return err
}

// A warning counts as given only once its mail went out: without a mail server, or with one that fails, it waits for a later
// pass, and then goes out once.
func TestSuspensionWarningWaitsForTheMail(t *testing.T) {
	for _, tc := range []struct {
		kind, template string
		limits         [2]pgdoc.M // the warning, the suspension
	}{
		{"BALANCE", "notify_customer_before_suspension_balance", [2]pgdoc.M{{"balance": decimalOf(t, "-50")}, {"balance": decimalOf(t, "-1000")}}},
		{"DUE_DATE", "notify_customer_before_suspension", [2]pgdoc.M{{"days": 1}, {"days": 300}}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			db, ctx := freshPG(t), t.Context()
			mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "suspensionConfiguration": pgdoc.M{
				"enabled": true, "type": tc.kind, "suspendedAt": tc.limits[1], "notifications": []any{tc.limits[0]}}})
			id := pgdoc.NewID()
			mustInsert(t, db, "billingProfile", pgdoc.M{"_id": id, "status": billing.StatusActive, "currency": "USD", "email": "pat@example.invalid"})
			mustInsert(t, db, "bill", pgdoc.M{"billingProfileId": id, "status": "SENT", "invoiceCurrency": "USD", "dueAt": time.Now().UTC().AddDate(0, 0, -10),
				"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "150")}}})
			repo, mails := billing.NewRepo(db), &warningMails{}
			log := audit.NewService(audit.NewRepo(db), nil)
			job := billing.NewSuspensionJob(repo, nil)
			job.SetNotifier(mails)
			job.SetAudit(log)
			stamped := func() bool {
				t.Helper()
				if n, err := job.ExecuteDunning(ctx); err != nil || n != 0 {
					t.Fatalf("suspended %d, %v", n, err)
				}
				p, err := repo.FindFirstSuspensionByStatus(ctx, id, billing.SuspensionInProgress)
				if err != nil || p == nil || len(p.Notifications) != 1 {
					t.Fatalf("process %+v, %v", p, err)
				}
				return p.Notifications[0].SentAt != nil
			}
			if stamped() {
				t.Error("without a mail server the warning counts as sent")
			}
			if mails.up, mails.err = true, errors.New("relay away"); stamped() {
				t.Error("a mail that failed counts as sent")
			}
			mails.err = nil
			for range 2 {
				if !stamped() {
					t.Error("a warning that was sent is not marked")
				}
			}
			if !slices.Equal(mails.sent, []string{tc.template}) {
				t.Errorf("mails %v, want one %s", mails.sent, tc.template)
			}
			var events []audit.AuditEvent
			for deadline := time.Now().Add(5 * time.Second); len(events) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				var err error
				if events, err = audit.NewRepo(db).QueryAll(ctx, audit.Filter{Action: audit.ActionNotify}, 10); err != nil {
					t.Fatal(err)
				}
			}
			if len(events) != 1 {
				t.Errorf("%d NOTIFY events, want 1", len(events))
			}
		})
	}
}

// Warnings that a hanging mail server holds up leave a pass the time to suspend, whichever profile comes last. Those that had
// to wait are not marked, and go out in a later pass.
func TestSlowWarningsDoNotHoldUpASuspension(t *testing.T) {
	db, ctx := freshPG(t), t.Context()
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "suspensionConfiguration": pgdoc.M{"enabled": true, "type": "BALANCE",
		"suspendedAt": pgdoc.M{"balance": decimalOf(t, "-1000")}, "notifications": []any{pgdoc.M{"balance": decimalOf(t, "-50")}}}})
	owes := func(amount string) string {
		id := pgdoc.NewID()
		mustInsert(t, db, "billingProfile", pgdoc.M{"_id": id, "status": billing.StatusActive, "currency": "USD", "email": "pat@example.invalid"})
		mustInsert(t, db, "bill", pgdoc.M{"billingProfileId": id, "status": "SENT", "invoiceCurrency": "USD",
			"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, amount)}}})
		return id
	}
	const warned = 40
	for range warned {
		owes("150")
	}
	late := owes("2000")
	repo, mails := billing.NewRepo(db), &warningMails{up: true, err: errors.New("relay hangs"), slow: 500 * time.Millisecond}
	job := billing.NewSuspensionJob(repo, nil)
	job.SetNotifier(mails)
	pass, cancel := context.WithTimeout(ctx, 64*time.Second) // a warning may take 30 s: after about 4 s none begins that could take the other half
	defer cancel()
	if n, err := job.ExecuteDunning(pass); err != nil || n != 1 || mails.tried == 0 || mails.tried > 10 {
		t.Errorf("suspended %d after %d warnings, %v", n, mails.tried, err)
	}
	if p, err := repo.FindByID(ctx, late); err != nil || p == nil || p.Status != billing.StatusSuspended {
		t.Errorf("the profile past its limit: %+v, %v", p, err)
	}
	mails.err, mails.slow, mails.sent = nil, 0, nil
	if n, err := job.ExecuteDunning(ctx); err != nil || n != 0 || len(mails.sent) != warned {
		t.Errorf("the next pass suspended %d and sent %d warnings, want %d, %v", n, len(mails.sent), warned, err)
	}
}

// A pass that has less time left than one warning can take suspends first: the warning is not tried, and not marked.
func TestShortPassSuspendsWithoutTheWarning(t *testing.T) {
	db, ctx := freshPG(t), t.Context()
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "suspensionConfiguration": pgdoc.M{"enabled": true, "type": "BALANCE",
		"suspendedAt": pgdoc.M{"balance": decimalOf(t, "-1000")}, "notifications": []any{pgdoc.M{"balance": decimalOf(t, "-50")}}}})
	id := pgdoc.NewID()
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": id, "status": billing.StatusActive, "currency": "USD", "email": "pat@example.invalid"})
	mustInsert(t, db, "bill", pgdoc.M{"billingProfileId": id, "status": "SENT", "invoiceCurrency": "USD",
		"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "2000")}}})
	repo, mails := billing.NewRepo(db), &warningMails{up: true, err: errors.New("relay hangs"), slow: 4 * time.Second}
	job := billing.NewSuspensionJob(repo, nil)
	job.SetNotifier(mails)
	pass, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if n, err := job.ExecuteDunning(pass); err != nil || n != 1 || mails.tried != 0 {
		t.Errorf("suspended %d after %d warnings, %v", n, mails.tried, err)
	}
	if p, err := repo.FindByID(ctx, id); err != nil || p == nil || p.Status != billing.StatusSuspended {
		t.Errorf("the profile: %+v, %v", p, err)
	}
	if p, err := repo.FindFirstSuspensionByStatus(ctx, id, billing.SuspensionSuspended); err != nil || p == nil || len(p.Notifications) != 1 || p.Notifications[0].SentAt != nil {
		t.Errorf("a warning that was not sent is marked: %+v, %v", p, err)
	}
}
