package platformlife

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type vaultSiteRecord struct {
	Location, Region, WorkloadDigest string
	RuntimeKeyID, RuntimeBlob        string
	BreakGlassDigest                 string
	Custody                          *VaultCustodyReceipt   `json:",omitempty"`
	Challenge                        *VaultCustodyChallenge `json:",omitempty"`
	ChallengeAt                      time.Time
}

func vaultWorkloadDigest(in *Installation) string {
	p, _ := json.Marshal(in.Status.Vault.Workload)
	digest := sha256.Sum256(p)
	return hex.EncodeToString(digest[:])
}

func (r *VaultCustodyReceipt) matches(id, seal string, now time.Time) bool {
	return r != nil && r.InstallationID == id && r.SealID == seal && !r.ConfirmedAt.IsZero() && !r.ConfirmedAt.After(now) &&
		sha256Hex.MatchString(r.KitSHA256) && validVaultFingerprint(r.Recipient)
}

func validVaultFingerprint(s string) bool {
	if len(s) != 40 && len(s) != 64 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// The current workload's immutable identifiers are part of custody and
// backup evidence. Rediscovery cannot silently adopt a different cluster or
// replace the original disk, even with the same generation string.
func (r *vaultJobRecord) matchesSite(in *Installation) bool {
	return r.matches(in) && r.Site != nil && in.completeVault() != nil && r.ClusterID == in.Status.Vault.Workload.ClusterID &&
		r.Site.Location != "" && r.Site.Location == in.ServiceID && validVaultRegion(r.Site.Region) &&
		strings.SplitN(in.Status.Vault.Workload.VolumeHandle, "/", 2)[0] == r.Site.Region &&
		r.Site.WorkloadDigest == vaultWorkloadDigest(in)
}

func validVaultRegion(region string) bool { return len(region) <= 63 && label.MatchString(region) }

func (r *vaultJobRecord) accessMatches(in *Installation, service, location, region string, now time.Time) bool {
	return service != "" && service != location && r.ready(in, location, region, now) && in.Status.Providers != nil && in.Status.Providers.Vault == service
}

func (r *vaultJobRecord) ready(in *Installation, location, region string, now time.Time) bool {
	return r.matchesSite(in) && (in.Status.Phase == PhaseReady || in.Status.Phase == PhaseApplying) && in.Installed() && in.Status.TargetBOM == nil &&
		r.Site.Location == location && r.Site.Region == region && !r.closed() && r.Site.Challenge == nil && sha256Hex.MatchString(r.Site.BreakGlassDigest) &&
		r.Site.Custody.matches(r.ID, r.SealID, now) && r.verifiedSnapshot() && !r.LastGood.TakenAt.After(now)
}

// A verified prior copy still protects reads during a transfer or after a
// missed backup. Publication additionally needs a settled, healthy receipt.
func (r *vaultJobRecord) backupAllowsGrowth(now time.Time) bool {
	return !r.health(now, true).Warn
}

func (r *vaultJobRecord) canPublish(now time.Time) bool {
	return !r.Attempting && r.backupAllowsGrowth(now)
}

// These are private runtime contracts. An absent implementation (including an
// older private client) is a hard refusal, not permission to use a different
// AppRole, a generic credential, a raw endpoint or a receipt supplied by the
// caller. The no-login private client must independently verify the mounts,
// active voter and fixed version before returning.
type vaultSitePrivateRuntime interface {
	VaultPrivateRuntime(context.Context, *kamajik8s.Client, *Secrets, *textcrypt.BlobKeys) (*vault.Client, error)
}

type vaultSiteRoleLease interface {
	WithVaultEvidence(context.Context, string, string, func(string) error) error
	WithVaultSnapshot(context.Context, string, string, func(string) error) error
}

// vaultSiteClient is what evidence, custody and snapshots ask of the voter.
type vaultSiteClient interface {
	VerifyAudit(ctx context.Context, token string) error
	VerifyBreakGlass(ctx context.Context, token, roleID, secretID string) error
	CaptureRecoveryControl(context.Context, string, vault.RecoveryControl) (vault.RecoveryControl, error)
	Snapshot(ctx context.Context, token string, max int64, consume func(io.Reader) error) error
	StepDown(ctx context.Context, token string) error
	vaultRaft
	CloseIdleConnections()
}

// VaultEvidenceMaterial is the separately scoped bootstrap output, not a
// receipt or HTTP request DTO. None of it is stored in plaintext. Break-glass
// authority is supplied just for custody and is never retained here.
type VaultEvidenceMaterial struct {
	EvidenceRoleID, EvidenceSecretID string
	SnapshotRoleID, SnapshotSecretID string
	Writer, Reader                   S3Key
}

func (VaultEvidenceMaterial) String() string     { return "[sealed vault evidence authority]" }
func (m VaultEvidenceMaterial) GoString() string { return m.String() }

func (m VaultEvidenceMaterial) valid() bool {
	seen := map[string]bool{}
	for _, id := range []string{m.EvidenceRoleID, m.EvidenceSecretID, m.SnapshotRoleID, m.SnapshotSecretID} {
		if !vaultClusterID.MatchString(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true // Store endpoint, principal names and distinct keys are validated by VaultBackupStore.
}

func siteVaultAAD(r *vaultJobRecord) []byte {
	return []byte(strings.Join([]string{"vault-evidence-runtime-v1", r.ID, r.ClusterID, r.SealID, r.Site.Location, r.Site.Region, r.Site.WorkloadDigest}, "\x00"))
}

func (r *vaultJobRecord) sealMaterial(keys *textcrypt.BlobKeys, m VaultEvidenceMaterial) error {
	pl, err := json.Marshal(m)
	if err != nil {
		return ErrVaultRuntime
	}
	defer clear(pl)
	if len(pl) > 8192 {
		return ErrVaultRuntime
	}
	id, blob, err := keys.Seal(pl, siteVaultAAD(r))
	if err != nil {
		return ErrVaultRuntime
	}
	r.Site.RuntimeKeyID, r.Site.RuntimeBlob = id, base64.StdEncoding.EncodeToString(blob)
	return nil
}

func (r *vaultJobRecord) openMaterial(keys *textcrypt.BlobKeys) (VaultEvidenceMaterial, error) {
	if r.Site == nil || len(r.Site.RuntimeBlob) > 16<<10 {
		return VaultEvidenceMaterial{}, ErrVaultRuntime
	}
	blob, err := base64.StdEncoding.Strict().DecodeString(r.Site.RuntimeBlob)
	if err != nil {
		return VaultEvidenceMaterial{}, ErrVaultRuntime
	}
	plain, err := keys.Open(r.Site.RuntimeKeyID, blob, siteVaultAAD(r))
	if err != nil {
		return VaultEvidenceMaterial{}, ErrVaultRuntime
	}
	defer clear(plain)
	var m VaultEvidenceMaterial
	if json.Unmarshal(plain, &m) != nil || !m.valid() {
		return VaultEvidenceMaterial{}, ErrVaultRuntime
	}
	return m, nil
}

type vaultEvidenceRuntime struct {
	Client   vaultSiteClient
	Backup   *VaultBackup
	Roles    vaultSiteRoleLease
	Material VaultEvidenceMaterial
	Workload vaultSpaceCluster
}

func (rt vaultEvidenceRuntime) close() {
	rt.Client.CloseIdleConnections()
	rt.Backup.closeIdleConnections()
}

func (b *VaultBackup) closeIdleConnections() {
	for _, c := range []*http.Client{vaultBackupHTTP(b.reader), vaultBackupHTTP(b.writer)} {
		if c != nil {
			c.CloseIdleConnections()
		}
	}
}

func vaultBackupHTTP(c *s3.Client) *http.Client {
	h, _ := c.Options().HTTPClient.(*http.Client)
	return h
}

func (rt vaultEvidenceRuntime) verifyAudit(ctx context.Context) error {
	return rt.Roles.WithVaultEvidence(ctx, rt.Material.EvidenceRoleID, rt.Material.EvidenceSecretID, func(token string) error {
		return rt.Client.VerifyAudit(ctx, token)
	})
}

func (j *VaultJobs) openVaultEvidence(ctx context.Context, in *Installation, r *vaultJobRecord) (vaultEvidenceRuntime, error) {
	if !r.matchesSite(in) {
		return vaultEvidenceRuntime{}, ErrVaultRuntime
	}
	m, err := r.openMaterial(j.Store.Keys)
	if err != nil {
		return vaultEvidenceRuntime{}, ErrVaultRuntime
	}
	if j.evidence != nil {
		return j.evidence(ctx, in, m)
	}
	return j.newVaultEvidence(ctx, in, m)
}

func (j *VaultJobs) newVaultEvidence(ctx context.Context, in *Installation, m VaultEvidenceMaterial) (vaultEvidenceRuntime, error) {
	var empty vaultEvidenceRuntime
	b, err := in.VaultBackupStore(m.Writer, m.Reader)
	if err != nil || !m.valid() {
		return empty, ErrVaultRuntime
	}
	private, ok := any(in).(vaultSitePrivateRuntime)
	if !ok {
		return empty, ErrVaultRuntime
	}
	sec, err := j.Store.Secrets(ctx, in.ID)
	if err != nil || sec == nil {
		return empty, ErrVaultRuntime
	}
	_, wl := RollClients(ctx, in, sec)
	if wl == nil {
		return empty, ErrVaultRuntime
	}
	c, err := private.VaultPrivateRuntime(ctx, wl, sec, j.Store.Keys)
	if err != nil || c == nil {
		return empty, ErrVaultRuntime
	}
	leases, ok := any(c).(vaultSiteRoleLease)
	if !ok {
		c.CloseIdleConnections()
		return empty, ErrVaultRuntime
	}
	return vaultEvidenceRuntime{Client: c, Backup: b, Roles: leases, Material: m, Workload: wl}, nil
}

// WithVaultAccess is the installation-level gate for a request whose project
// authorization and intent audit have already succeeded. Hold shared site
// admission through the callback and the final check, not a transfer lock.
// It checks the live site every time; WithVaultRead is the way for reads.
func (j *VaultJobs) WithVaultAccess(ctx context.Context, id, service, location, region string, use func(context.Context, *Installation, bool) error) error {
	if j == nil || use == nil || !j.serving(id) {
		return ErrVaultAccessClosed
	}
	return j.withVerifiedVaultSite(ctx, id, location, region, vaultAdmission, func(ctx context.Context, in *Installation, growth bool) error {
		if service == "" || service == location || in.Status.Providers == nil || in.Status.Providers.Vault != service {
			return vaultRefused(id, "provider", "the installation has another provider, or none")
		}
		return use(ctx, in, growth)
	})
}

// VaultUsageContinuity is a receipt of the region's protected recovery fence,
// not provider credentials or an upstream secret name. Read it from within
// WithVaultAccess. An open recovery case refuses it. The journal head is left
// out: a login change of any project moves it and changes nobody's usage.
func (j *VaultJobs) VaultUsageContinuity(ctx context.Context, in *Installation, location, region string) (string, error) {
	if j == nil || j.Store == nil || in == nil {
		return "", ErrVaultAccessClosed
	}
	r, err := j.Store.vaultJob(ctx, in.ID)
	if err != nil {
		return "", ErrVaultAccessClosed
	}
	return r.usageContinuity(in, location, region, time.Now().UTC())
}

func (r *vaultJobRecord) usageContinuity(in *Installation, location, region string, now time.Time) (string, error) {
	if !r.ready(in, location, region, now) {
		return "", ErrVaultAccessClosed
	}
	body, err := json.Marshal([]any{r.ClusterID, r.SealID, r.Site.WorkloadDigest})
	if err != nil {
		return "", ErrVaultAccessClosed
	}
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:]), nil
}

// VaultBackupTaken is the time of the last verified snapshot and whether the
// next one is late or failed. Call it within WithVaultAccess or WithVaultRead.
func (j *VaultJobs) VaultBackupTaken(ctx context.Context, id string) (time.Time, bool, error) {
	if j == nil || j.Store == nil {
		return time.Time{}, false, ErrVaultAccessClosed
	}
	r, err := j.Store.vaultJob(ctx, id)
	if err != nil || r == nil {
		return time.Time{}, false, ErrVaultAccessClosed
	}
	h := r.health(time.Now().UTC(), j.Enabled)
	return h.LastGood, h.Warn, nil
}

// WithVaultRegistrationEvidence holds the regional lock and requires actual
// headroom before allowing the guarded publisher to write its provider. The
// callback receives the regional lock-owning session for that commit.
func (j *VaultJobs) WithVaultRegistrationEvidence(ctx context.Context, id, location, region string, use func(context.Context, *Installation) error) error {
	if j == nil || !j.Enabled || j.anchor() == nil || use == nil {
		return ErrVaultAccessClosed
	}
	return j.withVerifiedVaultSite(ctx, id, location, region, vaultPublication, func(ctx context.Context, in *Installation, growth bool) error {
		if !growth {
			gate := VaultGateOf(ctx)
			logVaultGate(id, gate.Name, gate.Read)
			return ErrVaultSpace
		}
		return use(ctx, in)
	})
}

func (j *VaultJobs) withVerifiedVaultSite(ctx context.Context, id, location, region string, op vaultOperation, use func(context.Context, *Installation, bool) error) error {
	return j.withVaultSiteOperation(ctx, id, location, region, op,
		func(locked context.Context, in *Installation, _ *vaultJobRecord, _ vaultEvidenceRuntime, growth bool) error {
			return use(locked, in, growth)
		})
}

// The ordinary operation leaves the expected receipt untouched. A journaled
// grant change can replace it only after its durable commit on locked.
func (j *VaultJobs) withVaultSiteOperation(ctx context.Context, id, location, region string, op vaultOperation,
	use func(locked context.Context, in *Installation, expected *vaultJobRecord, runtime vaultEvidenceRuntime, growth bool) error) error {
	return j.Store.withVaultJob(ctx, id, op, func(locked context.Context, in *Installation, r *vaultJobRecord) error {
		now := time.Now().UTC()
		if !r.ready(in, location, region, now) || op != vaultAdmission && in.Status.Phase != PhaseReady ||
			op == vaultPublication && !r.canPublish(now) || op == vaultMutation && r.busy(now) {
			return vaultRefused(id, "record", fmt.Sprintf("%s, snapshot running: %t", r.recordState(in, now), r != nil && r.busy(now)))
		}
		check, cancel := context.WithTimeout(locked, 30*time.Second)
		defer cancel()
		rt, current, err := j.checkVaultSite(check, in, r, location, region, VaultJournalHead{})
		if err != nil {
			// Keep the refusal, but let the sampler distinguish an expired site check.
			if check.Err() == context.DeadlineExceeded {
				return errors.Join(err, context.DeadlineExceeded)
			}
			return err
		}
		defer rt.close()
		// Failure to measure headroom stops data growth, not reads. An old
		// backup, successful health check or a quota cannot establish room.
		gate := current.backupGate(time.Now().UTC())
		if gate == nil {
			gate = observeVaultGrowth(check, in, rt.Workload, current.LastGood.Size)
			if check.Err() == nil {
				j.noteVaultRoom(id, gate)
			}
		}
		if op == vaultAdmission && gate == nil {
			// A request that waited for the lock while the Vault was withdrawn writes nothing.
			if withdrawn, err := j.Store.vaultWithdrawn(check, in); err != nil {
				gate = &VaultGate{vaultGateWithdrawn, "the record of the provider could not be read", now}
			} else if !withdrawn.IsZero() {
				gate = &VaultGate{vaultGateWithdrawn, "withdrawn at " + withdrawn.Format(time.RFC3339), now}
			}
		}
		if err := check.Err(); err != nil {
			return errors.Join(vaultRefused(id, "check_time", "the checks of the site took longer than 30 seconds, or the request ended"), err)
		}
		if err := use(context.WithValue(locked, vaultGateKey{}, gate), in, r, rt, gate == nil); err != nil {
			return err
		}
		return j.checkVaultResult(locked, in, r, location, region, op)
	})
}

// checkVaultSite proves the live site against the protected record. The caller
// closes the returned runtime. walked is a head of this journal that this
// process verified before, or zero to read it from its first entry.
func (j *VaultJobs) checkVaultSite(ctx context.Context, in *Installation, r *vaultJobRecord, location, region string, walked VaultJournalHead) (rt vaultEvidenceRuntime, current *vaultJobRecord, err error) {
	if !j.anchored(ctx, r) {
		return rt, nil, vaultRefused(in.ID, "continuity", "the continuity storage does not confirm the head of the journal")
	}
	rt, err = j.openVaultEvidence(ctx, in, r)
	if err != nil {
		return rt, nil, vaultRefused(in.ID, "voter", "the platform cluster, the recorded disk, the identity of the portal or the active voter could not be verified")
	}
	defer func() {
		if err != nil {
			rt.close()
		}
	}()
	if err := rt.verifyAudit(ctx); err != nil {
		return rt, nil, vaultRefused(in.ID, "audit", err)
	}
	if err := rt.Backup.walkFenceFrom(ctx, r.ClusterID, walked, r.Head, r.LastGoodHead, ignoreVaultFence); err != nil {
		return rt, nil, vaultRefused(in.ID, "journal", err)
	}
	// Match the exact version and length now; Save verified the full
	// bytes. Restore and export fully verify again before use.
	if !rt.Backup.holds(ctx, r.LastGood) {
		return rt, nil, vaultRefused(in.ID, "last_snapshot", "the internal store does not have the last verified snapshot of "+r.LastGood.TakenAt.Format(time.RFC3339))
	}
	current, err = j.Store.vaultJob(ctx, in.ID)
	if err != nil || !current.sameReadyEvidence(r, in, location, region, time.Now().UTC()) {
		return rt, nil, vaultRefused(in.ID, "record", "the protected record changed during the check")
	}
	return rt, current, nil
}

// Suppress the result on lost lock session, changed authority or recovery.
// A concurrently finished snapshot may advance only the backup receipt.
func (j *VaultJobs) checkVaultResult(ctx context.Context, in *Installation, before *vaultJobRecord, location, region string, op vaultOperation) error {
	if op == vaultAdmission {
		current, err := j.Store.vaultInstallation(ctx, in.ID, true)
		if err != nil || *current.Status.Vault != *in.Status.Vault || *current.Status.BOM != *in.Status.BOM ||
			current.Status.Providers == nil || current.Status.Providers.Vault != in.Status.Providers.Vault {
			return vaultRefused(in.ID, "record", "the installation changed during the request")
		}
		in = current
	}
	final, err := j.Store.vaultJob(ctx, in.ID)
	now := time.Now().UTC()
	if err != nil || !final.sameReadyEvidence(before, in, location, region, now) || op == vaultPublication && !final.canPublish(now) ||
		!j.anchored(ctx, final) {
		return vaultRefused(in.ID, "record", "the protected record or the continuity storage changed during the request")
	}
	return nil
}

func (r *vaultJobRecord) sameReadyEvidence(before *vaultJobRecord, in *Installation, location, region string, now time.Time) bool {
	return r.ready(in, location, region, now) && r.Head == before.Head &&
		(r.LastGood == before.LastGood && r.LastGoodHead == before.LastGoodHead || r.LastGood.TakenAt.After(before.LastGood.TakenAt) && r.LastGoodHead == r.Head) &&
		*r.Site.Custody == *before.Site.Custody && r.Site.BreakGlassDigest == before.Site.BreakGlassDigest &&
		r.Site.RuntimeKeyID == before.Site.RuntimeKeyID && r.Site.RuntimeBlob == before.Site.RuntimeBlob
}
