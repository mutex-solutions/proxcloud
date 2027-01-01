package platformlife

import (
	"context"
	"errors"
	"time"
)

// The phases of a Vault after the onboarding is over, as VaultJobs.Status derives them.
const (
	vaultNotPrepared        = "not_prepared"
	vaultRecordInconsistent = "record_inconsistent"
	vaultInRecovery         = "recovery"
	vaultJournalPending     = "journal_pending"
	vaultMaintenanceOff     = "maintenance_off"
	vaultContinuityClosed   = "continuity_unavailable"
	vaultAwaitingAnswer     = "awaiting_custody_answer"
	vaultAwaitingSnapshot   = "awaiting_snapshot"
	vaultBackupStale        = "backup_stale"
	vaultReady              = "ready"
	vaultPublished          = "published"
	vaultOutOfService       = "withdrawn"
)

// VaultSiteStatus is what an operator may read of one Vault: names, numbers
// and times of the protected records, never a credential, a challenge or a
// sealed blob. Next says what the phase needs and is empty at the end.
type VaultSiteStatus struct {
	Rev               int64               `json:"rev"`
	Operation         string              `json:"operation,omitempty"`
	Phase             string              `json:"phase"`
	Next              string              `json:"next,omitempty"`
	SealID            string              `json:"sealId,omitempty"`
	Workload          VaultWorkload       `json:"workload,omitzero"`
	SnapshotBudgetGiB int                 `json:"snapshotBudgetGiB,omitempty"`
	Continuity        bool                `json:"continuity"`
	JournalSequence   uint64              `json:"journalSequence,omitempty"`
	Backup            *VaultBackupStatus  `json:"backup,omitempty"`
	Custody           *VaultCustodyStatus `json:"custody,omitempty"`
	LastExport        *VaultExportReceipt `json:"lastExport,omitempty"`
	Recovery          string              `json:"recovery,omitempty"`
	// NoNewData is the last measurement of this portal, if it found no room: reads
	// go on, and nobody can enable, write or add a login.
	NoNewData *VaultGate `json:"noNewData,omitempty"`
	// Certificates are the private ones, not the public one of the workload edge.
	Certificates *VaultCertificateStatus `json:"certificates,omitempty"`
	ProviderID   string                  `json:"providerId,omitempty"`
	// Metering is of the whole portal: without it no Vault is charged, whatever its rate. The HTTP handler sets it.
	Metering bool `json:"metering"`
}

// VaultBackupStatus is the health of the snapshots. Reason is a fixed word,
// also of the last attempt that failed.
type VaultBackupStatus struct {
	Warn          bool      `json:"warn"`
	Critical      bool      `json:"critical"`
	Reason        string    `json:"reason,omitempty"`
	Running       bool      `json:"running"`
	LastAttempt   time.Time `json:"lastAttempt,omitzero"`
	LastGood      time.Time `json:"lastGood,omitzero"`
	LastGoodBytes int64     `json:"lastGoodBytes,omitempty"`
	Copies        int       `json:"copies"`
	RetentionDays int       `json:"retentionDays,omitempty"`
}

// VaultCustodyStatus is the recovery kit: the one that waits for its answer, or
// the confirmed one.
type VaultCustodyStatus struct {
	Recipient   string    `json:"recipient"`
	KitSHA256   string    `json:"kitSha256"`
	IssuedAt    time.Time `json:"issuedAt,omitzero"`
	ExpiresAt   time.Time `json:"expiresAt,omitzero"`
	ConfirmedAt time.Time `json:"confirmedAt,omitzero"`
}

// Status reads the protected records and the continuity storage. It asks
// neither the voter nor the object store, so it also answers while they are down.
func (j *VaultJobs) Status(ctx context.Context, id string) (VaultSiteStatus, error) {
	if j == nil || j.Store == nil || j.Store.DB == nil {
		return VaultSiteStatus{}, ErrVaultJobsState
	}
	in, err := j.Store.Get(ctx, id)
	if err != nil {
		return VaultSiteStatus{}, err
	}
	r, err := j.Store.vaultJob(ctx, id)
	if err != nil {
		return VaultSiteStatus{}, err
	}
	now := time.Now().UTC()
	s := r.siteStatus(in, now, j.Enabled, r != nil && j.anchored(ctx, r))
	s.Certificates = j.Store.certificateStatus(ctx, in, now)
	s.takesNoData(j.vaultRoomGate(id))
	if s.Phase != vaultPublished && s.Phase != vaultBackupStale {
		return s, nil
	}
	if withdrawn, err := j.Store.vaultWithdrawn(ctx, in); err != nil {
		return VaultSiteStatus{}, err
	} else if !withdrawn.IsZero() {
		confirm, err := j.Store.vaultRemovable(ctx, in)
		if s.Phase, s.Next = vaultOutOfService, "Start the Remove with deleteData \""+DeleteDataApproval+"\""; err != nil {
			if !errors.Is(err, ErrVaultPreserved) {
				return VaultSiteStatus{}, err
			}
			s.Next = err.Error()
		} else if confirm != "" {
			s.Next += " and confirm \"" + confirm + "\"."
		} else {
			s.Next += "."
		}
		s.Next += " To put the Vault back into service instead, send vault/publish."
	}
	return s, nil
}

