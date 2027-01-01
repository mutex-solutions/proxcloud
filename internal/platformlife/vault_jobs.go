package platformlife

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const (
	vaultJobsCollection = "platformVaultJobs"
	vaultScanInterval   = 15 * time.Minute
	// Keep an interrupted transfer from being immediately restarted on a new
	// database session. Save itself has a 45-minute limit plus abort cleanup.
	vaultAttemptTimeout = 46 * time.Minute
)

var (
	ErrVaultBusy         = errors.New("vault: another maintenance operation holds the installation")
	ErrVaultJobsState    = errors.New("vault: protected maintenance record missing or inconsistent")
	ErrVaultRuntime      = errors.New("vault: scoped backup runtime unavailable")
	ErrVaultAccessClosed = errors.New("vault: keep access closed pending recovery or journal reconciliation")
)

// vaultJobRecord lives inside the portal database, never in the snapshot
// bucket, installation settings, a provider DTO or an object-store manifest.
// Only an exact-version readback advances LastGood. Never clear the last good
// receipt after a transfer, space check or export failure.
type vaultJobRecord struct {
	ID                string `json:"id"`
	ClusterID, SealID string
	Head              VaultJournalHead
	Pending           *VaultFenceEntry `json:",omitempty"`
	LastGood          VaultSnapshot
	LastGoodHead      VaultJournalHead
	RetentionDays     int            `json:",omitempty"`
	Captures          []vaultCapture `json:",omitempty"`
	LastExport        VaultExportReceipt
	LastAttempt       time.Time
	Attempting        bool
	Failure           string
	Recovery          vaultRecovery
	// RetainedDisks are the disks that a cutover left and the targets of cases
	// that a new case replaced. Nothing here deletes them, and an Apply accepts
	// them next to the recorded disk.
	RetainedDisks []VaultWorkload       `json:",omitempty"`
	LastRecovery  *VaultRecoveryOutcome `json:",omitempty"`
	Site          *vaultSiteRecord      `json:",omitempty"`
}

// Any nonempty phase is a durable fence. Only release clears it, as the last
// step of a cutover or of an abandoned case.
type vaultRecovery struct {
	Phase, TargetVolumeUID string
	SnapshotVersion        string
	StartedAt              time.Time
	// Action is what the restore ended with, kept for the cutover.
	Action              VaultRecoveryAction `json:",omitempty"`
	CaseID              string              `json:",omitempty"`
	IndependentlyFenced VaultJournalHead    `json:",omitzero"`
	// What the operator chose and showed when the case was opened.
	Source                            VaultSnapshot `json:",omitzero"`
	KitOpenedAt                       time.Time     `json:",omitzero"`
	PortalUntouched, JournalUntouched bool          `json:",omitempty"`
	// Claim has the receipts of the claims of the new disks. Target is the
	// workload record that the restored voters get; it fills up on the way.
	Claim  VaultOnboarding `json:",omitzero"`
	Target VaultWorkload   `json:",omitzero"`
}

func (r *vaultJobRecord) matches(in *Installation) bool {
	return r != nil && in != nil && in.Status.Vault != nil && r.ID == in.ID && vaultInstallationID.MatchString(r.ID) &&
		vaultClusterID.MatchString(r.ClusterID) && r.SealID == in.Status.Vault.SealID && vaultSealID.MatchString(r.SealID)
}

func (h VaultJournalHead) valid() bool {
	return h.Sequence > 0 && h.Sequence < ^uint64(0)-1 && sha256Hex.MatchString(h.SHA256)
}

func (r *vaultJobRecord) closed() bool {
	return !r.Head.valid() || r.Pending != nil || r.Recovery.Phase != ""
}

func (r *vaultJobRecord) busy(now time.Time) bool {
	return r.Attempting && now.Sub(r.LastAttempt) < vaultAttemptTimeout
}

func (r *vaultJobRecord) verifiedSnapshot() bool {
	return r.LastGood.ClusterID == r.ClusterID && r.LastGoodHead.valid() && r.LastGoodHead.Sequence <= r.Head.Sequence &&
		(r.LastGoodHead.Sequence != r.Head.Sequence || r.LastGoodHead == r.Head) &&
		vaultManifestMatches(r.ID, r.SealID, r.LastGood, vaultMaxSnapshot)
}

