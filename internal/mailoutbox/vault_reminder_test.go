package mailoutbox

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestVaultReminderMessage(t *testing.T) {
	expires := time.Date(2027, 3, 1, 12, 0, 0, 5000, time.UTC)
	in := vaultReminderInput{VaultReminder{LoginID: "login-id", CredentialID: "credential-id", Days: 14, Expires: expires, UserID: "user-id", Address: "Admin@example.invalid"},
		VaultReminderMail{From: "Portal <portal@example.invalid>", Subject: "expires soon", HTMLBody: "<p>body</p>"}, time.Date(2027, 2, 15, 12, 0, 0, 0, time.UTC)}
	p, err := prepareVaultReminder(in)
	if err != nil {
		t.Fatal(err)
	}
	if !p.expiry.Equal(expires.Add(-24*time.Hour)) || !validVaultReminderPayload(p.plaintext, p.event, p.recipient, p.expiry) || validVaultReminderPayload(p.plaintext, p.event, p.recipient, expires) {
		t.Fatal("the 14-day notice must end where the last day starts")
	}
	var v vaultReminderPayload
	if err := json.Unmarshal(p.plaintext, &v); err != nil || v.Input.VaultReminder != in.VaultReminder {
		t.Fatal("the notice cannot be compared after it was stored", err)
	}
	wire := string(v.Payload.Wire)
	if !strings.Contains(wire, "To: <Admin@example.invalid>\r\n") || !strings.Contains(wire, base64.StdEncoding.EncodeToString([]byte(in.HTMLBody))) {
		t.Fatal(wire)
	}
	for _, private := range []string{in.LoginID, in.CredentialID, in.UserID} {
		if strings.Contains(wire, private) || strings.Contains(fmt.Sprintf("%v %+v %#v", in.VaultReminder, in.VaultReminder, in.VaultReminder), private) {
			t.Error("identifier in the mail or a log line:", private)
		}
	}
	for what, change := range map[string]func(*vaultReminderInput){
		"credential": func(v *vaultReminderInput) { v.CredentialID = "other" }, "threshold": func(v *vaultReminderInput) { v.Days = 1 }, "recipient": func(v *vaultReminderInput) { v.UserID = "other" },
	} {
		next := in
		change(&next)
		if q, err := prepareVaultReminder(next); err != nil || q.event == p.event {
			t.Error("no notice of its own for another", what, err)
		}
	}
	next := in
	next.Address, next.Subject = "new@example.invalid", "edited template"
	if q, err := prepareVaultReminder(next); err != nil || q.event != p.event {
		t.Error("the same notice twice", err)
	}
	for _, change := range []func(*vaultReminderInput){
		func(v *vaultReminderInput) { v.Days = 7 }, func(v *vaultReminderInput) { v.UserID = "" }, func(v *vaultReminderInput) { v.Address = "a@example.invalid\r\nBcc: b@example.invalid" },
		func(v *vaultReminderInput) { v.Subject = "a\nb" }, func(v *vaultReminderInput) { v.From = "" }, func(v *vaultReminderInput) { v.CredentialID = "" }, func(v *vaultReminderInput) { v.HTMLBody = strings.Repeat("x", MaxWireBytes) },
	} {
		bad := in
		change(&bad)
		if _, err := prepareVaultReminder(bad); err == nil {
			t.Error("accepted", bad.Days)
		}
	}
}
