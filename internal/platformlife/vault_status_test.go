package platformlife

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestVaultSiteStatus(t *testing.T) {
	for _, tc := range []struct {
		name            string
		change          func(in *Installation, r *vaultJobRecord)
		off, unanchored bool
		phase, next     string
		check           string
	}{
		{"published", nil, false, false, vaultPublished, "", CheckOK},
		{"ready", func(in *Installation, _ *vaultJobRecord) { in.Status.Providers.Vault = "" }, false, false, vaultReady, "vault/publish", CheckOK},
		{"pending claim", func(in *Installation, r *vaultJobRecord) {
			in.Status.Vault.Onboarding.Phase = vaultClaimPending
			*r = vaultJobRecord{}
		}, false, false, vaultClaimPending, "vault/continue", CheckWarn},
		{"lost claim", func(in *Installation, _ *vaultJobRecord) { in.Status.Vault.Onboarding.Phase = vaultClaimIntent }, false, false, vaultClaimIntent, "Do not repeat", CheckWarn},
		{"other disk", func(in *Installation, _ *vaultJobRecord) { in.Status.Vault.Workload.VolumeUID = diskOp }, false, false, vaultRecordInconsistent, "Keep the disk", CheckWarn},
		{"no custody", func(_ *Installation, r *vaultJobRecord) { r.Site.Custody = nil }, false, false, vaultAwaitingCustody, "vault/custody", CheckWarn},
		{"unanswered", func(_ *Installation, r *vaultJobRecord) {
			r.Site.Custody, r.Site.Challenge, r.Site.ChallengeAt = nil, &VaultCustodyChallenge{Recipient: "kit-recipient", ChallengeSHA256: "challenge-digest"}, r.LastGood.TakenAt.Add(-time.Hour)
		}, false, false, vaultAwaitingAnswer, "vault/custody/confirm", CheckWarn},
		{"old kit", func(_ *Installation, r *vaultJobRecord) {
			r.Site.Custody, r.Site.Challenge, r.Site.ChallengeAt = nil, &VaultCustodyChallenge{}, r.LastGood.TakenAt.Add(-25*time.Hour)
		}, false, false, vaultAwaitingCustody, "vault/custody", CheckWarn},
		{"no snapshot", func(_ *Installation, r *vaultJobRecord) { r.LastGood = VaultSnapshot{} }, false, false, vaultAwaitingSnapshot, "vault/snapshot", CheckWarn},
		{"first snapshot failed", func(_ *Installation, r *vaultJobRecord) { r.LastGood, r.Failure = VaultSnapshot{}, "space_unavailable" }, false, false, vaultAwaitingSnapshot, "space_unavailable", CheckWarn},
		{"stale backup", func(_ *Installation, r *vaultJobRecord) { r.Failure = "snapshot_failed" }, false, false, vaultBackupStale, "backup.reason", CheckWarn},
		{"stopped recovery", func(_ *Installation, r *vaultJobRecord) { r.Recovery.Phase = vaultRecoveryStopped }, false, false, vaultInRecovery, "recovery", CheckWarn},
		{"open journal", func(_ *Installation, r *vaultJobRecord) { r.Pending = &VaultFenceEntry{} }, false, false, vaultJournalPending, "journal", CheckWarn},
		{"maintenance off", nil, true, false, vaultMaintenanceOff, "maintenance", CheckWarn},
		{"no continuity", nil, false, true, vaultContinuityClosed, "continuity", CheckWarn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, r := vaultAdmissionFixture(t)
			r.Site.RuntimeBlob, r.LastExport = "sealed-runtime", VaultExportReceipt{CompletedAt: r.LastGood.TakenAt, Bytes: 5, SHA256: strings.Repeat("e", 64)}
			private := []string{"sealed-runtime", "challenge-digest", r.Site.BreakGlassDigest, r.LastGood.Object}
			if tc.change != nil {
				tc.change(in, r)
			}
			s := r.siteStatus(in, time.Now().UTC(), !tc.off, !tc.unanchored)
			if s.Phase != tc.phase || !strings.Contains(s.Next, tc.next) || (s.Next == "") != (tc.next == "") || s.Check().Status != tc.check {
				t.Fatalf("%+v", s)
			}
			if s.Phase == vaultInRecovery && s.Recovery != vaultRecoveryStopped {
				t.Fatal("recovery phase not shown")
			}
			if s.Backup != nil && (s.LastExport == nil || s.LastExport.SHA256 != r.LastExport.SHA256) {
				t.Fatal("last export not shown")
			}
			raw := string(must(json.Marshal(s)))
			for _, text := range private {
				if strings.Contains(raw, text) {
					t.Fatal("private record in the status", raw)
				}
			}
		})
	}
	in, r := vaultAdmissionFixture(t)
	full := &VaultGate{vaultGateStoreRoom, "the internal store has 20.0 GiB free", r.LastGood.TakenAt}
	s := r.siteStatus(in, r.LastGood.TakenAt, true, true)
	if s.takesNoData(full); s.Phase != vaultPublished || s.NoNewData != full || !strings.Contains(s.Check().Message, full.Read) || s.Check().Status != CheckWarn {
		t.Fatalf("a full Vault looks fine: %+v", s)
	}
	if s := (*vaultJobRecord)(nil).siteStatus(&Installation{Rev: 3}, time.Now(), true, false); s.Phase != vaultNotPrepared || s.Rev != 3 || !strings.Contains(s.Next, "vault/prepare") {
		t.Fatalf("%+v", s)
	}
}