func (s *Store) vaultJobs() *pgdoc.Store { return s.DB.C(vaultJobsCollection) }

func (s *Store) vaultJob(ctx context.Context, id string) (*vaultJobRecord, error) {
	var state vaultJobRecord
	found, err := s.vaultJobs().Get(ctx, id, &state)
	if err != nil {
		return nil, ErrVaultJobsState
	}
	if !found {
		return nil, nil
	}
	return &state, nil
}

func (s *Store) saveVaultJob(ctx context.Context, state *vaultJobRecord) error {
	if replaced, err := s.vaultJobs().Replace(ctx, state.ID, state); err != nil || !replaced {
		return ErrVaultJobsState
	}
	return nil
}

// RetainedVaultDisks are the disks in namespace vault that recoveries left there, with those of the open case.
func (s *Store) RetainedVaultDisks(ctx context.Context, id string) ([]VaultWorkload, error) {
	r, err := s.vaultJob(ctx, id)
	if err != nil || r == nil {
		return nil, err
	}
	if r.Recovery.Target.ClaimUID != "" {
		return append(slices.Clone(r.RetainedDisks), r.Recovery.disks()), nil
	}
	return r.RetainedDisks, nil
}

// vaultFenced refuses a settings save or a run while a recovery case is open,
// or when the job record is not of the recorded Vault. The caller holds the
// platform-run lock, which a recovery needs too, so none begins during a run.
// A journal entry that waits for its reconciliation holds nothing: neither
// touches the journal.
func (s *Store) vaultFenced(ctx context.Context, in *Installation) error {
	if in.Status.Vault == nil {
		return nil
	}
	r, err := s.vaultJob(ctx, in.ID)
	switch {
	case err != nil:
		return err
	case r == nil: // not enrolled yet
		return nil
	case !r.matches(in) || r.ClusterID != in.Status.Vault.Workload.ClusterID:
		return ErrVaultPreserved
	case r.Recovery.Phase != "":
		return VaultInstallStop("A recovery of this platform's Vault is open (phase " + r.Recovery.Phase + "). Finish the recovery case first: until then no settings are saved and no run starts.")
	}
	return nil
}

type vaultOperation int

const (
	vaultAdmission vaultOperation = iota
	vaultTransfer
	vaultMutation
	vaultPublication
)

// Generic run checkpoints preserve the recorded Vault spec, workload, seal,
// provider and volumes, and of its component all but the chart that was
// applied and when (vaultCheckpoint). Only an ordinary Apply
// on the same release from a ready site can coexist with data admission.
func (in *Installation) vaultRunAllowsAccess(run *Run) bool {
	if !in.Installed() || in.Status.TargetBOM != nil {
		return false
	}
	if run == nil {
		return in.Status.Phase == PhaseReady
	}
	return in.Status.Phase == PhaseApplying && run.Kind == RunApply && run.ID != "" && run.ID == in.LastRunID && run.InstallationID == in.ID &&
		run.FromPhase == PhaseReady && run.FromBOM == nil && !run.Began && !run.DeleteData && run.Part == "" &&
		run.BOM.Release != "" && sha256Hex.MatchString(run.BOM.SHA256) && run.BOM == *in.Status.BOM
}

func (s *Store) vaultInstallation(ctx context.Context, id string, admission bool) (*Installation, error) {
	in, err := s.Get(ctx, id)
	if err != nil || in.Status.Vault == nil || !vaultSealID.MatchString(in.Status.Vault.SealID) ||
		!in.Spec.ObjectStore.enabled() || !in.Status.StoreBootstrapDone {
		return nil, ErrVaultJobsState
	}
	run, err := s.ActiveRun(ctx, id)
	if err != nil {
		return nil, ErrVaultJobsState
	}
	if admission && !in.vaultRunAllowsAccess(run) || !admission && run != nil {
		return nil, ErrVaultBusy
	}
	return in, nil
}

