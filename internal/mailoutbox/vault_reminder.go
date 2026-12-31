package mailoutbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const VaultReminderKind = "vault-login-expiry/v1"

// VaultReminder says which notice this is: one issued credential of a Vault
// application login, the threshold it crossed (14 days or 1 day before its
// expiry) and one administrator of the project. Its identifiers are sealed with
// the message. It never holds a secret path, a value or a usable credential.
type VaultReminder struct {
	LoginID      string    `json:"loginId"`
	CredentialID string    `json:"credentialId"`
	Days         int       `json:"days"`
	Expires      time.Time `json:"expires"`
	UserID       string    `json:"userId"`
	Address      string    `json:"address"`
}

// VaultReminderMail is the rendered message, without its recipient.
type VaultReminderMail struct{ From, Subject, HTMLBody string }

func (VaultReminder) String() string           { return "[vault reminder redacted]" }
func (VaultReminder) GoString() string         { return "[vault reminder redacted]" }
func (VaultReminder) LogValue() slog.Value     { return slog.StringValue("[vault reminder redacted]") }
func (VaultReminderMail) String() string       { return "[vault reminder redacted]" }
func (VaultReminderMail) GoString() string     { return "[vault reminder redacted]" }
func (VaultReminderMail) LogValue() slog.Value { return slog.StringValue("[vault reminder redacted]") }

// The event is one recipient's: an administrator added later gets a notice of
// his own, and a new address of the same person gets no second one.
func (n VaultReminder) event() string {
	return hash(fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s", VaultReminderKind, n.LoginID, n.CredentialID, n.Days, n.UserID))
}

type vaultReminderInput struct {
	VaultReminder
	VaultReminderMail
	Date time.Time
}
type vaultReminderPayload struct {
	Kind     string             `json:"kind"`
	Version  int                `json:"version"`
	EventKey string             `json:"eventKey"`
	Input    vaultReminderInput `json:"input"`
	Payload  frozen             `json:"payload"`
}

func prepareVaultReminder(in vaultReminderInput) (prepared, error) {
	if !opaque.MatchString(in.LoginID) || !opaque.MatchString(in.CredentialID) || in.UserID == "" || (in.Days != 14 && in.Days != 1) ||
		in.Expires.IsZero() || in.Date.IsZero() || in.Subject == "" || len(in.Subject) > 512 || !safeHeader(in.Subject) || !utf8.ValidString(in.HTMLBody) {
		return prepared{}, ErrInvalid
	}
	from, err := address(in.From)
	if err != nil {
		return prepared{}, ErrInvalid
	}
	to, err := address(in.Address)
	if err != nil {
		return prepared{}, ErrInvalid
	}
	event := in.event()
	expiry := in.Expires.UTC().Truncate(time.Microsecond)
	if in.Days == 14 {
		expiry = expiry.Add(-24 * time.Hour) // the last-day notice takes over
	}
	to.Name = ""
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@mail.proxcloud.invalid>\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n",
		from, to, strings.ReplaceAll(mime.QEncoding.Encode("UTF-8", in.Subject), "?= =?", "?=\r\n =?"), in.Date.UTC().Format(time.RFC1123Z), event)
	encodeBody(&b, []byte(in.HTMLBody))
	pt, err := json.Marshal(vaultReminderPayload{Kind: VaultReminderKind, Version: Version, EventKey: event, Input: in,
		Payload: frozen{From: from.Address, To: to.Address, Wire: []byte(b.String()), EndDate: expiry, Disposition: Pending}})
	if err != nil || b.Len() > MaxWireBytes || len(pt) > 1499900 {
		return prepared{}, ErrInvalid
	}
	return prepared{kind: VaultReminderKind, version: Version, event: event, recipient: hash("recipient-00"), state: Pending, expiry: expiry, plaintext: pt}, nil
}

func validVaultReminderPayload(pt []byte, event, recipient string, expiry time.Time) bool {
	var v vaultReminderPayload
	if json.Unmarshal(pt, &v) != nil || v.Kind != VaultReminderKind || v.Version != Version || v.EventKey != event {
		return false
	}
	p, err := prepareVaultReminder(v.Input)
	return err == nil && p.event == event && p.recipient == recipient && p.expiry.Equal(expiry) && bytes.Equal(p.plaintext, pt)
}

// EnqueueVaultReminder queues a notice once. render runs only for a new one; its
// false (the operator switched the template off) queues nothing.
func (s *Store) EnqueueVaultReminder(ctx context.Context, n VaultReminder, render func() (VaultReminderMail, bool, error)) error {
	var queued bool
	if err := s.db.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mail_outbox_event WHERE event_key=$1)`, n.event()).Scan(&queued); err != nil || queued {
		return err
	}
	m, ok, err := render()
	if err != nil || !ok {
		return err
	}
	n.Expires = n.Expires.UTC()
	p, err := prepareVaultReminder(vaultReminderInput{n, m, time.Now().UTC().Truncate(time.Second)})
	if err != nil {
		return err
	}
	return s.db.WithTx(ctx, func(tx context.Context) error {
		_, err := s.persistPrepared(tx, []prepared{p})
		return err
	})
}

func (s *Store) claimedVaultReminder(ctx context.Context, c *Claim) (VaultReminder, error) {
	var v vaultReminderPayload
	err := s.workerTx(ctx, func(tx pgx.Tx) error {
		pt, err := s.openClaim(ctx, tx, c)
		if err != nil {
			return err
		}
		if json.Unmarshal(pt, &v) != nil || v.Kind != VaultReminderKind {
			return ErrPayload
		}
		return nil
	})
	return v.Input.VaultReminder, err
}

// DeliverVaultReminders is the only production dispatch. It claims this kind
// alone, asks stands about each notice right before its intent, and tries each
// due message once. A refusal for now is tried again by a later call.
func (s *Store) DeliverVaultReminders(ctx context.Context, t Transport, stands func(context.Context, VaultReminder) (bool, error)) error {
	if t == nil || stands == nil {
		return ErrDisabled
	}
	d := NewDispatcher(s)
	d.transport, d.enabled, d.kind, d.stands = t, true, VaultReminderKind, stands
	var due int
	if err := s.db.Pool.QueryRow(ctx, `SELECT count(*) FROM mail_outbox WHERE kind=$1 AND state IN ('pending','claimed') AND next_at<=clock_timestamp()`, VaultReminderKind).Scan(&due); err != nil {
		return err
	}
	var errs []error
	for range due {
		ran, err := d.RunOnce(ctx)
		errs = append(errs, err)
		if !ran {
			break
		}
	}
	return errors.Join(errs...)
}
