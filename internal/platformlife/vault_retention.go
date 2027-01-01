package platformlife

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
)

const vaultBackupInterval = 6 * time.Hour

// RetentionDays is an enable-time bound, not a reservation. Count only
// whole days plus two additional copies for an upload and a pre-change copy.
// Caller supplies measured usage including incomplete uploads and expiry lag.
func (s VaultSpace) RetentionDays(largest int64) (int, error) {
	if largest < 1 || largest > vaultMaxSnapshot {
		return 0, ErrVaultSpace
	}
	for days := 7; days >= 1; days-- {
		copies := int64(days)*int64(24*time.Hour/vaultBackupInterval) + 2
		if s.fits(0, copies*largest) {
			return days, nil
		}
	}
	return 0, ErrVaultSpace
}

// VaultBackupHealth only describes the scheduler's obligation. Missing,
// future-dated or stale receipts cannot serve as evidence of a good backup.
type VaultBackupHealth struct {
	Due      bool
	Warn     bool
	Critical bool
}

func (b *VaultBackup) Health(now time.Time, last VaultSnapshot, lastFailed bool) VaultBackupHealth {
	if now.IsZero() || !b.manifestMatches(last, vaultMaxSnapshot) || last.TakenAt.After(now) {
		return VaultBackupHealth{Due: true, Warn: true, Critical: true}
	}
	age := now.Sub(last.TakenAt)
	return VaultBackupHealth{Due: age >= vaultBackupInterval, Warn: lastFailed || age >= 2*vaultBackupInterval, Critical: age >= 2*vaultBackupInterval}
}

func vaultStorePolicy(id string, write bool) map[string]any {
	arn := "arn:aws:s3:::" + vaultBucket(id)
	allow := func(actions []string, path string) map[string]any {
		return map[string]any{"Effect": "Allow", "Action": actions, "Resource": []string{arn + path}}
	}
	// No lifecycle, delete, retention or admin permissions. ListBucket on
	// this dedicated bucket lets the reader distinguish NoSuchKey from 403
	// at the end of the journal. It cannot read an unversioned snapshot.
	statements := []any{
		allow([]string{"s3:ListBucket"}, ""),
		allow([]string{"s3:GetObjectVersion"}, "/snapshots/*"),
		allow([]string{"s3:GetObject"}, "/fence/*"),
	}
	if write {
		statements = []any{
			allow([]string{"s3:PutObject", "s3:AbortMultipartUpload"}, "/snapshots/*"),
			allow([]string{"s3:PutObject"}, "/fence/*"),
		}
	}
	return map[string]any{"Version": "2012-10-17", "Statement": statements}
}

type vaultBucketSetup func(context.Context, client.ObjectStoreConfig, string, string, string, map[string]any) error

// checkVaultBackupUsers runs before the first PrepareVaultBackupStore of an
// onboarding: a user of that name from elsewhere has a secret that nobody here
// knows. The bucket may exist. Its name belongs to this installation, nothing
// in it is replaced, and each Vault cluster has its own paths in it.
func (in *Installation) checkVaultBackupUsers(ctx context.Context, root, writer, reader S3Key, exists func(context.Context, client.ObjectStoreConfig, string) (bool, error)) error {
	b, cfg, err := in.vaultStoreAdmin(root, writer, reader)
	if err != nil {
		return ErrVaultBackup
	}
	defer b.closeIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, k := range []S3Key{writer, reader} {
		found, err := exists(ctx, cfg, k.AccessKey)
		if err != nil {
			return ErrVaultBackup
		}
		if found {
			return VaultInstallStop("The internal object store already has the user " + k.AccessKey + ", which this onboarding did not make. Nothing was changed. Remove that user from the store, then continue again.")
		}
	}
	return nil
}

// vaultStoreAdmin is the store as its root key reaches it over the pinned
// transport, and the data path of the two limited principals.
func (in *Installation) vaultStoreAdmin(root, writer, reader S3Key) (*VaultBackup, client.ObjectStoreConfig, error) {
	b, err := in.VaultBackupStore(writer, reader)
	if err != nil || root.AccessKey == "" || root.SecretKey == "" || root.AccessKey == writer.AccessKey || root.AccessKey == reader.AccessKey || root.SecretKey == writer.SecretKey || root.SecretKey == reader.SecretKey {
		return nil, client.ObjectStoreConfig{}, ErrVaultBackup
	}
	url := fmt.Sprintf("https://%s:%d", in.Spec.ObjectStore.Host, storeAdminInternalPort)
	// Reuse only the pinned HTTP transport, not the SDK's data credentials.
	transport, ok := b.writer.Options().HTTPClient.(*http.Client)
	if !ok || transport == nil {
		return nil, client.ObjectStoreConfig{}, ErrVaultBackup
	}
	return b, client.ObjectStoreConfig{S3Endpoint: url, AdminURL: url, Region: storeRegion, AdminAccessKey: root.AccessKey, AdminSecretKey: root.SecretKey, CABundle: in.storeTrustBundle(), InternalHTTP: transport}, nil
}