// All receipt writers serialize on platform-run. Only changes to authority
// additionally drain site readers; streaming a backup does not block reads.
// Nested locks and database operations use the same pinned PostgreSQL session.
func (s *Store) withVaultJob(ctx context.Context, id string, op vaultOperation, fn func(context.Context, *Installation, *vaultJobRecord) error) error {
	if s == nil || s.DB == nil || !vaultInstallationID.MatchString(id) {
		return ErrVaultJobsState
	}
	ran := false
	load := func(ctx context.Context) error {
		ran = true
		in, err := s.vaultInstallation(ctx, id, op == vaultAdmission)
		if err != nil {
			if op == vaultAdmission || op == vaultMutation {
				logVaultGate(id, "platform_run", err)
			}
			return err
		}
		state, err := s.vaultJob(ctx, id)
		if err != nil || state != nil && !state.matches(in) {
			if op == vaultAdmission || op == vaultMutation {
				logVaultGate(id, "record", "the protected record cannot be read or is of another installation")
			}
			return ErrVaultJobsState
		}
		return fn(ctx, in, state)
	}
	var err error
	if op == vaultAdmission {
		err = s.DB.WithAdvisoryLockWait(ctx, "vault-site:"+id, true, 5*time.Second, load)
	} else {
		err = s.DB.WithJobAdvisoryLock(ctx, "platform-run:"+id, func(ctx context.Context) error {
			if op == vaultTransfer {
				return load(ctx)
			}
			return s.DB.WithAdvisoryLockWait(ctx, "vault-site:"+id, false, 90*time.Second, load)
		})
	}
	if !ran {
		if op == vaultAdmission || op == vaultMutation {
			logVaultGate(id, "site_lock", "another operation holds the site, or the database did not answer")
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return ErrVaultBusy
		}
		return ErrVaultJobsState
	}
	return err
}

func (b *VaultBackup) boundTo(id, seal string) bool {
	return b != nil && b.id == id && b.sealID == seal && b.writer != nil && b.reader != nil && b.reader != b.writer
}

// VaultContinuity is a single read/write contract for authority outside both
// rollback sets. A successful Advance is a durable CAS from previous to next,
// or an idempotent acknowledgement of an identical completed advance. A read
// must require exact equality. Never back this interface with the portal
// database, the same S3 bucket or a caller's assertion of freshness.
type VaultContinuity interface {
	// Prepared is for the first enrollment only: it proves no head.
	Prepared(ctx context.Context, installationID, clusterID, sealID string) error
	Check(ctx context.Context, installationID, clusterID, sealID string, head VaultJournalHead) error
	Advance(ctx context.Context, installationID, clusterID, sealID string, previous, next VaultJournalHead) error
}

type VaultJobs struct {
	Store      *Store
	Enabled    bool // maintenance timers, not billing
	Log        *slog.Logger
	anchorMu   sync.RWMutex
	continuity VaultContinuity
	// evidence replaces newVaultEvidence in a test.
	evidence func(context.Context, *Installation, VaultEvidenceMaterial) (vaultEvidenceRuntime, error)
	cluster  vaultRenewCluster // the same for the clients of a renewal
	proofMu  sync.Mutex
	proofs   map[string]*vaultProof // by installation; only for WithVaultRead
	full     map[string]*VaultGate  // by installation, under proofMu; only for Status

	// Wired by the project service, which owns grants, sessions and inventory.
	BlockGrant      func(context.Context, *Installation, string, VaultFenceEntry) error
	ForgetItem      func(context.Context, *Installation, string, VaultFenceEntry) error
	CutoverProjects func(context.Context, *Installation, VaultCutover) ([]VaultFenceEntry, error)
}

// NewVaultJobs never synthesizes capacity or continuity observations.
func NewVaultJobs(s *Store, enabled bool, log *slog.Logger, continuity VaultContinuity) *VaultJobs {
	return &VaultJobs{Store: s, Enabled: enabled, Log: log, continuity: continuity}
}

func (j *VaultJobs) logger() *slog.Logger {
	if j.Log == nil {
		return slog.Default()
	}
	return j.Log
}

// VaultJobHealth is safe to present to operators. Snapshot age is measured
// from its capture, not the scheduler start or a mutable upload timestamp.
type VaultJobHealth struct {
	VaultBackupHealth
	Reason   string
	LastGood time.Time
}