func (r *vaultJobRecord) siteStatus(in *Installation, now time.Time, enabled, anchored bool) VaultSiteStatus {
	s := VaultSiteStatus{Rev: in.Rev, Phase: vaultNotPrepared, Next: "Prepare the namespace with vault/prepare.", Continuity: anchored}
	if in.Status.Vault == nil {
		return s
	}
	o := in.Status.Vault.Onboarding
	s.Operation, s.SealID, s.Workload = o.Operation, in.Status.Vault.SealID, in.Status.Vault.Workload
	if in.Spec.Vault != nil {
		s.SnapshotBudgetGiB = in.Spec.Vault.SnapshotBudgetGiB
	}
	if in.Status.Providers != nil {
		s.ProviderID = in.Status.Providers.Vault
	}
	if o.Phase != "" && o.Phase != vaultAwaitingCustody {
		s.Phase, s.Next = o.Phase, "Send vault/continue with this operation until the phase is "+vaultAwaitingCustody+"."
		switch o.Phase {
		case vaultNamespaceReady:
			s.Next = "Make the disk claim with vault/prepare-claim."
		case vaultAbandoning:
			s.Next = "The Vault is being deleted. Send vault/abandon again until it is done, or start the Remove of the platform again if a Remove began it."
		case vaultNSIntent, vaultClaimIntent:
			s.Next = "The cluster's answer to this step was lost or refused. Do not repeat it: compare the namespace vault with the saved record first."
		}
		return s
	}
	if !r.matchesSite(in) {
		s.Phase, s.Next = vaultRecordInconsistent, "The protected record of this Vault is missing or belongs to another voter, seal or disk. Keep the disk and find out what was put back."
		return s
	}
	h := r.health(now, enabled)
	running := r.busy(now)
	s.JournalSequence = r.Head.Sequence
	s.Backup = &VaultBackupStatus{Warn: h.Warn, Critical: h.Critical, Reason: h.Reason, Running: running, LastAttempt: r.LastAttempt, LastGood: h.LastGood, RetentionDays: r.RetentionDays}
	if !h.LastGood.IsZero() {
		s.Backup.LastGoodBytes, s.Backup.Copies = r.LastGood.Size, 1
	}
	for _, c := range r.Captures {
		if c.Verified && c.Object != r.LastGood.Object {
			s.Backup.Copies++
		}
	}
	if c := r.Site.Custody; c != nil {
		s.Custody = &VaultCustodyStatus{Recipient: c.Recipient, KitSHA256: c.KitSHA256, ConfirmedAt: c.ConfirmedAt}
	} else if c := r.Site.Challenge; c != nil {
		s.Custody = &VaultCustodyStatus{Recipient: c.Recipient, KitSHA256: c.KitSHA256, IssuedAt: r.Site.ChallengeAt, ExpiresAt: r.Site.ChallengeAt.Add(vaultKitAnswerTime)}
	}
	if x := r.LastExport; !x.CompletedAt.IsZero() {
		s.LastExport = &x
	}
	s.Recovery = r.Recovery.Phase
	switch {
	case s.Recovery != "":
		s.Phase, s.Next = vaultInRecovery, "A recovery case keeps this Vault closed. Go on with vault/recovery/continue until it is finished."
	case r.closed():
		s.Phase, s.Next = vaultJournalPending, "A change of the revocation journal is not confirmed. The maintenance job repeats it every 15 minutes; access stays closed until then."
	case !enabled:
		s.Phase, s.Next = vaultMaintenanceOff, "The maintenance jobs of the portal are off, so no snapshot is taken. Turn them on."
	case !anchored:
		s.Phase, s.Next = vaultContinuityClosed, string(errVaultNoContinuity)
	case r.Site.Custody == nil && r.Site.kitPending(now):
		s.Phase, s.Next = vaultAwaitingAnswer, "Open the recovery kit outside the site and send its challenge with vault/custody/confirm."
	case r.Site.Custody == nil:
		s.Phase, s.Next = vaultAwaitingCustody, "Download the recovery kit with vault/custody."
	case h.LastGood.IsZero():
		s.Phase, s.Next = vaultAwaitingSnapshot, "The maintenance job takes the first snapshot within 15 minutes, or send vault/snapshot now."
	case h.Warn:
		s.Phase, s.Next = vaultBackupStale, "The last snapshot is late or failed, so nothing new can be enabled. Look at backup.reason, then send vault/snapshot."
	case s.ProviderID == "":
		s.Phase, s.Next = vaultReady, "Publish it with vault/publish."
	default:
		s.Phase, s.Next = vaultPublished, ""
	}
	if running && (s.Phase == vaultAwaitingSnapshot || s.Phase == vaultBackupStale) {
		s.Next = "A snapshot is running."
	} else if s.Phase == vaultAwaitingSnapshot && r.Failure != "" {
		s.Next = "The first snapshot failed: " + r.Failure + ". Remove the cause, then send vault/snapshot."
	}
	return s
}

// Check is the status as a row of the Check. It never fails: an ordinary Apply
// does not depend on Vault.
func (s VaultSiteStatus) Check() Check {
	c := Check{ID: FeatureVault, Status: CheckOK, Message: "Managed Vault: " + s.Phase + "."}
	if s.Next != "" {
		c.Message += " " + s.Next
	}
	if s.Phase != vaultPublished && s.Phase != vaultReady || s.NoNewData != nil {
		c.Status = CheckWarn
	}
	if s.Certificates != nil && s.Certificates.Warn {
		c.Status, c.Message = CheckWarn, c.Message+" "+s.Certificates.says(time.Now())
	}
	return c
}
