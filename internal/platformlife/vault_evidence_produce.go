package platformlife

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"time"
)

// PrepareSiteEvidence records scoped bootstrap material and initializes an
// empty fence under the installation lock. It is only for a provably fresh
// private installation: there must never have been a registered provider,
// and the lifecycle caller must independently prove the Raft volume was
// created for that initial deployment. Never invoke this as rollback repair.
// It neither authorizes project access nor creates custody/backup receipts.
// ContinueVaultInstall is that caller. It passes the context of its own lock
// session; the same material again resumes an interrupted genesis.
func (j *VaultJobs) PrepareSiteEvidence(ctx context.Context, id, region string, fresh bool, m VaultEvidenceMaterial) error {
	return j.prepareSiteEvidence(ctx, id, region, fresh, m, j.newVaultEvidence)
}

func (j *VaultJobs) prepareSiteEvidence(ctx context.Context, id, region string, fresh bool, m VaultEvidenceMaterial, open func(context.Context, *Installation, VaultEvidenceMaterial) (vaultEvidenceRuntime, error)) error {
	if j == nil || !j.Enabled || j.anchor() == nil || !fresh || !validVaultRegion(region) || !m.valid() {
		return ErrVaultRuntime
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		if in.recordedVault() == nil || in.Status.Providers != nil && in.Status.Providers.Vault != "" ||
			strings.SplitN(in.Status.Vault.Workload.VolumeHandle, "/", 2)[0] != region {
			return ErrVaultAccessClosed
		}
		if r != nil && (r.Recovery.Phase != "" || r.Pending != nil && r.Pending.Action != "genesis" || r.LastGood != (VaultSnapshot{}) ||
			r.Site != nil && (!r.matchesSite(in) || r.Site.Region != region || r.Site.Custody != nil || r.Site.Challenge != nil)) {
			return ErrVaultAccessClosed
		}
		rt, err := open(ctx, in, m)
		if err != nil {
			return err
		}
		defer rt.close()
		if rt.verifyAudit(ctx) != nil {
			return ErrVaultAccessClosed
		}
		e := VaultFenceEntry{Action: "genesis"}
		create := r == nil
		if create {
			r = &vaultJobRecord{ID: in.ID, ClusterID: in.Status.Vault.Workload.ClusterID, SealID: in.Status.Vault.SealID, Pending: &e}
		}
		if r.ClusterID != in.Status.Vault.Workload.ClusterID || r.Pending == nil && !r.Head.valid() || r.Pending != nil && r.Head != (VaultJournalHead{}) {
			return ErrVaultAccessClosed
		}
		if r.Site != nil {
			previous, err := r.openMaterial(j.Store.Keys)
			if err != nil || previous != m {
				return ErrVaultAccessClosed
			}
		} else {
			r.Site = &vaultSiteRecord{Location: in.ServiceID, Region: region, WorkloadDigest: vaultWorkloadDigest(in)}
			if !r.matchesSite(in) || r.sealMaterial(j.Store.Keys, m) != nil {
				return ErrVaultRuntime
			}
		}
		if create {
			if _, err := j.Store.vaultJobs().InsertOne(ctx, r); err != nil {
				return ErrVaultJobsState
			}
		} else if err := j.Store.saveVaultJob(ctx, r); err != nil {
			return err
		}
		if r.Pending == nil {
			if !j.anchored(ctx, r) {
				return ErrVaultAccessClosed
			}
			return rt.Backup.WalkFence(ctx, r.ClusterID, r.Head, ignoreVaultFence)
		}
		return j.finishFence(ctx, r, rt.Backup, e, func() error { return nil })
	})
}

// VaultCustodyAudit writes a synchronous portal audit event. It receives
// only fixed event labels and the installation identifier; no keys, artifact,
// challenge, or diagnostic go to the audit sink.
type VaultCustodyAudit func(ctx context.Context, installationID, phase string) error

func breakGlassDigest(r *vaultJobRecord, roleID, secretID string) string {
	h := sha256.Sum256([]byte(strings.Join([]string{"vault-break-glass-v1", r.ID, r.ClusterID, r.SealID, roleID, secretID}, "\x00")))
	return hex.EncodeToString(h[:])
}

func (rt vaultEvidenceRuntime) verifyCustodySource(ctx context.Context, roleID, secretID string) error {
	for _, managed := range []string{rt.Material.EvidenceRoleID, rt.Material.EvidenceSecretID, rt.Material.SnapshotRoleID, rt.Material.SnapshotSecretID} {
		if roleID == managed || secretID == managed {
			return ErrVaultCustody
		}
	}
	return rt.Roles.WithVaultEvidence(ctx, rt.Material.EvidenceRoleID, rt.Material.EvidenceSecretID, func(token string) error {
		if rt.Client.VerifyAudit(ctx, token) != nil {
			return ErrVaultCustody
		}
		return rt.Client.VerifyBreakGlass(ctx, token, roleID, secretID)
	})
}