func (r *vaultJobRecord) health(now time.Time, enabled bool) VaultJobHealth {
	h := VaultJobHealth{VaultBackupHealth: VaultBackupHealth{Due: true, Warn: true, Critical: true}, Reason: "missing_receipt"}
	if r != nil && r.verifiedSnapshot() && !now.IsZero() && !r.LastGood.TakenAt.After(now) {
		h.LastGood = r.LastGood.TakenAt
		age := now.Sub(h.LastGood)
		h.Due, h.Critical = age >= vaultBackupInterval-vaultScanInterval, age >= 2*vaultBackupInterval
		h.Warn = age >= vaultBackupInterval || r.Failure != "" || r.Attempting && now.Sub(r.LastAttempt) >= vaultAttemptTimeout
		h.Reason = ""
		if age >= vaultBackupInterval {
			h.Reason = "overdue"
		} else if r.Attempting && now.Sub(r.LastAttempt) >= vaultAttemptTimeout {
			h.Reason = "attempt_interrupted"
		}
	}
	if r != nil {
		if r.Failure != "" {
			h.Reason = r.Failure
		}
		if r.closed() {
			h.Warn, h.Critical, h.Reason = true, true, "access_closed"
		}
	}
	if !enabled {
		h.Warn, h.Reason = true, "maintenance_disabled"
	}
	return h
}

func (s *Store) readVaultFence(ctx context.Context, id, cluster string) (*vaultJobRecord, error) {
	if s == nil || s.DB == nil || !vaultInstallationID.MatchString(id) || !vaultClusterID.MatchString(cluster) {
		return nil, ErrVaultJobsState
	}
	in, err := s.Get(ctx, id)
	if err != nil || !in.Spec.ObjectStore.enabled() || !in.Status.StoreBootstrapDone {
		return nil, ErrVaultJobsState
	}
	r, err := s.vaultJob(ctx, id)
	if err != nil || !r.matches(in) || r.ClusterID != cluster || r.closed() {
		return nil, ErrVaultAccessClosed
	}
	return r, nil
}

// VaultAccessFence checks the portal's protected state only. It cannot
// establish that the portal or journal was independently preserved across a
// disaster. Any future admission path must verify that history before cutover
// and perform authorization, generation checks and request serialization.
func (s *Store) VaultAccessFence(ctx context.Context, id, cluster string) error {
	r, err := s.readVaultFence(ctx, id, cluster)
	if err != nil || !r.verifiedSnapshot() || r.LastGood.TakenAt.After(time.Now()) {
		return ErrVaultAccessClosed
	}
	return nil
}

// VaultBackupReadiness refuses registration without a current verified first
// snapshot and journal, or while maintenance is disabled or restore is closed.
// It is only a backup gate, not authorization to admit tenants. Any future
// registration must hold the same installation lock through its commitment.
func (s *Store) VaultBackupReadiness(ctx context.Context, id, cluster string, enabled bool) error {
	r, err := s.readVaultFence(ctx, id, cluster)
	if err != nil || !enabled || !r.canPublish(time.Now()) {
		return ErrVaultAccessClosed
	}
	return nil
}

// RunSnapshot is the protected snapshot entry point, used for the initial and
// scheduled snapshot. A lifecycle caller can force a fresh pre-change copy.
func (j *VaultJobs) RunSnapshot(ctx context.Context, id string, force bool) error {
	if j == nil || !j.Enabled {
		return ErrVaultRuntime
	}
	return j.Store.withVaultJob(ctx, id, vaultTransfer, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		if r.matchesSite(in) && r.Site.Custody == nil {
			return VaultInstallStop("There is no snapshot before the recovery kit is confirmed.")
		}
		if r == nil || r.closed() || !r.matchesSite(in) || r.Site.Challenge != nil || !r.Site.Custody.matches(r.ID, r.SealID, time.Now().UTC()) ||
			!j.anchored(ctx, r) {
			return ErrVaultAccessClosed
		}
		return j.takeSnapshot(ctx, in, r, force)
	})
}

