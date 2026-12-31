//go:build integration

package integration

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/mailoutbox"
)

type reminderRelay struct {
	mu      sync.Mutex
	to      []string
	receipt mailoutbox.Receipt
}

func (r *reminderRelay) Deliver(_ context.Context, e mailoutbox.Envelope) mailoutbox.Receipt {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.to = append(r.to, e.To())
	return r.receipt
}

// A database of the last release takes the new kind, and its delivery touches no other queued mail: those have no dispatcher.
func TestVaultReminderUpgradeAndDelivery(t *testing.T) {
	db, s := outboxFixture(t)
	ctx := t.Context()
	const v3 = `ALTER TABLE mail_outbox DROP CONSTRAINT mail_outbox_family_v4; ALTER TABLE mail_outbox ADD CONSTRAINT mail_outbox_family_v3 `
	if _, err := db.Pool.Exec(ctx, v3+`CHECK(kind IN ('savings-reminder/v1','project-invite/v1','validation-approved/v1','savings-contract-expired/v1') AND version=1)`); err != nil {
		t.Fatal(err)
	}
	saving, invite := enqueueMail(t, db, s, mailReminder("dormant")), enqueueInvite(t, db, s, inviteMail(uuid.NewString()))
	n := mailoutbox.VaultReminder{LoginID: "login", CredentialID: "credential", Days: 1, Expires: time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond), UserID: "admin", Address: "admin@example.invalid"}
	renders := 0
	enqueue := func() error {
		return s.EnqueueVaultReminder(ctx, n, func() (mailoutbox.VaultReminderMail, bool, error) {
			renders++
			return mailoutbox.VaultReminderMail{From: "portal@example.invalid", Subject: "expires", HTMLBody: "<p>soon</p>"}, renders > 1, nil
		})
	}
	if err := enqueue(); err != nil { // the template is switched off: nothing is queued
		t.Fatal(err)
	}
	if err := enqueue(); err == nil {
		t.Fatal("the old constraint took the new kind")
	}
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := enqueue(); err != nil {
			t.Fatal(err)
		}
	}
	if renders != 3 {
		t.Fatal("rendered a queued notice again", renders)
	}
	state := func() (id, state string) {
		if err := db.Pool.QueryRow(ctx, `SELECT id::text,state FROM mail_outbox WHERE kind=$1`, mailoutbox.VaultReminderKind).Scan(&id, &state); err != nil {
			t.Fatal(err)
		}
		return id, state
	}
	id, _ := state()
	relay := &reminderRelay{receipt: mailoutbox.Receipt{Delivery: mailoutbox.NotAccepted, Stage: mailoutbox.StageConnect, Class: mailoutbox.ClassNetwork}}
	boom := errors.New("database away")
	var answer error
	deliver := func() error {
		return s.DeliverVaultReminders(ctx, relay, func(_ context.Context, got mailoutbox.VaultReminder) (bool, error) {
			if got != n {
				t.Errorf("asked about another notice")
			}
			return answer == nil, answer
		})
	}
	// No answer about the notice sends nothing and gives nothing up.
	answer = boom
	if err := deliver(); !errors.Is(err, boom) || len(relay.to) != 0 {
		t.Fatal(err, relay.to)
	}
	expireMailLease(t, db, id)
	answer = nil
	due := func() {
		if _, err := db.Pool.Exec(ctx, `UPDATE mail_outbox SET next_at=clock_timestamp() WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
	}
	due()
	// A relay that is away gets one try in a pass, and the next pass tries again.
	if err := deliver(); err != nil || len(relay.to) != 1 {
		t.Fatal(err, relay.to)
	}
	wantMailState(t, s, id, mailoutbox.Pending)
	due()
	relay.receipt = mailoutbox.Receipt{Delivery: mailoutbox.RelayAccepted, Stage: mailoutbox.StageReply, Class: mailoutbox.ClassOK}
	for range 2 {
		if err := deliver(); err != nil || len(relay.to) != 2 || relay.to[1] != n.Address {
			t.Fatal(err, relay.to)
		}
	}
	wantMailState(t, s, id, mailoutbox.Accepted)
	wantMailState(t, s, saving, mailoutbox.Pending)
	wantMailState(t, s, invite, mailoutbox.Pending)

	if _, err := db.Pool.Exec(ctx, v3+`CHECK(version=1)`); err != nil {
		t.Fatal(err)
	}
	if s.Ensure(ctx) == nil {
		t.Fatal("trusted a weaker constraint by its name")
	}
}
