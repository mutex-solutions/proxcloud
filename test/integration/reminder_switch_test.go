//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
)

// savingsExpiryReminderSwitchSeed stores a billing configuration with the given expiry switch and days [30], and one
// active contract ending in 10 days.
func savingsExpiryReminderSwitchSeed(t *testing.T, db *pgdoc.DB, on any) {
	t.Helper()
	mustInsertID(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "defaultConfiguration": true,
		"savingsContractNotificationConfig": pgdoc.M{"sendExpiryNotification": on, "reminderDaysBeforeExpiry": []int{30}}})
	const bpID = "6a37e2f547f3b4378ba78561"
	if _, err := db.C("billingProfile").InsertOne(context.Background(), pgdoc.M{"_id": bpID, "email": "ada@example.com", "currency": "USD"}); err != nil {
		t.Fatal(err)
	}
	mustInsertID(t, db, "savingsContract", pgdoc.M{"status": billing.SavingsStatusActive, "billingProfileId": bpID,
		"savingsPlanName": "Saver", "endDate": time.Now().UTC().Add(10*24*time.Hour + time.Hour)})
}

// savingsExpiryReminderSwitchSet stores the switch of the configuration as given; the days are kept.
func savingsExpiryReminderSwitchSet(t *testing.T, db *pgdoc.DB, on any) {
	t.Helper()
	if n, err := db.C("billingConfiguration").SetFields(context.Background(), pgdoc.M{},
		pgdoc.M{"savingsContractNotificationConfig.sendExpiryNotification": on}, nil); err != nil || n != 1 {
		t.Fatalf("set the switch: %d configurations (err %v), want 1", n, err)
	}
}

// With the switch off and days saved (the console saves the days either way), nothing is scheduled;
// turned on again, the contract is scheduled.
func TestSavingsExpiryReminderSwitchOffSchedulesNothing(t *testing.T) {
	db := freshPG(t)
	savingsExpiryReminderSwitchSeed(t, db, false)
	svc := billing.NewSavingsService(billing.NewRepo(db))
	n, err := svc.SendExpiryReminders(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("scheduled = %d (err %v), want 0: expiry notifications are off", n, err)
	}
	savingsExpiryReminderSwitchSet(t, db, true)
	if n, err := svc.SendExpiryReminders(context.Background()); err != nil || n != 1 {
		t.Fatalf("scheduled with the switch on again = %d (err %v), want 1", n, err)
	}
}

// A reminder scheduled while the switch was on is not sent once it is turned off, and goes out when it is
// turned on again (the schedule is kept as it was).
func TestSavingsExpiryReminderSwitchOffStopsScheduledReminder(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	savingsExpiryReminderSwitchSeed(t, db, true)
	cap := &captureNotifier{}
	svc := billing.NewSavingsService(billing.NewRepo(db))
	svc.SetNotifier(cap)
	if n, err := svc.SendExpiryReminders(ctx); err != nil || n != 1 {
		t.Fatalf("scheduled with the switch on = %d (err %v), want 1", n, err)
	}
	savingsExpiryReminderSwitchSet(t, db, false)
	if n, err := svc.ProcessReminderNotifications(ctx); err != nil || n != 0 || len(cap.calls) != 0 {
		t.Fatalf("sent with the switch off = %d, emails %d (err %v), want 0", n, len(cap.calls), err)
	}
	savingsExpiryReminderSwitchSet(t, db, true)
	if n, err := svc.ProcessReminderNotifications(ctx); err != nil || n != 1 || len(cap.calls) != 1 {
		t.Fatalf("sent with the switch on again = %d, emails %d (err %v), want 1", n, len(cap.calls), err)
	}
}

// Only a stored boolean false is off: a switch stored as another value (the Admin API stores the block as given)
// leaves the reminders on, and neither job fails.
func TestSavingsExpiryReminderSwitchNotABooleanIsOn(t *testing.T) {
	for _, stored := range []any{"true", "false", 0} {
		t.Run(fmt.Sprintf("%T_%v", stored, stored), func(t *testing.T) {
			ctx := context.Background()
			db := freshPG(t)
			savingsExpiryReminderSwitchSeed(t, db, stored)
			cap := &captureNotifier{}
			svc := billing.NewSavingsService(billing.NewRepo(db))
			svc.SetNotifier(cap)
			if n, err := svc.SendExpiryReminders(ctx); err != nil || n != 1 {
				t.Fatalf("switch stored as %#v: scheduled = %d (err %v), want 1", stored, n, err)
			}
			if n, err := svc.ProcessReminderNotifications(ctx); err != nil || n != 1 || len(cap.calls) != 1 {
				t.Fatalf("switch stored as %#v: sent = %d, emails %d (err %v), want 1", stored, n, len(cap.calls), err)
			}
		})
	}
}

// Durable-outbox mode: a reminder scheduled while the switch was on is not queued while it is off and the doc is left
// as it is; on again, it is queued (never mailed directly).
func TestSavingsExpiryReminderSwitchOffQueuesNothingInOutboxMode(t *testing.T) {
	db, _, _, svc, _, _ := reminderFixture(t)
	cap := &captureNotifier{}
	svc.SetNotifier(cap)
	if n, err := svc.SendExpiryReminders(t.Context()); err != nil || n != 1 {
		t.Fatalf("scheduled %d (%v), want 1", n, err)
	}
	savingsExpiryReminderSwitchSet(t, db, false)
	if n, err := svc.ProcessReminderNotifications(t.Context()); err != nil || n != 0 {
		t.Fatalf("queued with the switch off %d (%v), want 0", n, err)
	}
	if ids := reminderOutboxIDs(t, db); len(ids) != 0 {
		t.Fatalf("outbox rows with the switch off: %d, want 0", len(ids))
	}
	if n, _ := db.C("reminderNotification").Count(t.Context(), pgdoc.M{"status": billing.ReminderStatusInProgress}); n != 1 {
		t.Fatalf("in-progress docs %d, want 1 (left as they are)", n)
	}
	savingsExpiryReminderSwitchSet(t, db, true)
	if n, err := svc.ProcessReminderNotifications(t.Context()); err != nil || n != 1 || len(reminderOutboxIDs(t, db)) != 1 || len(cap.calls) != 0 {
		t.Fatalf("on again: queued %d (%v), rows %d, smtp %d; want 1, 1, 0", n, err, len(reminderOutboxIDs(t, db)), len(cap.calls))
	}
}

// Durable-outbox mode: with the switch off from the start, the scheduler creates no doc.
func TestSavingsExpiryReminderSwitchOffSchedulesNothingInOutboxMode(t *testing.T) {
	db, _, _, svc, _, _ := reminderFixture(t)
	savingsExpiryReminderSwitchSet(t, db, false)
	if n, err := svc.SendExpiryReminders(t.Context()); err != nil || n != 0 {
		t.Fatalf("scheduled %d (%v), want 0", n, err)
	}
	if n, _ := db.C("reminderNotification").Count(t.Context(), pgdoc.M{}); n != 0 {
		t.Fatalf("docs %d, want 0", n)
	}
}