// takeSnapshot does not ask whether the site is open: a cutover takes its
// snapshot while it is closed. The caller holds the locks and has checked r.
func (j *VaultJobs) takeSnapshot(ctx context.Context, in *Installation, r *vaultJobRecord, force bool) error {
	timeout, cancel := context.WithTimeout(ctx, vaultAttemptTimeout)
	defer cancel()
	return r.runSnapshot(timeout, time.Now().UTC(), force,
		func(ctx context.Context, r *vaultJobRecord) error { return j.Store.saveVaultJob(ctx, r) },
		func(ctx context.Context, r *vaultJobRecord) (VaultSnapshot, error) {
			rt, err := j.openVaultEvidence(ctx, in, r)
			if err != nil {
				return VaultSnapshot{}, ErrVaultRuntime
			}
			defer rt.close()
			if rt.verifyAudit(ctx) != nil {
				return VaultSnapshot{}, ErrVaultRuntime
			}
			if rt.Backup.WalkFence(ctx, r.ClusterID, r.Head, ignoreVaultFence) != nil {
				return VaultSnapshot{}, ErrVaultJournal
			}
			maxBytes := min(vaultMaxSnapshot, int64(in.Spec.Vault.SizeGiB)*vaultGiB)
			space := func(ctx context.Context) (VaultSpace, error) {
				// Check that the database session still owns the in-flight
				// checkpoint before touching a further part of the store.
				current, err := j.Store.vaultJob(ctx, in.ID)
				if err != nil || !current.matches(in) || !current.Attempting || !current.LastAttempt.Equal(r.LastAttempt) {
					return VaultSpace{}, ErrVaultJobsState
				}
				room, err := observeVaultStore(ctx, in, rt.Workload)
				if err != nil {
					j.logger().Warn("vault: no room for a snapshot", "installation", in.ID, "gate", vaultGateStoreRoom, "read", err)
				}
				return room, err
			}
			if r.RetentionDays == 0 {
				// The disk size is conservative for an installation with
				// no previously verified largest snapshot measurement.
				room, err := space(ctx)
				if err != nil {
					return VaultSnapshot{}, ErrVaultSpace
				}
				days, err := room.RetentionDays(maxBytes)
				if err != nil {
					return VaultSnapshot{}, ErrVaultSpace
				}
				r.RetentionDays = days
				if err := j.Store.saveVaultJob(ctx, r); err != nil {
					return VaultSnapshot{}, err
				}
			}
			if err := j.expireVaultCaptures(ctx, in, r, rt.Backup); errors.Is(err, ErrVaultRetention) {
				// Expiry can lag, including when the old last-good version
				// disappeared. Capture can repair that if live space permits.
				j.logger().Warn("vault snapshot expiry did not complete", "installation", in.ID)
			} else if err != nil {
				return VaultSnapshot{}, err
			}
			var control vault.RecoveryControl
			names := in.vaultNames()
			peers := vaultPeers{Voter: names.pod(0)}
			if err := rt.Roles.WithVaultEvidence(ctx, rt.Material.EvidenceRoleID, rt.Material.EvidenceSecretID, func(token string) error {
				var err error
				control, err = rt.Client.CaptureRecoveryControl(ctx, token, r.LastGood.Control)
				if err != nil || !names.ha {
					return err
				}
				servers, err := rt.Client.RaftServers(ctx, token)
				if err != nil {
					return err
				}
				var ok bool
				if peers, ok = names.peers(servers); !ok {
					return vault.ErrIdentity
				}
				return nil
			}); err != nil {
				return VaultSnapshot{}, ErrVaultRuntime
			}
			return rt.Backup.saveStream(ctx, (leasedVaultSnapshot{rt}).open, r.ClusterID, peers, maxBytes, space, control,
				func(ctx context.Context, m VaultSnapshot) error {
					if err := r.recordVaultCapture(m); err != nil {
						return err
					}
					return j.Store.saveVaultJob(ctx, r)
				})
		})
}

