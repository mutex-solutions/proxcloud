package platformlife

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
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

// VaultAudit writes a synchronous portal audit event. It receives only fixed
// event labels and the installation identifier; no keys, artifact, challenge,
// or diagnostic go to the audit sink.
type VaultAudit func(ctx context.Context, installationID, phase string) error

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

// vaultKitAnswerTime is how long one downloaded kit can be confirmed.
const vaultKitAnswerTime = 24 * time.Hour

func (s *vaultSiteRecord) kitPending(now time.Time) bool {
	return s.Challenge != nil && now.Sub(s.ChallengeAt) < vaultKitAnswerTime
}

// IssueVaultCustody creates the encrypted artifact from the actual stored
// seal and the break-glass login that the onboarding made, which the live voter
// confirms. The caller authenticates the operator, who verified the recipient
// fingerprint out of band. No encrypted bytes leave before the audit and
// challenge commit. A kit that waits for its answer is replaced only with replace.
func (j *VaultJobs) IssueVaultCustody(ctx context.Context, id string, recipient []byte, fingerprint string, replace bool, audit VaultAudit) ([]byte, error) {
	if j == nil || !j.Enabled || audit == nil || len(recipient) == 0 || len(recipient) > 64<<10 {
		return nil, ErrVaultCustody
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var artifact []byte
	err := j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		switch {
		case in.Status.Vault.Onboarding.Phase != vaultAwaitingCustody:
			return VaultInstallStop("The voter is not enrolled yet. Send vault/continue until the phase is " + vaultAwaitingCustody + ".")
		case !r.matchesSite(in) || r.closed() || in.Status.Providers != nil && in.Status.Providers.Vault != "" && r.Site.Custody == nil:
			return ErrVaultCustody
		case r.Site.Custody != nil:
			return VaultInstallStop("The recovery kit is confirmed already. The portal no longer has its break-glass login, so it cannot make another one.")
		case !j.anchored(ctx, r):
			return errVaultNoContinuity
		case r.Site.kitPending(time.Now()) && !replace:
			return VaultInstallStop("A recovery kit waits for its answer. If that file is lost, send the request with confirm set to REPLACE RECOVERY KIT " + id + ". The answer of the old file is then refused.")
		}
		if audit(ctx, id, "issue_intent") != nil {
			return ErrVaultCustody
		}
		sec, err := j.Store.Secrets(ctx, id)
		if err != nil || sec == nil || sec.Vault == nil {
			return ErrVaultCustody
		}
		var made vaultBootstrap
		if in.openVaultCredential(j.Store.Keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &made) != nil {
			return ErrVaultCustody
		}
		login := made.Roles.BreakGlass
		rt, err := j.openVaultEvidence(ctx, in, r)
		if err != nil {
			return errVaultVoterAway
		}
		defer rt.close()
		if rt.verifyCustodySource(ctx, login.RoleID, login.SecretID) != nil {
			return VaultInstallStop("The voter did not confirm its audit device and the break-glass login for the kit. No kit was made.")
		}
		kit, pending, err := in.sealCustodyKit(j.Store.Keys, sec, recipient, fingerprint, login.RoleID, login.SecretID)
		if err != nil {
			return VaultInstallStop("No kit was made for this recipient. Send one armored OpenPGP public key that can encrypt, and its full fingerprint.")
		}
		r.Site.Challenge, r.Site.ChallengeAt, r.Site.BreakGlassDigest = &pending, time.Now().UTC(), breakGlassDigest(r, login.RoleID, login.SecretID)
		if audit(ctx, id, "issue_outcome") != nil || j.Store.saveVaultJob(ctx, r) != nil {
			clear(kit)
			return ErrVaultCustody
		}
		artifact = kit
		return nil
	})
	return artifact, err
}

const (
	errVaultVoterAway    = VaultInstallStop("The recorded voter, its disk or the platform cluster could not be verified. Look at the voter, then try again.")
	errVaultNoContinuity = VaultInstallStop("The independent continuity storage is not open or does not have the journal head of the portal.")
)

// ConfirmVaultCustody consumes exactly one stored challenge. The receipt, the
// success audit and the removal of the break-glass login from the portal are
// one commit. A caller supplies only the answer, never the receipt.
func (j *VaultJobs) ConfirmVaultCustody(ctx context.Context, id, answer string, audit VaultAudit) (VaultCustodyReceipt, error) {
	var receipt VaultCustodyReceipt
	if j == nil || !j.Enabled || audit == nil {
		return receipt, ErrVaultCustody
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		switch {
		case !r.matchesSite(in) || r.closed():
			return ErrVaultCustody
		case r.Site.Custody != nil:
			return VaultInstallStop("The recovery kit is confirmed already.")
		case !r.Site.kitPending(time.Now()):
			return VaultInstallStop("No recovery kit waits for an answer, or it is older than 24 hours. Download a new one.")
		case !j.anchored(ctx, r):
			return errVaultNoContinuity
		case !sha256Hex.MatchString(r.Site.BreakGlassDigest) || r.Site.ChallengeAt.After(time.Now()):
			return ErrVaultCustody
		}
		if audit(ctx, id, "confirm_intent") != nil {
			return ErrVaultCustody
		}
		rt, err := j.openVaultEvidence(ctx, in, r)
		if err != nil {
			return errVaultVoterAway
		}
		defer rt.close()
		if rt.verifyAudit(ctx) != nil {
			return errVaultVoterAway
		}
		pending := *r.Site.Challenge
		result, err := in.confirmVaultCustody(&pending, answer)
		if err != nil {
			return VaultInstallStop("This is not the challenge inside the kit that was downloaded last. Nothing was recorded.")
		}
		sec, err := j.Store.Secrets(ctx, id)
		if err != nil || sec == nil || sec.Vault == nil || in.dropVaultBootstrap(j.Store.Keys, sec, true) != nil {
			return ErrVaultCustody
		}
		r.Site.Challenge, r.Site.ChallengeAt, r.Site.Custody = nil, time.Time{}, &result
		if j.Store.DB.WithTx(ctx, func(tc context.Context) error {
			if err := j.Store.saveVaultJob(tc, r); err != nil {
				return err
			}
			ok, err := j.Store.secrets().SetByID(tc, id, pgdoc.M{"vault.bootstrap": sec.Vault.Bootstrap, "updatedAt": time.Now().UTC()}, nil)
			if err != nil || !ok {
				return ErrVaultCustody
			}
			return audit(tc, id, "confirm_outcome")
		}) != nil {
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
