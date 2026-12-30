package platformlife

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type vaultSiteRecord struct {
	Location, Region, WorkloadDigest string
	RuntimeKeyID, RuntimeBlob        string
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
	return r.matches(in) && r.Site != nil && in.recordedVault() != nil && r.ClusterID == in.Status.Vault.Workload.ClusterID &&
		r.Site.Location != "" && r.Site.Location == in.ServiceID && validVaultRegion(r.Site.Region) &&
		strings.SplitN(in.Status.Vault.Workload.VolumeHandle, "/", 2)[0] == r.Site.Region &&
		r.Site.WorkloadDigest == vaultWorkloadDigest(in)
}

func validVaultRegion(region string) bool { return len(region) <= 63 && label.MatchString(region) }

func (r *vaultJobRecord) accessMatches(in *Installation, service, location, region string, now time.Time) bool {
	return r.matchesSite(in) && service != "" && service != location && in.Status.Phase == PhaseReady && in.Installed() &&
		in.Status.Providers != nil && in.Status.Providers.Vault == service && r.Site.Location == location && r.Site.Region == region &&
		!r.closed() && !r.Attempting && r.Site.Challenge == nil && r.Site.Custody.matches(r.ID, r.SealID, now) && !r.health(now, true).Warn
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
	Client   *vault.Client
	Backup   *VaultBackup
	Roles    vaultSiteRoleLease
	Material VaultEvidenceMaterial
}

func (rt vaultEvidenceRuntime) close() {
	rt.Client.CloseIdleConnections()
	for _, c := range []*http.Client{vaultBackupHTTP(rt.Backup.reader), vaultBackupHTTP(rt.Backup.writer)} {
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
	return vaultEvidenceRuntime{Client: c, Backup: b, Roles: leases, Material: m}, nil
}

// vaultGrowthAllowed stays closed until the limited space reader can verify
// available space on both the owned RustFS backing volume and the Raft disk.
// A quota, configured size, successful health read or old snapshot is not
// evidence of present physical headroom.
func (j *VaultJobs) vaultGrowthAllowed(context.Context, *Installation, *vaultJobRecord) bool {
	return false
}

// WithVaultAccess is the installation-level gate for a request whose project
// authorization and intent audit have already succeeded. Hold the same lock as
// snapshot, journal, restore and platform mutations through the callback.
// Return the original context to the operation so a project lock, if any,
// remains its database session; gate reads stay on the regional session.
func (j *VaultJobs) WithVaultAccess(ctx context.Context, id, service, location, region string, use func(context.Context, *Installation, bool) error) error {
	if j == nil || !j.Enabled || use == nil {
		return ErrVaultAccessClosed
	}
	return j.Store.withVaultJob(ctx, id, func(locked context.Context, in *Installation, r *vaultJobRecord) error {
		if !r.accessMatches(in, service, location, region, time.Now().UTC()) {
			return ErrVaultAccessClosed
		}
		check, cancel := context.WithTimeout(locked, 30*time.Second)
		defer cancel()
		rt, err := j.openVaultEvidence(check, in, r)
		if err != nil {
			return ErrVaultAccessClosed
		}
		defer rt.close()
		if rt.verifyAudit(check) != nil || rt.Backup.walkFence(check, r.ClusterID, r.Head, r.LastGoodHead, ignoreVaultFence) != nil {
			return ErrVaultAccessClosed
		}
		// Match the exact version and length now; Save verified the full
		// bytes. Restore and export fully verify again before use.
		data, err := rt.Backup.version(check, r.LastGood)
		if err != nil {
			return ErrVaultAccessClosed
		}
		if data.Close() != nil {
			return ErrVaultAccessClosed
		}
		current, err := j.Store.vaultJob(check, id)
		if err != nil || !current.accessMatches(in, service, location, region, time.Now().UTC()) || current.Head != r.Head || current.LastGood != r.LastGood {
			return ErrVaultAccessClosed
		}
		// Never extrapolate from admission-time capacity, S3 object sizes
		// alone or the presence of a healthy backup.
		growth := j.vaultGrowthAllowed(pgdoc.WithoutAdvisoryLockSession(check), in, r)
		if check.Err() != nil {
			return ErrVaultAccessClosed
		}
		return use(ctx, in, growth)
	})
}