func (r *vaultJobRecord) runSnapshot(ctx context.Context, now time.Time, force bool, save func(context.Context, *vaultJobRecord) error,
	capture func(context.Context, *vaultJobRecord) (VaultSnapshot, error)) error {
	if r.busy(now) {
		return ErrVaultBusy
	}
	if !force && (!r.health(now, true).Due || !r.LastAttempt.IsZero() && now.Sub(r.LastAttempt) < vaultScanInterval) {
		return nil
	}
	r.LastAttempt, r.Attempting = now, true
	if err := save(ctx, r); err != nil {
		return err
	}
	m, err := capture(ctx, r)
	r.Attempting = false
	switch {
	case errors.Is(err, ErrVaultSpace):
		r.Failure, err = "space_unavailable", ErrVaultSpace
	case errors.Is(err, ErrVaultRetention):
		r.Failure, err = "retention_unavailable", ErrVaultRetention
	case errors.Is(err, ErrVaultJobsState):
		return err
	case errors.Is(err, ErrVaultRuntime):
		r.Failure, err = "runtime_unavailable", ErrVaultRuntime
	case errors.Is(err, ErrVaultJournal):
		r.Failure, err = "journal_unavailable", ErrVaultJournal
	case err != nil || m.ClusterID != r.ClusterID || m.TakenAt.Before(now) || m.TakenAt.After(time.Now()) ||
		!vaultManifestMatches(r.ID, r.SealID, m, vaultMaxSnapshot) || !m.TakenAt.After(r.LastGood.TakenAt):
		r.Failure, err = "snapshot_failed", ErrVaultBackup
	default:
		if r.verifiedSnapshot() {
			r.keepVerifiedCapture(r.LastGood)
		}
		r.Failure, r.LastGood, r.LastGoodHead = "", m, r.Head
	}
	// Cancellation must not publish a receipt. A failed write leaves the
	// durable attempt marker and the previous receipt intact.
	if ctx.Err() != nil {
		return ErrVaultBackup
	}
	if writeErr := save(ctx, r); writeErr != nil {
		return writeErr
	}
	return err
}

// Pass is wired only to upkeep. Order attempts by age so a failing region
// doesn't always occupy the only transfer slot ahead of other due regions.
func (j *VaultJobs) Pass(ctx context.Context) {
	if j == nil || j.Store == nil || !j.Enabled {
		return
	}
	j.scan(ctx, true)
}

// ReportDisabled is used at startup when cron itself is switched off.
func (j *VaultJobs) ReportDisabled(ctx context.Context) {
	if j != nil && j.Store != nil && !j.Enabled {
		j.scan(ctx, false)
	}
}

func (j *VaultJobs) scan(ctx context.Context, capture bool) {
	log := j.logger()
	all, err := j.Store.List(ctx)
	if err != nil {
		log.Error("vault backup health unavailable")
		return
	}
	type candidate struct {
		id string
		at time.Time
	}
	var due []candidate
	now := time.Now().UTC()
	for _, in := range all {
		if !in.vaultRecorded() || ctx.Err() != nil {
			continue
		}
		r, err := j.Store.vaultJob(ctx, in.ID)
		if err != nil || !r.matches(&in) {
			log.Error("vault backup health unavailable", "installation", in.ID, "reason", "missing_or_inconsistent_record", "maintenance", j.Enabled)
			continue
		}
		if capture && r.Pending != nil && j.resumeGrant(ctx, r) == nil {
			// A successful repair can make an overdue snapshot runnable again.
			r, err = j.Store.vaultJob(ctx, in.ID)
			if err != nil || !r.matches(&in) {
				log.Error("vault backup health unavailable", "installation", in.ID)
				continue
			}
		}
		h := r.health(now, j.Enabled)
		if h.Critical {
			log.Error("vault backup critical", "installation", in.ID, "reason", h.Reason)
		} else if h.Warn {
			log.Warn("vault backup warning", "installation", in.ID, "reason", h.Reason)
		}
		if capture && h.Due && !r.closed() {
			due = append(due, candidate{in.ID, r.LastAttempt})
		}
	}
	slices.SortStableFunc(due, func(l, r candidate) int { return l.at.Compare(r.at) })
	for _, d := range due {
		if ctx.Err() != nil {
			break
		}
		if err := j.RunSnapshot(ctx, d.id, false); err != nil && !errors.Is(err, ErrVaultBusy) {
			log.Warn("vault backup did not complete", "installation", d.id, "reason", err.Error())
		}
	}
}