// PrepareVaultBackupStore is a provisioning-only operation. Use the existing
// managed RustFS helper for the versioned bucket and scoped principals, then
// discard admin authority. Data operations cannot change users or lifecycle.
// Caller must verify ownership before provisioning (checkVaultBackupUsers). A
// retry uses the same secrets; the helper deliberately never rotates an
// existing user's password.
func (in *Installation) PrepareVaultBackupStore(ctx context.Context, root, writer, reader S3Key) (*VaultBackup, error) {
	return in.prepareVaultBackupStore(ctx, root, writer, reader, client.EnsureInternalBucket)
}

func (in *Installation) prepareVaultBackupStore(ctx context.Context, root, writer, reader S3Key, setup vaultBucketSetup) (*VaultBackup, error) {
	b, cfg, err := in.vaultStoreAdmin(root, writer, reader)
	if err != nil || setup == nil {
		return nil, ErrVaultBackup
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for _, k := range []S3Key{writer, reader} {
		if err := setup(ctx, cfg, vaultBucket(in.ID), k.AccessKey, k.SecretKey, vaultStorePolicy(in.ID, k.AccessKey == writer.AccessKey)); err != nil {
			// For the portal's log. The store's own words must not bring a key there.
			cause := strings.NewReplacer(root.SecretKey, "***", k.SecretKey, "***").Replace(err.Error())
			return nil, fmt.Errorf("%w: %s", ErrVaultBackup, cause)
		}
	}
	return b, nil
}

var ErrVaultRetention = errors.New("vault: snapshot expiry unavailable")

// vaultCapture is a reserved upload key, or the exact version that came of it.
// Verified is set when a later copy replaces it as the last good one. One that
// never became the last good copy failed its readback: no restore can use it.
type vaultCapture struct {
	VaultSnapshot
	Verified bool `json:",omitempty"`
}

func (r *vaultJobRecord) recordVaultCapture(m VaultSnapshot) error {
	if m.Version == "" {
		if len(r.Captures) >= 256 {
			return ErrVaultRetention
		}
		r.Captures = append(r.Captures, vaultCapture{VaultSnapshot: m})
		return nil
	}
	if n := len(r.Captures); n > 0 && r.Captures[n-1].Object == m.Object && r.Captures[n-1].Version == "" &&
		m.ClusterID == r.ClusterID && vaultManifestMatches(r.ID, r.SealID, m, vaultMaxSnapshot) {
		r.Captures[n-1].VaultSnapshot = m
		return nil
	}
	return ErrVaultJobsState
}

// keepVerifiedCapture gives a replaced last good copy the whole window. One
// from an installation that predates retention has no record yet.
func (r *vaultJobRecord) keepVerifiedCapture(m VaultSnapshot) {
	i := slices.IndexFunc(r.Captures, func(c vaultCapture) bool { return c.Object == m.Object && c.Version == m.Version })
	if i < 0 {
		i, r.Captures = len(r.Captures), append(r.Captures, vaultCapture{VaultSnapshot: m})
	}
	r.Captures[i].Verified = true
}

// Only recorded versions and versions under an interrupted transfer's exact
// reserved key are eligible. Unverified versions go after the attempt times
// out: kept for the whole window, failures would fill the records and budget.
func (r *vaultJobRecord) captureExpired(m vaultCapture, now time.Time) bool {
	if r.closed() || r.RetentionDays < 1 || r.RetentionDays > 7 || m.InstallationID != r.ID || m.ClusterID != r.ClusterID || m.SealID != r.SealID ||
		m.TakenAt.IsZero() || m.Object == r.LastGood.Object || !vaultSnapshotKeyMatches(m.VaultSnapshot, r.SealID) {
		return false
	}
	age := now.Sub(m.TakenAt)
	switch {
	case m.Version == "":
		return age >= vaultAttemptTimeout && m.Size == 0 && m.SHA256 == ""
	case !vaultManifestMatches(r.ID, r.SealID, m.VaultSnapshot, vaultMaxSnapshot):
		return false
	case !m.Verified:
		return age >= vaultAttemptTimeout
	}
	return r.verifiedSnapshot() && age >= time.Duration(r.RetentionDays)*24*time.Hour
}

func (j *VaultJobs) expireVaultCaptures(ctx context.Context, in *Installation, r *vaultJobRecord, b *VaultBackup) error {
	now := time.Now().UTC()
	if !slices.ContainsFunc(r.Captures, func(m vaultCapture) bool { return r.captureExpired(m, now) }) {
		return nil
	}
	// Lifecycle authority stays with the provisioner. Neither the writer
	// nor the reader can delete any version, even in the snapshot prefix.
	sec, err := j.Store.Secrets(ctx, in.ID)
	if err != nil || sec == nil || sec.StoreRoots == nil || sec.StoreRoots.Internal == nil {
		return ErrVaultRetention
	}
	root := sec.StoreRoots.Internal
	if root.AccessKey == "" || root.SecretKey == "" {
		return ErrVaultRetention
	}
	opts := b.writer.Options()
	opts.Credentials = credentials.NewStaticCredentialsProvider(root.AccessKey, root.SecretKey, "")
	store := s3.New(opts)
	bucket := vaultBucket(r.ID)
	ownsAttempt := func() bool {
		current, err := j.Store.vaultJob(ctx, in.ID)
		return err == nil && current.matchesSite(in) && !current.closed() && current.Attempting && current.LastAttempt.Equal(r.LastAttempt) &&
			current.LastGood == r.LastGood && j.anchored(ctx, current)
	}
	// Only the store requests are timed. A slow store delays expiry; it must
	// not end a check or save of the record, which would end the snapshot too.
	storeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var lag error
	checkedGood := false
	// Bound each pass even when many transfers were abandoned. Retry a lost
	// expiry checkpoint against the same version, never an unversioned key.
	for i, n := 0, 0; i < len(r.Captures) && n < 8; {
		m := r.Captures[i]
		// Older verified copies may be the best ones when the last good one is
		// gone. The rest still goes, or it could block the capture that
		// repairs this.
		if !r.captureExpired(m, now) || m.Verified && lag != nil {
			i++
			continue
		}
		if m.Verified && !checkedGood {
			good := r.LastGood
			h, err := b.reader.HeadObject(storeCtx, &s3.HeadObjectInput{Bucket: &bucket, Key: &good.Object, VersionId: &good.Version})
			if err != nil || aws.ToString(h.VersionId) != good.Version || aws.ToInt64(h.ContentLength) != good.Size {
				lag = ErrVaultRetention
				continue
			}
			checkedGood = true
		}
		n++
		if m.Version != "" {
			if !ownsAttempt() {
				return ErrVaultJobsState
			}
			if _, err := store.DeleteObject(storeCtx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &m.Object, VersionId: &m.Version}); err != nil {
				return ErrVaultRetention
			}
		} else if err := expireVaultOrphans(storeCtx, store, bucket, m.Object, ownsAttempt); err != nil {
			return err
		}
		r.Captures = slices.Delete(r.Captures, i, i+1)
		if err := j.Store.saveVaultJob(ctx, r); err != nil {
			return err
		}
	}
	return lag
}

