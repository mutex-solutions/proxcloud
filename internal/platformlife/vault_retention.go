package platformlife

import (
	"context"
	"fmt"
	"net/http"
	"time"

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

// PrepareVaultBackupStore is a provisioning-only operation. Use the existing
// managed RustFS helper for the versioned bucket and scoped principals, then
// discard admin authority. Data operations cannot change users or lifecycle.
// Caller must verify ownership before provisioning. A retry uses the same
// secrets; the helper deliberately never rotates an existing user's password.
func (in *Installation) PrepareVaultBackupStore(ctx context.Context, root, writer, reader S3Key) (*VaultBackup, error) {
	return in.prepareVaultBackupStore(ctx, root, writer, reader, client.EnsureInternalBucket)
}

func (in *Installation) prepareVaultBackupStore(ctx context.Context, root, writer, reader S3Key, setup vaultBucketSetup) (*VaultBackup, error) {
	b, err := in.VaultBackupStore(writer, reader)
	if err != nil || root.AccessKey == "" || root.SecretKey == "" || root.AccessKey == writer.AccessKey || root.AccessKey == reader.AccessKey || root.SecretKey == writer.SecretKey || root.SecretKey == reader.SecretKey || setup == nil {
		return nil, ErrVaultBackup
	}
	url := fmt.Sprintf("https://%s:%d", in.Spec.ObjectStore.Host, storeAdminInternalPort)
	// Reuse only the pinned HTTP transport, not the SDK's data credentials.
	transport, ok := b.writer.Options().HTTPClient.(*http.Client)
	if !ok || transport == nil {
		return nil, ErrVaultBackup
	}
	cfg := client.ObjectStoreConfig{S3Endpoint: url, AdminURL: url, Region: storeRegion, AdminAccessKey: root.AccessKey, AdminSecretKey: root.SecretKey, CABundle: in.storeTrustBundle(), InternalHTTP: transport}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for _, k := range []S3Key{writer, reader} {
		if err := setup(ctx, cfg, vaultBucket(in.ID), k.AccessKey, k.SecretKey, vaultStorePolicy(in.ID, k.AccessKey == writer.AccessKey)); err != nil {
			return nil, ErrVaultBackup
		}
	}
	return b, nil
}