// IssueVaultCustody creates the encrypted artifact from the actual stored
// seal and the independently scoped, live verified bootstrap authority. The
// caller authenticates the operator and verifies the recipient fingerprint
// out of band. No encrypted bytes leave before the audit and challenge commit.
func (j *VaultJobs) IssueVaultCustody(ctx context.Context, id string, recipient []byte, fingerprint, roleID, secretID string, audit VaultCustodyAudit) ([]byte, error) {
	if j == nil || !j.Enabled || audit == nil || len(recipient) == 0 || len(recipient) > 64<<10 {
		return nil, ErrVaultCustody
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var artifact []byte
	err := j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		if !r.matchesSite(in) || r.closed() || !j.anchored(ctx, r) || r.Site.Custody != nil || r.Site.Challenge != nil && time.Since(r.Site.ChallengeAt) < 24*time.Hour ||
			in.Status.Providers != nil && in.Status.Providers.Vault != "" {
			return ErrVaultCustody
		}
		if audit(ctx, id, "issue_intent") != nil {
			return ErrVaultCustody
		}
		rt, err := j.openVaultEvidence(ctx, in, r)
		if err != nil {
			return ErrVaultCustody
		}
		defer rt.close()
		if rt.verifyCustodySource(ctx, roleID, secretID) != nil {
			return ErrVaultCustody
		}
		sec, err := j.Store.Secrets(ctx, id)
		if err != nil || sec == nil {
			return ErrVaultCustody
		}
		kit, pending, err := in.sealCustodyKit(j.Store.Keys, sec, recipient, fingerprint, roleID, secretID)
		if err != nil {
			return ErrVaultCustody
		}
		r.Site.Challenge, r.Site.ChallengeAt, r.Site.BreakGlassDigest = &pending, time.Now().UTC(), breakGlassDigest(r, roleID, secretID)
		if audit(ctx, id, "issue_outcome") != nil || j.Store.saveVaultJob(ctx, r) != nil {
			clear(kit)
			return ErrVaultCustody
		}
		artifact = kit
		return nil
	})
	return artifact, err
}

// ConfirmVaultCustody consumes exactly one stored challenge and atomically
// persists its receipt. A caller supplies only the answer, never the receipt.
func (j *VaultJobs) ConfirmVaultCustody(ctx context.Context, id, answer string, audit VaultCustodyAudit) (VaultCustodyReceipt, error) {
	var receipt VaultCustodyReceipt
	if j == nil || !j.Enabled || audit == nil {
		return receipt, ErrVaultCustody
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		if !r.matchesSite(in) || r.closed() || !j.anchored(ctx, r) || r.Site.Custody != nil || r.Site.Challenge == nil || !sha256Hex.MatchString(r.Site.BreakGlassDigest) ||
			r.Site.ChallengeAt.After(time.Now()) || time.Since(r.Site.ChallengeAt) >= 24*time.Hour {
			return ErrVaultCustody
		}
		if audit(ctx, id, "confirm_intent") != nil {
			return ErrVaultCustody
		}
		rt, err := j.openVaultEvidence(ctx, in, r)
		if err != nil {
			return ErrVaultCustody
		}
		defer rt.close()
		if rt.verifyAudit(ctx) != nil {
			return ErrVaultCustody
		}
		pending := *r.Site.Challenge
		result, err := in.confirmVaultCustody(&pending, answer)
		if err != nil {
			return ErrVaultCustody
		}
		r.Site.Challenge, r.Site.ChallengeAt, r.Site.Custody = nil, time.Time{}, &result
		if audit(ctx, id, "confirm_outcome") != nil || j.Store.saveVaultJob(ctx, r) != nil {
			return ErrVaultCustody
		}
		receipt = result
		return nil
	})
	return receipt, err
}

// leasedVaultSnapshot authenticates only at the moment the scoped snapshot
// stream is opened; no scheduled token persists in the receipt database.
type leasedVaultSnapshot struct{ runtime vaultEvidenceRuntime }

func (s leasedVaultSnapshot) open(ctx context.Context, max int64, consume func(io.Reader) error) error {
	rt := s.runtime
	return rt.Roles.WithVaultSnapshot(ctx, rt.Material.SnapshotRoleID, rt.Material.SnapshotSecretID, func(token string) error {
		return rt.Client.Snapshot(ctx, token, max, consume)
	})
}