func expireVaultOrphans(ctx context.Context, store *s3.Client, bucket, key string, ownsAttempt func() bool) error {
	out, err := store.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: &bucket, Prefix: &key, MaxUploads: aws.Int32(4)})
	if err != nil || len(out.Uploads) > 4 {
		return ErrVaultRetention
	}
	for _, u := range out.Uploads {
		if aws.ToString(u.Key) != key {
			continue
		}
		if id := aws.ToString(u.UploadId); len(id) == 0 || len(id) > 1024 {
			return ErrVaultRetention
		}
		if !ownsAttempt() {
			return ErrVaultJobsState
		}
		var missing *types.NoSuchUpload
		if _, err := store.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: &bucket, Key: &key, UploadId: u.UploadId}); err != nil && !errors.As(err, &missing) {
			return ErrVaultRetention
		}
	}
	if aws.ToBool(out.IsTruncated) {
		return ErrVaultRetention
	}
	// Completion can reach the store before its version reaches the record.
	// The attempt reserved this random key before upload, not any longer key.
	versions, err := store.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: &bucket, Prefix: &key, MaxKeys: aws.Int32(4)})
	if err != nil || aws.ToBool(versions.IsTruncated) || len(versions.Versions)+len(versions.DeleteMarkers) > 4 {
		return ErrVaultRetention
	}
	for _, v := range versions.Versions {
		if aws.ToString(v.Key) != key {
			continue
		}
		if id := aws.ToString(v.VersionId); id == "" || id == "null" || len(id) > 1024 {
			return ErrVaultRetention
		}
		if !ownsAttempt() {
			return ErrVaultJobsState
		}
		if _, err := store.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &key, VersionId: v.VersionId}); err != nil {
			return ErrVaultRetention
		}
	}
	return nil
}
