package client

// objectstore_rustfs.go = the RustFS backend (provider:"rustfs"), the tenant S3 product on Standard-tier sites.
// Objects, versioning, lifecycle, CORS, tags and bucket policies are plain S3, so it embeds cephBackend's data
// plane. What differs, because RustFS has no bucket owner and no per-user quota:
//   - Ownership = the bucket's ARN in the project's canned IAM policy. Buckets are created with the root key;
//     tenants cannot create or delete them directly (explicit Deny), so the policy stays the truth.
//   - Project quota = the sum of the bucket quotas, enforced here. RustFS quota is HARD but fail-open, so it
//     is not a billing guarantee.
//   - Usage comes from the scanner (datausageinfo): delayed, and sometimes unavailable. Unknown usage is
//     flagged, never written as 0 (see providers.BucketProvider.MergeCached).
//   - Extra keys are plain IAM users with no identity policy, granted through bucket policies. Lab check
//     RUSTFS-POLICY-1 on 1.0.4: a bucket-policy principal matches the BARE user name only; the ARN form that
//     RGW wants is accepted and silently matches nothing.
//
// Admin API: /rustfs/admin/v3, SigV4 service "s3", plain JSON bodies. madmin-go is AGPL: do not link it.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// rustfsPolicyMu serialises read-modify-write of canned policies.
// A bucket create can edit other projects' policies. The inner lock is per admin endpoint, not per user.
var rustfsPolicyMu sync.Mutex

const rustfsAdminPath = "/rustfs/admin/v3"

type rustfsBackend struct {
	*cephBackend
	adminS3 *s3.Client // root-keyed: bucket create/delete and teardown
}

func (r *rustfsBackend) lockPolicy(ctx context.Context) (context.Context, func(), error) {
	rustfsPolicyMu.Lock()
	if r.policyLock == nil { // standalone clients
		return ctx, rustfsPolicyMu.Unlock, nil
	}
	work, release, err := r.policyLock(ctx, "rustfs-policy:"+r.adminURL)
	if err != nil {
		rustfsPolicyMu.Unlock()
		return nil, nil, err
	}
	return work, func() { release(); rustfsPolicyMu.Unlock() }, nil
}

func rustfsBase(cfg ObjectStoreConfig) string {
	if base := strings.TrimRight(cfg.AdminURL, "/"); base != "" {
		return base
	}
	return strings.TrimRight(cfg.S3Endpoint, "/")
}

// NewRustFS builds a *client.Client on RustFS. AdminURL is the private endpoint the API reaches the admin paths
// on (the public proxy blocks them); it defaults to S3Endpoint. Empty project keys = admin-only client.
func NewRustFS(_ context.Context, cfg ObjectStoreConfig) (*Client, error) {
	base := rustfsBase(cfg)
	if base == "" {
		return nil, fmt.Errorf("cloud: rustfs requires s3Endpoint or adminApiUrl")
	}
	cfg.AdminURL = base + rustfsAdminPath
	b, err := newCephBackend(cfg)
	if err != nil {
		return nil, err
	}
	b.bareUserGrants, b.ignoresACL = true, true
	return &Client{objectBackend: &rustfsBackend{
		cephBackend: b,
		adminS3: s3.New(s3.Options{
			Region:                     b.region,
			Credentials:                credentials.NewStaticCredentialsProvider(cfg.AdminAccessKey, cfg.AdminSecretKey, ""),
			BaseEndpoint:               awsv2.String(base),
			UsePathStyle:               true,
			RequestChecksumCalculation: awsv2.RequestChecksumCalculationWhenRequired,
			ResponseChecksumValidation: awsv2.ResponseChecksumValidationWhenRequired,
			HTTPClient:                 b.http,
		}),
	}}, nil
}

// EnsureInternalBucket prepares one bucket and one limited user on a RustFS store: it creates the bucket when it is
// missing, turns its versioning on, creates the user with the given secret when the user does not exist yet (an
// existing user keeps its secret, so a re-run never rotates it), and puts and attaches the user's canned policy.
// Every step is idempotent and every error is returned. cfg names the admin endpoint (S3Endpoint and AdminURL the same
// URL when only the admin API is reached) with the store's root key.
func EnsureInternalBucket(ctx context.Context, cfg ObjectStoreConfig, bucket, user, secret string, policy map[string]any) error {
	if !adminValueRe.MatchString(bucket) || !adminValueRe.MatchString(user) || secret == "" || policy == nil {
		return errors.New("rustfs: invalid bucket bootstrap request")
	}
	r, err := internalAdmin(ctx, &cfg)
	if err != nil {
		return err
	}
	if err := r.ensureBucketVersioned(ctx, bucket); err != nil {
		return err
	}
	exists, err := r.userExists(ctx, user)
	if err != nil {
		return err
	}
	if !exists {
		if err := r.adminJSON(ctx, "PUT", "/add-user", urlValues("accessKey", user), map[string]string{"secretKey": secret, "status": "enabled"}, nil); err != nil {
			return fmt.Errorf("rustfs: add user %s: %w", user, err)
		}
	}
	return r.putUserPolicy(ctx, user, policy)
}

// InternalUserExists says whether the store has this user already. EnsureInternalBucket would keep that user's secret.
func InternalUserExists(ctx context.Context, cfg ObjectStoreConfig, user string) (bool, error) {
	if !adminValueRe.MatchString(user) {
		return false, errors.New("rustfs: invalid user name")
	}
	r, err := internalAdmin(ctx, &cfg)
	if err != nil {
		return false, err
	}
	return r.userExists(ctx, user)
}

func (r *rustfsBackend) userExists(ctx context.Context, user string) (bool, error) {
	var existing map[string]any
	err := r.adminDo(ctx, "GET", "/user-info", urlValues("accessKey", user), nil, &existing)
	if isAdminNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("rustfs: read user %s: %w", user, err)
	}
	return true, nil
}

// BackupProjectUser is the per-project limited IAM user of the internal backup bucket. Each project has its own
// user and secret; no shared backup user exists.
func BackupProjectUser(projectID string) string { return "cnpg-backup-" + projectID }

// BackupProjectBucket is the one bucket a project's database backups live in on the internal store: the configured
// base bucket name with the project id appended ("cnpg-backups-<projectID>"). One bucket per project, so the
// project's limited user needs no prefix condition on ListBucket: RustFS 1.0.7 authorizes HeadBucket as
// s3:ListBucket with the request's query values, a HeadBucket carries no prefix, and a prefix-conditioned
// ListBucket Allow therefore refused every backup (barman calls HeadBucket first). The configured
// config.database.backup.bucket stays the base name.
func BackupProjectBucket(baseBucket, projectID string) string { return baseBucket + "-" + projectID }

// bucketNameRE is the S3 bucket name shape (3 to 63 lower-case letters, digits, dots and hyphens, starting and
// ending with a letter or digit); ValidBucketName adds the no-adjacent-dots and not-an-IP rules.
var bucketNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// ValidBucketName reports whether name is a valid S3 bucket name.
func ValidBucketName(name string) bool {
	if _, err := netip.ParseAddr(name); err == nil {
		return false
	}
	return bucketNameRE.MatchString(name) && !strings.Contains(name, "..")
}

// reservedBucketNameRE holds the first path components the services gateway refuses on the S3 endpoint (the
// "reserved" ACLs of deploy/charts/proxcloud-services-gateway/templates/haproxy.cfg.tpl). A bucket with such a name
// can be created through the admin port and then answers 403 to every S3 call.
var reservedBucketNameRE = regexp.MustCompile(`^(rustfs|minio|admin|console|api|ui|browser|static|assets|index[.]html|favicon[.]ico|` +
	`metrics|prometheus|health|healthz|livez|readyz|debug|login|oauth|sts|swagger|openapi[.]json)$`)

// ErrBucketNameReserved is returned when the store's gateway keeps the bucket name for itself.
var ErrBucketNameReserved = errors.New("cloud: bucket name is reserved")

// BackupProjectPolicyDeny lists the bucket-level actions the per-project backup user may never take, on any bucket:
// the limited user of a database pod must not create or delete buckets, and must not rewrite bucket policy,
// versioning, Object Lock, ACL or lifecycle (RustFS accepts s3:PutBucketLifecycle; s3:PutLifecycleConfiguration
// is not in its action list and would make the admin API refuse the policy).
var BackupProjectPolicyDeny = []any{
	"s3:CreateBucket", "s3:DeleteBucket", "s3:ForceDeleteBucket",
	"s3:PutBucketPolicy", "s3:DeleteBucketPolicy", "s3:PutBucketVersioning", "s3:PutBucketObjectLockConfiguration",
	"s3:PutBucketAcl", "s3:PutBucketLifecycle", "s3:PutBucketCors", "s3:DeleteBucketCors", "s3:PutBucketEncryption",
	"s3:PutBucketTagging", "s3:PutBucketLogging", "s3:PutBucketNotification", "s3:PutBucketPublicAccessBlock",
	"s3:DeleteBucketPublicAccessBlock", "s3:PutReplicationConfiguration",
}

// BackupProjectPolicyBucket lists the own-bucket actions the engines' backup tools need with a bucket ARN, no
// condition: ListBucket (V1 and V2 listings; RustFS 1.0.7 also authorizes HeadBucket as ListBucket: barman-cloud,
// xbcloud and the Percona operator call it first), GetBucketLocation, ListBucketMultipartUploads and
// ListBucketVersions (backup-delete on the versioned bucket).
var BackupProjectPolicyBucket = []any{
	"s3:ListBucket", "s3:GetBucketLocation", "s3:ListBucketMultipartUploads", "s3:ListBucketVersions",
}

// BackupProjectPolicyObject lists the own-bucket object actions barman-cloud (backup, wal-archive, backup-delete,
// restore, wal-restore), mariadb-operator (backup, restore) and xbcloud call: put (single and multipart), read, delete
// and the versioned forms.
var BackupProjectPolicyObject = []any{
	"s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts",
	"s3:GetObjectAttributes", "s3:GetObjectVersion", "s3:DeleteObjectVersion", "s3:GetObjectVersionAttributes",
}

// ProjectBackupPolicy is the canned policy of one project's backup user: what the backup tools need on the project's
// OWN bucket (BackupProjectBucket(baseBucket, projectID)) and nothing on any other bucket, plus explicit Deny of
// bucket create/delete and bucket-configuration writes everywhere. No condition on ListBucket: HeadBucket has no
// prefix to match.
func ProjectBackupPolicy(baseBucket, projectID string) map[string]any {
	arn := s3ARNPrefix + BackupProjectBucket(baseBucket, projectID)
	return map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{
			map[string]any{"Effect": "Deny", "Action": BackupProjectPolicyDeny, "Resource": []any{"arn:aws:s3:::*"}},
			map[string]any{"Effect": "Allow", "Action": BackupProjectPolicyBucket, "Resource": []any{arn}},
			map[string]any{"Effect": "Allow", "Action": BackupProjectPolicyObject, "Resource": []any{arn + "/*"}},
		},
	}
}

// EnsureProjectBackupUser creates or re-asserts one project's limited backup user on the internal store: the
// project's own bucket (BackupProjectBucket(bucket, projectID)) is created when missing (versioning on), the user
// exists with this secret (add-user sets or replaces the secret under the same access key), and its canned policy
// allows only that bucket. baseBucket is the configured bucket name (config.database.backup.bucket). A database waits for
// this, so the rule that ends old versions comes later, from a maintenance job (dbaas.ExpireOldBackups).
func EnsureProjectBackupUser(ctx context.Context, cfg ObjectStoreConfig, baseBucket, projectID, secret string) error {
	user := BackupProjectUser(projectID)
	bucket := BackupProjectBucket(baseBucket, projectID)
	if !adminValueRe.MatchString(baseBucket) || !adminValueRe.MatchString(projectID) || projectID == "" || !adminValueRe.MatchString(user) || secret == "" || !ValidBucketName(bucket) {
		return errors.New("rustfs: invalid project backup user request")
	}
	r, err := internalAdmin(ctx, &cfg)
	if err != nil {
		return err
	}
	if err := r.ensureBucketVersioned(ctx, bucket); err != nil {
		return err
	}
	if err := r.adminJSON(ctx, "PUT", "/add-user", urlValues("accessKey", user), map[string]string{"secretKey": secret, "status": "enabled"}, nil); err != nil {
		return fmt.Errorf("rustfs: set user %s: %w", user, err)
	}
	return r.putUserPolicy(ctx, user, ProjectBackupPolicy(baseBucket, projectID))
}

// SharedBackupUser is a project's limited user on a store where one bucket holds the backups of every project. The
// provider is part of the name: two providers on one store would replace each other's secret and policy.
func SharedBackupUser(projectID, serviceID string) string {
	return BackupProjectUser(projectID) + "-" + serviceID
}

// SharedBackupPolicy is the canned policy of a SharedBackupUser. Each path is "<bucket>/<folder of one database>", and
// what the backup tools need is allowed below these alone. Nothing here allows a change of an object's retention, or a
// delete in spite of it. The one statement without a folder is ListBucket for a request that names no prefix: RustFS
// takes a HeadBucket for that, and barman-cloud sends one before everything else. A listing without a prefix is the same
// request to it, so the names of other files in the bucket can be read, not the files.
func SharedBackupPolicy(paths []string) map[string]any {
	folders := map[string][]string{}
	for _, path := range slices.Sorted(slices.Values(paths)) {
		bucket, folder, _ := strings.Cut(path, "/")
		folders[bucket] = append(folders[bucket], folder+"*") // also <id>-binlog/; the ids have one length
	}
	statements := []any{map[string]any{"Effect": "Deny", "Action": BackupProjectPolicyDeny, "Resource": []any{s3ARNPrefix + "*"}}}
	for _, bucket := range slices.Sorted(maps.Keys(folders)) {
		arn := s3ARNPrefix + bucket
		var prefixes, objects []any
		for _, folder := range folders[bucket] {
			prefixes, objects = append(prefixes, folder), append(objects, arn+"/"+folder)
		}
		statements = append(statements,
			map[string]any{"Effect": "Allow", "Action": []any{"s3:GetBucketLocation"}, "Resource": []any{arn}},
			map[string]any{"Effect": "Allow", "Action": []any{"s3:ListBucket"}, "Resource": []any{arn},
				"Condition": map[string]any{"Null": map[string]any{"s3:prefix": "true"}}},
			map[string]any{"Effect": "Allow", "Action": []any{"s3:ListBucket", "s3:ListBucketMultipartUploads", "s3:ListBucketVersions"}, "Resource": []any{arn},
				"Condition": map[string]any{"StringLike": map[string]any{"s3:prefix": prefixes}}},
			map[string]any{"Effect": "Allow", "Action": BackupProjectPolicyObject, "Resource": objects})
	}
	return map[string]any{"Version": "2012-10-17", "Statement": statements}
}

// EnsureSharedBackupUser creates or re-asserts a SharedBackupUser with this secret and the policy of these paths. The
// bucket is the operator's and is left alone.
func EnsureSharedBackupUser(ctx context.Context, cfg ObjectStoreConfig, user, secret string, paths []string) error {
	valid := user != "" && adminValueRe.MatchString(user) && secret != "" && len(paths) > 0
	for _, path := range paths {
		bucket, folder, _ := strings.Cut(path, "/")
		valid = valid && ValidBucketName(bucket) && folder != "" && !strings.ContainsAny(folder, "*?$") // patterns in a policy
	}
	if !valid {
		return errors.New("rustfs: invalid shared backup user request")
	}
	r, err := internalAdmin(ctx, &cfg)
	if err != nil {
		return err
	}
	if err := r.adminJSON(ctx, "PUT", "/add-user", urlValues("accessKey", user), map[string]string{"secretKey": secret, "status": "enabled"}, nil); err != nil {
		return fmt.Errorf("rustfs: set user %s: %w", user, err)
	}
	return r.putUserPolicy(ctx, user, SharedBackupPolicy(paths))
}

// ListProjectBackupFiles lists the object names under prefix in a project's backup bucket on the internal store, with
// the store's root key. A bucket that is not there is an error: a database that backs up into it had it made first.
func ListProjectBackupFiles(ctx context.Context, cfg ObjectStoreConfig, baseBucket, projectID, prefix string) ([]string, error) {
	bucket := BackupProjectBucket(baseBucket, projectID)
	if projectID == "" || prefix == "" || !ValidBucketName(bucket) {
		return nil, errors.New("rustfs: invalid backup listing request")
	}
	r, err := internalAdmin(ctx, &cfg)
	if err != nil {
		return nil, err
	}
	var names []string
	pages := s3.NewListObjectsV2Paginator(r.adminS3, &s3.ListObjectsV2Input{Bucket: &bucket, Prefix: &prefix})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("rustfs: list %s in %s: %w", prefix, bucket, err)
		}
		for _, o := range page.Contents {
			names = append(names, awsv2.ToString(o.Key))
		}
	}
	return names, nil
}

// RemoveBackupUser removes a project's limited backup user (BackupProjectUser, SharedBackupUser) and its canned policy
// from the store (project teardown, after every database of the project is gone). The backup data remains, and so does the
// bucket. Already-absent user or policy is not an error.
func RemoveBackupUser(ctx context.Context, cfg ObjectStoreConfig, user string) error {
	if user == "" || !adminValueRe.MatchString(user) {
		return errors.New("rustfs: invalid project backup user request")
	}
	r, err := internalAdmin(ctx, &cfg)
	if err != nil {
		return err
	}
	if err := r.adminDo(ctx, "DELETE", "/remove-user", urlValues("accessKey", user), nil, nil); err != nil && !isAdminNotFound(err) {
		return fmt.Errorf("rustfs: remove user %s: %w", user, err)
	}
	if err := r.adminDo(ctx, "DELETE", "/remove-canned-policy", urlValues("name", user), nil, nil); err != nil && !isAdminNotFound(err) {
		return fmt.Errorf("rustfs: remove policy %s: %w", user, err)
	}
	return nil
}

// StoredObject is one object of a listing.
type StoredObject struct {
	Key      string
	Size     int64
	Modified time.Time
}

// ErrStoreRefused says that the store answered a listing and refused it (4xx), as with a key that was revoked.
var ErrStoreRefused = errors.New("the store refused")

// ListFolder lists the objects under prefix with the ProjectAccessKey of cfg, on any S3 store. A bucket that does not
// exist holds none.
func ListFolder(ctx context.Context, cfg ObjectStoreConfig, pathStyle bool, bucket, prefix string) ([]StoredObject, error) {
	b, err := newCephBackend(cfg)
	if err != nil {
		return nil, err
	}
	if err := b.needS3(); err != nil {
		return nil, err
	}
	if cfg.CABundle != "" { // a transport of its own, made for this call; without one it is the process's, which others use
		defer b.http.CloseIdleConnections()
	}
	pages := s3.NewListObjectsV2Paginator(b.s3, &s3.ListObjectsV2Input{Bucket: &bucket, Prefix: &prefix})
	var out []StoredObject
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, func(o *s3.Options) { o.UsePathStyle = pathStyle })
		if notFound(err, "NoSuchBucket") {
			return nil, nil
		}
		if err != nil {
			var answer *smithyhttp.ResponseError
			if errors.As(err, &answer) && answer.HTTPStatusCode()/100 == 4 {
				err = fmt.Errorf("%w: %w", ErrStoreRefused, err)
			}
			return nil, fmt.Errorf("s3: list %s/%s: %w", bucket, prefix, err)
		}
		for _, o := range page.Contents {
			out = append(out, StoredObject{Key: awsv2.ToString(o.Key), Size: awsv2.ToInt64(o.Size), Modified: awsv2.ToTime(o.LastModified)})
		}
	}
	return out, nil
}

func internalAdmin(ctx context.Context, cfg *ObjectStoreConfig) (*rustfsBackend, error) {
	if cfg.S3Endpoint == "" {
		cfg.S3Endpoint = cfg.AdminURL
	}
	cc, err := NewRustFS(ctx, *cfg)
	if err != nil {
		return nil, err
	}
	return cc.objectBackend.(*rustfsBackend), nil
}

// ensureBucketVersioned makes the bucket and turns versioning on. Whoever lets a tool delete files in it says how long
// their old versions stay, or they stay for good (ExpireBackups).
func (r *rustfsBackend) ensureBucketVersioned(ctx context.Context, bucket string) error {
	if _, err := r.adminS3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &bucket}); err != nil {
		if !notFound(err, "NotFound", "NoSuchBucket", "StatusCode: 404") {
			return fmt.Errorf("rustfs: check bucket %s: %w", bucket, err)
		}
		if _, err := r.adminS3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
			return fmt.Errorf("rustfs: create bucket %s: %w", bucket, err)
		}
	}
	if _, err := r.adminS3.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: &bucket,
		VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}}); err != nil {
		return fmt.Errorf("rustfs: enable versioning on %s: %w", bucket, err)
	}
	return nil
}

func (r *rustfsBackend) putUserPolicy(ctx context.Context, user string, policy map[string]any) error {
	if err := r.adminJSON(ctx, "PUT", "/add-canned-policy", urlValues("name", user), policy, nil); err != nil {
		return fmt.Errorf("rustfs: put policy %s: %w", user, err)
	}
	if err := r.adminDo(ctx, "PUT", "/set-user-or-group-policy", urlValues("policyName", user, "userOrGroup", user, "isGroup", "false"), nil, nil); err != nil {
		return fmt.Errorf("rustfs: attach policy %s: %w", user, err)
	}
	return nil
}

// principalUserNames names users the way RustFS matches them (RUSTFS-POLICY-1).
func principalUserNames(uids ...string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"AWS": uids})
	return b
}

// CheckRustFS proves a rustfs connection before it is stored: an S3 call on the tenants' endpoint, then an admin read on
// the private one. The admin URL may be blank, since it defaults to the S3 endpoint.
func CheckRustFS(ctx context.Context, cfg ObjectStoreConfig) error {
	urls := []string{cfg.S3Endpoint}
	if cfg.AdminURL != "" {
		urls = append(urls, cfg.AdminURL)
	}
	if err := checkObjectStoreFields(cfg, urls...); err != nil {
		return err
	}
	cfg.ProjectAccessKey, cfg.ProjectSecretKey = cfg.AdminAccessKey, cfg.AdminSecretKey // the S3 leg signs with the same key
	cc, err := NewRustFS(ctx, cfg)
	if err != nil {
		return err
	}
	r := cc.objectBackend.(*rustfsBackend)
	if _, err := r.s3.ListBuckets(ctx, &s3.ListBucketsInput{}); err != nil {
		return fmt.Errorf("S3 endpoint %s: %w", cfg.S3Endpoint, err)
	}
	var policies map[string]any
	// bucket= is required next to adminDo's format=json (see stripFromOtherPolicies).
	if err := r.adminDo(ctx, "GET", "/list-canned-policies", urlValues("bucket", ""), nil, &policies); err != nil {
		return fmt.Errorf("Admin API %s: %w", r.adminURL, err)
	}
	return nil
}

// Caps: website serving needs per-bucket DNS and is gated off; quota is bytes only.
func (r *rustfsBackend) Caps() ObjectCaps {
	return ObjectCaps{Backend: BackendRustFS, Website: false, QuotaObjects: false}
}

func newRustFSSecret() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// adminJSON is adminDo with a JSON-encoded body.
func (r *rustfsBackend) adminJSON(ctx context.Context, method, path string, q url.Values, doc, out any) error {
	var body []byte
	if doc != nil {
		var err error
		if body, err = json.Marshal(doc); err != nil {
			return err
		}
	}
	return r.adminDo(ctx, method, path, q, body, out)
}

// --- identity ---

// setUserSecret creates the user, or replaces its secret when it exists (the access key never changes).
func (r *rustfsBackend) setUserSecret(ctx context.Context, uid string) (string, error) {
	secret, err := newRustFSSecret()
	if err != nil {
		return "", err
	}
	if err := r.adminJSON(ctx, "PUT", "/add-user", urlValues("accessKey", uid), map[string]string{"secretKey": secret, "status": "enabled"}, nil); err != nil {
		return "", fmt.Errorf("rustfs: set user %s: %w", uid, err)
	}
	return secret, nil
}

// EnsureProjectUser provisions the project's IAM user and its canned policy. RustFS never returns a secret,
// so a re-provision of an existing user issues a new one; the caller stores what this returns.
func (r *rustfsBackend) EnsureProjectUser(ctx context.Context, _ string) (string, string, error) {
	ctx, release, err := r.lockPolicy(ctx)
	if err != nil {
		return "", "", err
	}
	defer release()
	secret, err := r.setUserSecret(ctx, r.uid)
	if err != nil {
		return "", "", err
	}
	names, creating, err := r.projectPolicy(ctx)
	if err != nil {
		return "", "", err
	}
	if err := r.putProjectPolicy(ctx, names, creating); err != nil {
		return "", "", err
	}
	return r.uid, secret, nil
}

// PurgeProjectUser removes the project's buckets (data included), its user and its policy.
func (r *rustfsBackend) PurgeProjectUser(ctx context.Context) error {
	return r.purgeSteps(ctx, r.purgeUserStep)
}

func (r *rustfsBackend) purgeUserStep(ctx context.Context) (done bool, err error) {
	names, creating, err := r.projectPolicy(ctx)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		if gone, err := r.forceDelete(ctx, name); !gone || err != nil {
			return false, err
		}
	}
	for _, name := range creating {
		if err := r.deleteUnfinishedBucket(ctx, name); err != nil {
			return false, fmt.Errorf("rustfs: bucket %s of an interrupted create: %w", name, err)
		}
	}
	if err := r.adminDo(ctx, "DELETE", "/remove-user", urlValues("accessKey", r.uid), nil, nil); err != nil && !isAdminNotFound(err) {
		return false, err
	}
	if err := r.adminDo(ctx, "DELETE", "/remove-canned-policy", urlValues("name", r.uid), nil, nil); err != nil && !isAdminNotFound(err) {
		return false, err
	}
	return true, nil // also on a store that an install has built since the project was attached: it knows neither
}

// CreateChildKey creates an IAM user with no identity policy: it reaches nothing until a bucket grants it.
func (r *rustfsBackend) CreateChildKey(ctx context.Context, uid, _ string) (string, string, error) {
	if err := r.assertOwnedUID(uid); err != nil {
		return "", "", err
	}
	secret, err := r.setUserSecret(ctx, uid)
	if err != nil {
		return "", "", err
	}
	return uid, secret, nil
}

func (r *rustfsBackend) DeleteChildKey(ctx context.Context, uid string) error {
	if err := r.assertOwnedUID(uid); err != nil {
		return err
	}
	err := r.adminDo(ctx, "DELETE", "/remove-user", urlValues("accessKey", uid), nil, nil)
	if isAdminNotFound(err) {
		return nil
	}
	return err
}

// RotateKey issues a new secret under the same access key (RGW issues a new pair). The old secret stops
// working at once; grants and policies are untouched. RustFS never gives a secret back, so a cut between its change and
// save is ErrKeyUnsure: only another rotation helps.
// ponytail: after an API that was killed in between, the customer learns it from the next refusal of the stored key. A
// pending secret on the row, set again later, would close that.
func (r *rustfsBackend) RotateKey(ctx context.Context, uid string, save func(access, secret string) error) (string, string, error) {
	if uid != r.uid {
		if err := r.assertOwnedUID(uid); err != nil {
			return "", "", err
		}
	}
	secret, err := r.setUserSecret(ctx, uid)
	if err != nil {
		var refused *adminError
		if errors.As(err, &refused) && refused.Status < http.StatusInternalServerError {
			return "", "", err // the store took nothing
		}
		return "", "", fmt.Errorf("%w: %w", ErrKeyUnsure, err)
	}
	if err := save(uid, secret); err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrKeyUnsure, err)
	}
	return uid, secret, nil
}

// --- ownership: the project's canned policy ---

const s3ARNPrefix = "arn:aws:s3:::"

const creatingSid = sidPrefix + "CreatingBuckets"

type rustfsPolicyStmt struct {
	Sid      string   `json:"Sid,omitempty"`
	Effect   string   `json:"Effect"`
	Action   []string `json:"Action"`
	Resource []string `json:"Resource"`
}

// policyBuckets returns the bucket names a canned policy grants (the Allow statement's bare-bucket ARNs).
func policyBuckets(stmts []rustfsPolicyStmt) []string {
	return policyNames(stmts, "Allow")
}

// Only the store administrator writes canned policies. A bucket-specific
// Deny reserves an absent name during creation without granting access or
// making it a target for project teardown. Preserve it on other policy edits.
func policyNames(stmts []rustfsPolicyStmt, effect string) []string {
	out := []string{}
	for _, st := range stmts {
		if st.Effect != effect || len(st.Action) != 1 || st.Action[0] != "s3:*" {
			continue
		}
		if effect == "Deny" && st.Sid != creatingSid {
			continue
		}
		for _, res := range st.Resource {
			if name, ok := strings.CutPrefix(res, s3ARNPrefix); ok && !strings.ContainsAny(name, "/*?") {
				out = append(out, name)
			}
		}
	}
	return out
}

// projectPolicyDoc is the project user's identity policy: full S3 on its own buckets, and no bucket
// create/delete anywhere. That Deny is the ownership guard: a tenant who could delete a bucket directly would
// leave its ARN behind, and the ARN would grant access to whoever gets the name next.
func projectPolicyDoc(names []string, creating ...string) map[string]any {
	stmts := []rustfsPolicyStmt{{
		Effect: "Deny", Action: []string{"s3:CreateBucket", "s3:DeleteBucket"}, Resource: []string{s3ARNPrefix + "*"},
	}}
	add := func(effect, sid string, names []string) {
		if len(names) == 0 {
			return
		}
		res := make([]string, 0, 2*len(names))
		for _, n := range names {
			res = append(res, s3ARNPrefix+n, s3ARNPrefix+n+"/*")
		}
		stmts = append(stmts, rustfsPolicyStmt{Effect: effect, Sid: sid, Action: []string{"s3:*"}, Resource: res})
	}
	add("Allow", "", names)
	add("Deny", creatingSid, creating)
	return map[string]any{"Version": "2012-10-17", "Statement": stmts}
}

func (r *rustfsBackend) putProjectPolicy(ctx context.Context, names, creating []string) error {
	if err := r.adminJSON(ctx, "PUT", "/add-canned-policy", urlValues("name", r.uid), projectPolicyDoc(names, creating...), nil); err != nil {
		return fmt.Errorf("rustfs: put policy %s: %w", r.uid, err)
	}
	q := urlValues("policyName", r.uid, "userOrGroup", r.uid, "isGroup", "false")
	if err := r.adminDo(ctx, "PUT", "/set-user-or-group-policy", q, nil, nil); err != nil {
		if storeUserMissing(err) {
			return fmt.Errorf("%w: %s", ErrStoreUserMissing, r.uid)
		}
		return fmt.Errorf("rustfs: attach policy %s: %w", r.uid, err)
	}
	return nil
}

// storeUserMissing reports whether RustFS refused the policy attach because the project's IAM user is not there:
// 400 with InvalidArgument "user not found" (plain, JSON or XML; RustFS answers XML even with format=json). A bare
// 404, another InvalidArgument or another status is not that.
func storeUserMissing(err error) bool {
	var ae *adminError
	if !errors.As(err, &ae) || ae.Path != "/set-user-or-group-policy" || ae.Status != http.StatusBadRequest {
		return false
	}
	if ae.Body == "InvalidArgument user not found" {
		return true
	}
	var reply struct{ Code, Message string }
	if xml.Unmarshal([]byte(ae.Body), &reply) != nil && json.Unmarshal([]byte(ae.Body), &reply) != nil {
		return false
	}
	return reply.Code == "InvalidArgument" && reply.Message == "user not found"
}

// projectBuckets returns the buckets this project owns. An error is an error, never "none": sync would
// otherwise archive every bucket row of the project on one transient failure.
func (r *rustfsBackend) projectBuckets(ctx context.Context) ([]string, error) {
	names, _, err := r.projectPolicy(ctx)
	return names, err
}

func (r *rustfsBackend) projectPolicy(ctx context.Context) (names, creating []string, err error) {
	var info struct {
		Policy struct {
			Statement []rustfsPolicyStmt `json:"Statement"`
		} `json:"policy"`
	}
	err = r.adminDo(ctx, "GET", "/info-canned-policy", urlValues("name", r.uid), nil, &info)
	if isAdminNotFound(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("rustfs: read policy %s: %w", r.uid, err)
	}
	// A project without buckets still has the Deny statement (projectPolicyDoc).
	if info.Policy.Statement == nil {
		return nil, nil, fmt.Errorf("rustfs: read policy %s: the answer holds no policy", r.uid)
	}
	return policyBuckets(info.Policy.Statement), policyNames(info.Policy.Statement, "Deny"), nil
}

// assertOwnedBucket is the guard for every root-keyed call by name.
func (r *rustfsBackend) assertOwnedBucket(ctx context.Context, bucket string) error {
	names, err := r.projectBuckets(ctx)
	if err != nil {
		return err
	}
	for _, n := range names {
		if n == bucket {
			return nil
		}
	}
	return fmt.Errorf("%w: %q", ErrBucketNotOwned, bucket)
}

// stripFromOtherPolicies drops an absent bucket from other project policies before creation. Only the root key
// deletes buckets, but a custom bucket policy can hand s3:DeleteBucket to a child key, which leaves the old
// owner's ARN behind: without this the old owner could reach the bucket of whoever takes the name next.
func (r *rustfsBackend) stripFromOtherPolicies(ctx context.Context, bucket string, exists bool) error {
	all := map[string]struct {
		Version   string             `json:"Version"`
		Statement []rustfsPolicyStmt `json:"Statement"`
	}{}
	// bucket= is required next to adminDo's format=json, or RustFS answers 400 "failed to decode query".
	if err := r.adminDo(ctx, "GET", "/list-canned-policies", urlValues("bucket", ""), nil, &all); err != nil {
		return fmt.Errorf("rustfs: list policies: %w", err)
	}
	for name, doc := range all {
		// Only project policies: they lead with the Deny that projectPolicyDoc writes.
		isProject := len(doc.Statement) > 0 && doc.Statement[0].Effect == "Deny"
		if name == r.uid || !isProject || !adminValueRe.MatchString(name) {
			continue
		}
		names, creating := policyBuckets(doc.Statement), policyNames(doc.Statement, "Deny")
		if !slices.Contains(names, bucket) && !slices.Contains(creating, bucket) {
			continue
		}
		if exists { // a conflicting claim is not an interrupted create of ours
			return fmt.Errorf("%w: %s", ErrBucketNameTaken, bucket)
		}
		omit := func(n string) bool { return n == bucket }
		names, creating = slices.DeleteFunc(names, omit), slices.DeleteFunc(creating, omit)
		if err := r.adminJSON(ctx, "PUT", "/add-canned-policy", urlValues("name", name), projectPolicyDoc(names, creating...), nil); err != nil {
			return fmt.Errorf("rustfs: clean policy %s: %w", name, err)
		}
	}
	return nil
}

// --- buckets ---

// CreateBucket creates the bucket with the root key and then grants it to the project. With a project quota,
// the bucket gets what is left of it as its own HARD quota (lower it later to make room for another bucket).
func (r *rustfsBackend) CreateBucket(ctx context.Context, o CreateBucketOpts) (map[string]any, error) {
	if !ValidBucketName(o.Name) {
		return nil, fmt.Errorf("rustfs: invalid bucket name %q", o.Name)
	}
	if reservedBucketNameRE.MatchString(o.Name) {
		return nil, fmt.Errorf("%w: %s", ErrBucketNameReserved, o.Name)
	}
	ctx, release, err := r.lockPolicy(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	names, creating, err := r.projectPolicy(ctx)
	if err != nil {
		return nil, err
	}
	var quota int64
	if r.quotaBytes > 0 {
		if quota, err = r.quotaLeft(ctx, names, ""); err != nil {
			return nil, err
		}
		if quota <= 0 {
			return nil, fmt.Errorf("%w: lower the quota of another bucket first", ErrProjectQuotaExceeded)
		}
	}
	// RustFS returns success even for an existing bucket under the root key.
	// Only a reservation in this project's admin policy can resume a create.
	exists, err := r.bucketExists(ctx, o.Name)
	if err != nil {
		return nil, err
	}
	if exists {
		if !slices.Contains(creating, o.Name) || slices.Contains(names, o.Name) {
			return nil, fmt.Errorf("%w: %s", ErrBucketNameTaken, o.Name)
		}
		if err := r.checkUnfinishedBucket(ctx, o); err != nil {
			return nil, err
		}
	}
	if err := r.stripFromOtherPolicies(ctx, o.Name, exists); err != nil {
		return nil, err
	}
	omit := func(n string) bool { return n == o.Name }
	names, creating = slices.DeleteFunc(names, omit), slices.DeleteFunc(creating, omit)
	if !exists {
		// Reserve after confirmed absence and before the first S3 write. This
		// also takes a stale grant out of our own policy before name reuse.
		if err := r.putProjectPolicy(ctx, names, append(creating, o.Name)); err != nil {
			return nil, err
		}
		in := &s3.CreateBucketInput{Bucket: &o.Name}
		if o.ObjectLockEnabled {
			in.ObjectLockEnabledForBucket = awsv2.Bool(true)
		}
		if _, err := r.adminS3.CreateBucket(ctx, in); err != nil {
			var owned *s3types.BucketAlreadyOwnedByYou
			var taken *s3types.BucketAlreadyExists
			if errors.As(err, &owned) || errors.As(err, &taken) {
				// A definite refusal is not an interrupted create. Do not leave
				// this claim behind for a later retry to act on.
				return nil, errors.Join(fmt.Errorf("%w: %s", ErrBucketNameTaken, o.Name), r.putProjectPolicy(ctx, names, creating))
			}
			return nil, err
		}
	}
	// Do not roll back by name. A failed grant can already have committed;
	// an unfinished bucket stays inaccessible until a new lease finishes it.
	if quota > 0 {
		if err := r.putBucketQuota(ctx, o.Name, quota); err != nil {
			return nil, err
		}
	}
	if err := r.putProjectPolicy(ctx, append(names, o.Name), creating); err != nil {
		return nil, err
	}
	d := bucketData(BackendRustFS, o.Name, 0, 0)
	d["objectLockEnabled"] = o.ObjectLockEnabled
	if quota > 0 {
		d["quotaBytes"] = quota
	}
	return d, nil
}

// bucketExists asks with the root key. Only a 404 is an absent bucket.
func (r *rustfsBackend) bucketExists(ctx context.Context, name string) (bool, error) {
	_, err := r.adminS3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &name})
	var reply *smithyhttp.ResponseError
	if errors.As(err, &reply) && reply.HTTPStatusCode() == http.StatusNotFound {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("rustfs: check bucket %s: %w", name, err)
	}
	return true, nil
}

// deleteUnfinishedBucket ends the reservation of an interrupted create, for a purge of the project. The bucket is the
// project's when no other project claims it, and it never held anything, since nobody had access: one with data is not
// what the create left, so it stays, with the reservation that names it, until an operator has looked. Never by force.
func (r *rustfsBackend) deleteUnfinishedBucket(ctx context.Context, name string) error {
	exists, err := r.bucketExists(ctx, name)
	if err != nil || !exists {
		return err
	}
	if err := r.stripFromOtherPolicies(ctx, name, true); err != nil {
		return err
	}
	if err := r.checkNoObjects(ctx, name); err != nil {
		return err
	}
	if _, err := r.adminS3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &name}); err != nil && !notFound(err, "NoSuchBucket") {
		return err
	}
	return nil
}

// checkNoObjects refuses a bucket that holds an object, a version or a delete marker.
func (r *rustfsBackend) checkNoObjects(ctx context.Context, name string) error {
	versions, err := r.adminS3.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: &name, MaxKeys: awsv2.Int32(1),
		EncodingType: s3types.EncodingTypeUrl}) // see purgeStep
	if err != nil {
		return err
	}
	if len(versions.Versions)+len(versions.DeleteMarkers) != 0 || awsv2.ToBool(versions.IsTruncated) {
		return fmt.Errorf("%w: %s", ErrBucketNameTaken, name)
	}
	return nil
}

// A reserved bucket has never been accessible. Do not expose a bucket with
// existing data, or answer a retry with a different create-only lock setting.
func (r *rustfsBackend) checkUnfinishedBucket(ctx context.Context, o CreateBucketOpts) error {
	if err := r.checkNoObjects(ctx, o.Name); err != nil {
		return err
	}
	admin := cephBackend{s3: r.adminS3}
	lock, err := admin.objectLock(ctx, o.Name)
	if err != nil && !notFound(err, "ObjectLockConfigurationNotFound", "NoSuchObjectLockConfiguration") {
		return err
	}
	if (lock != nil && lock.Enabled) != o.ObjectLockEnabled {
		return fmt.Errorf("%w: %s", ErrBucketNameTaken, o.Name)
	}
	return nil
}

// rustfsUsage is what the store says of its buckets' sizes; no buckets means unavailable (503 while scanning, rustfs#8924).
//
// RustFS counts in the background, and between two counts it adds up what it takes and deletes. It saves the counts only.
// So after a restart it answers with an old count until the next one has ended, minutes or hours later: a bucket emptied
// in between has its old size again. A bucket that changed while it was counted keeps such a figure after the count too;
// what the count found is in Walks then. All of it seen with 1.0.7.
type rustfsUsage struct {
	Buckets map[string]rustfsBucketUsage `json:"buckets_usage"`
	Walks   map[string]struct {
		Usage rustfsBucketUsage `json:"usage"`
		At    rustfsTime        `json:"completed_at"`
	} `json:"usage_snapshot_bucket_observations"`
	LastCount rustfsTime `json:"last_update"`
	// started and now are of the store's clock, as the times of its counts. started is 0 where the store does not say it.
	started, now rustfsTime

	made      map[string]rustfsTime // when each bucket of the store was made, read once a bucket has no size
	uncounted []string              // the buckets without a size that is overdue, and since when the first one is
	since     rustfsTime
}

type rustfsBucketUsage struct {
	Size    int64 `json:"size"`
	Objects int64 `json:"objects_count"`
	// State says where the figure is from, and is empty where the store does not say it (the installer's 1.0.4).
	State string `json:"usage_value_state"`
	// Counted is the count the figure is from; none once something was added to it.
	Counted *struct {
		At rustfsTime `json:"certified_at"`
	} `json:"usage_certification"`
}

// rustfsTime is in seconds since 1970. A time in a form that is not known here is 0, and the sizes are read all the same.
type rustfsTime int64

func (t *rustfsTime) UnmarshalJSON(b []byte) error {
	var at struct {
		Secs int64 `json:"secs_since_epoch"`
	}
	_ = json.Unmarshal(b, &at)
	*t = rustfsTime(at.Secs)
	return nil
}

const rustfsInfoWait = 3 * time.Second

type rustfsUsageKey struct{}

// rustfsRead is what one sync has read of a store.
type rustfsRead struct {
	use     *rustfsUsage // nil = no project has got as far as the sizes
	problem string       // the first read that failed, of any project
}

// WithRustFSUsage shares one store-wide snapshot across the sequential project lists of a sync.
// Cache both answers together, including failures: the store could restart before the next project.
func WithRustFSUsage(ctx context.Context) context.Context {
	return context.WithValue(ctx, rustfsUsageKey{}, map[string]*rustfsRead{})
}

// read is the entry of this store in the sync that ctx belongs to, a new one outside of a sync.
func (r *rustfsBackend) read(ctx context.Context) *rustfsRead {
	reads, _ := ctx.Value(rustfsUsageKey{}).(map[string]*rustfsRead)
	read := reads[r.adminURL]
	if read == nil {
		read = &rustfsRead{}
		if reads != nil {
			reads[r.adminURL] = read
		}
	}
	return read
}

// RustFSUnmeasured says what the sync that ctx belongs to (WithRustFSUsage) found missing in the sizes of the store of cfg:
// the reason, and since when by the store's clock, zero where that is not known. No reason = nothing is missing. Not asked =
// the sync did not get to the store, which says nothing about it.
func RustFSUnmeasured(ctx context.Context, cfg ObjectStoreConfig) (reason string, since time.Time, asked bool) {
	reads, _ := ctx.Value(rustfsUsageKey{}).(map[string]*rustfsRead)
	read := reads[rustfsBase(cfg)+rustfsAdminPath]
	switch {
	case read == nil:
		return "", time.Time{}, false
	case read.problem != "":
		return read.problem, time.Time{}, true
	case read.use == nil || len(read.use.uncounted) == 0:
		return "", time.Time{}, true
	}
	names := read.use.uncounted
	reason = "The store has not counted the bucket " + names[0] + " yet."
	if len(names) > 1 {
		reason = fmt.Sprintf("The store has not counted %d buckets yet, %s among them.", len(names), names[0])
	}
	return reason, time.Unix(int64(read.use.since), 0).UTC(), true
}

func (r *rustfsBackend) usage(ctx context.Context) rustfsUsage {
	var use rustfsUsage
	if err := r.adminDo(ctx, "GET", "/datausageinfo", nil, nil, &use); err != nil {
		return r.noUsage(ctx, err)
	}
	for _, b := range use.Buckets {
		if b.State != "" {
			return r.withStart(ctx, use)
		}
	}
	if len(use.Buckets) == 0 { // it has never finished a count: how long it has run says whether that is a fault
		return r.withStart(ctx, use)
	}
	return use
}

// noUsage is the answer of a store whose sizes could not be read: every bucket keeps its last one. The sync notes the first
// such failure of a store, and logs only that.
func (r *rustfsBackend) noUsage(ctx context.Context, err error) rustfsUsage {
	if errors.Is(ctx.Err(), context.Canceled) { // the caller went away, which says nothing about the store
		return rustfsUsage{}
	}
	why := "its answer could not be read"
	var refused *adminError
	if errors.As(err, &refused) {
		why = fmt.Sprintf("it answers %s with HTTP %d", refused.Path, refused.Status)
	} else if errors.Is(err, context.DeadlineExceeded) {
		why = "it did not answer in time"
	} else if unreached := (*url.Error)(nil); errors.As(err, &unreached) {
		why = "it could not be reached"
	}
	if read := r.read(ctx); read.problem == "" {
		read.problem = "The store does not say the sizes of its buckets: " + why + "."
		slog.Warn("rustfs: the store does not say the sizes of its buckets; the last known sizes stay", "store", r.adminURL, "err", err)
	}
	return rustfsUsage{}
}

// Read second: a store that restarts between the two looks younger than its figures, and never older.
func (r *rustfsBackend) withStart(ctx context.Context, use rustfsUsage) rustfsUsage {
	ctx, cancel := context.WithTimeout(ctx, rustfsInfoWait)
	defer cancel()
	resp, err := r.signed(ctx, http.MethodGet, r.adminURL+"/info", "", nil)
	if err != nil {
		return r.noUsage(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	unknownStart := func() rustfsUsage {
		slog.Warn("rustfs: /info lacks a date or uptime for every online server; using reported sizes", "status", resp.StatusCode)
		return use
	}
	switch resp.StatusCode {
	case http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed:
		return unknownStart()
	}
	var info struct {
		Info struct {
			Servers []struct {
				State  string          `json:"state"`
				Uptime json.RawMessage `json:"uptime"`
			} `json:"servers"`
		} `json:"info"`
	}
	if resp.StatusCode != http.StatusOK {
		return r.noUsage(ctx, &adminError{Status: resp.StatusCode, Method: http.MethodGet, Path: "/info"})
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return r.noUsage(ctx, fmt.Errorf("rustfs: GET /info: %w", err))
	}
	// Zero is the first second of an online server. Offline servers do not count.
	var up *int64
	for _, s := range info.Info.Servers {
		if !strings.EqualFold(s.State, "online") {
			continue
		}
		var seconds *int64
		if json.Unmarshal(s.Uptime, &seconds) != nil || seconds == nil || *seconds < 0 {
			return unknownStart()
		}
		if up == nil || *seconds < *up {
			up = seconds
		}
	}
	now, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil || up == nil {
		return unknownStart()
	}
	use.now, use.started = rustfsTime(now.Unix()), rustfsTime(now.Unix()-*up)
	return use
}

// rustfsCountWait is how long a new bucket, or a store that has started, may go without a count before that is called a fault.
const rustfsCountWait = 60 * 60

// notCounted notes a bucket that exists and that the store gives no size for, once that is overdue. One line per store and sync.
func (r *rustfsBackend) notCounted(ctx context.Context, use *rustfsUsage, name string) {
	if use.started == 0 || use.now-use.started <= rustfsCountWait {
		return
	}
	if use.made == nil {
		use.made = map[string]rustfsTime{}
		all, err := r.adminS3.ListBuckets(ctx, &s3.ListBucketsInput{})
		if err != nil {
			r.noUsage(ctx, fmt.Errorf("rustfs: no size for the bucket %s, nor when it was made: %w", name, err))
			return
		}
		for _, b := range all.Buckets {
			use.made[awsv2.ToString(b.Name)] = rustfsTime(awsv2.ToTime(b.CreationDate).Unix())
		}
	}
	made, listed := use.made[name]
	since := max(made, use.started)
	if !listed || use.now-since <= rustfsCountWait {
		return
	}
	if use.uncounted = append(use.uncounted, name); len(use.uncounted) == 1 {
		use.since = since
		slog.Warn("rustfs: the store has not counted a bucket; its last known size stays, and others can lack theirs too",
			"store", r.adminURL, "bucket", name, "since", time.Unix(int64(since), 0).UTC())
	}
	use.since = min(use.since, since)
}

// Without a finished count for a day, use the store's figures or the sizes would stand still for good.
const rustfsCannotCount = 24 * 60 * 60

// data builds a bucket's cache row. usageUnknown tells the sync to keep the last value instead of writing 0. usageIfOlder
// is what holds instead for a row with no count since the store's start, which is `than` (KeepLastUsage): what the last
// count found of the bucket, or the last value.
func (r *rustfsBackend) data(name string, use *rustfsUsage, quota int64) map[string]any {
	u, known := use.Buckets[name]
	d := bucketData(BackendRustFS, name, u.Objects, u.Size)
	if u.Counted != nil && u.Counted.At > 0 {
		d["usageCountedAt"] = int64(u.Counted.At)
	}
	if !known {
		d["usageUnknown"] = true
	} else if use.started != 0 && u.State != "" && (u.Counted == nil || u.Counted.At <= use.started) {
		var older map[string]any
		if walk := use.Walks[name]; walk.At > use.started {
			older = bucketData(BackendRustFS, name, walk.Usage.Objects, walk.Usage.Size)
		} else if use.now-max(use.LastCount, use.started) < rustfsCannotCount {
			older = map[string]any{"usageUnknown": true}
		}
		if older != nil {
			older["than"], older["last"] = int64(use.started), int64(use.LastCount)
			d["usageIfOlder"] = older
		}
	}
	if quota > 0 {
		d["quotaBytes"] = quota
	}
	return d
}

// GetBucket reads one bucket's usage and quota.
func (r *rustfsBackend) GetBucket(ctx context.Context, name string) (map[string]any, error) {
	if err := r.assertOwnedBucket(ctx, name); err != nil {
		return nil, err
	}
	quota, err := r.bucketQuota(ctx, name)
	if err != nil {
		return nil, err
	}
	use := r.usage(ctx)
	return r.data(name, &use, quota), nil
}

// ListBuckets is the sync/billing read. A bucket whose quota cannot be read still lists, with its usage flagged
// unknown; the row must not vanish on a transient error. One that is really gone is left out. It only reads: a policy
// written from this list would take away a bucket created since. A gone bucket's ARN stays in the policy until its name
// is created again (stripFromOtherPolicies, CreateBucket).
func (r *rustfsBackend) ListBuckets(ctx context.Context) ([]map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err // the time was used up before: nothing is known of the store
	}
	names, err := r.projectBuckets(ctx)
	if err != nil {
		r.noUsage(ctx, err) // not the snapshot: the next project asks the store again
		return nil, err
	}
	read := r.read(ctx)
	if len(names) == 0 {
		return nil, nil
	}
	if read.use == nil {
		use := r.usage(ctx)
		read.use = &use
	}
	use := read.use
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		quota, err := r.bucketQuota(ctx, name)
		if isAdminNotFound(err) {
			continue
		}
		d := r.data(name, use, quota)
		if err != nil {
			d["usageUnknown"], d["quotaUnknown"] = true, true
		}
		if _, counted := use.Buckets[name]; !counted {
			r.notCounted(ctx, use, name) // RustFS 1.0.4 refuses the quota of such a bucket too
		} else if err != nil {
			r.noUsage(ctx, err)
		}
		out = append(out, d)
	}
	return out, nil
}

// DeleteBucket refuses a non-empty bucket (S3 semantics) and then takes the ARN out of the policy.
func (r *rustfsBackend) DeleteBucket(ctx context.Context, name string) error {
	ctx, release, err := r.lockPolicy(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := r.assertOwnedBucket(ctx, name); err != nil {
		return err
	}
	if _, err := r.adminS3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &name}); err != nil && !notFound(err, "NoSuchBucket") {
		if notFound(err, "BucketNotEmpty") {
			return ErrBucketNotEmpty
		}
		return err
	}
	return r.dropFromPolicy(ctx, name)
}

// ForceDeleteBucket is the teardown path: bucket and objects go. A name this project does not own is a no-op,
// so a stale row can never destroy another tenant's bucket.
func (r *rustfsBackend) ForceDeleteBucket(ctx context.Context, bucket string) error {
	return r.purgeSteps(ctx, func(ctx context.Context) (bool, error) {
		err := r.assertOwnedBucket(ctx, bucket)
		if errors.Is(err, ErrBucketNotOwned) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if gone, err := r.forceDelete(ctx, bucket); !gone || err != nil {
			return false, err
		}
		return true, r.dropFromPolicy(ctx, bucket)
	})
}

// purgeSteps runs step until it is done, each time under the policy lock alone: with millions of versions a purge takes
// hours, and every bucket create on the store waits for the lock. So each step has to check the ownership again.
func (r *rustfsBackend) purgeSteps(ctx context.Context, step func(context.Context) (done bool, err error)) error {
	locked := func() (bool, error) {
		ctx, release, err := r.lockPolicy(ctx)
		if err != nil {
			return false, err
		}
		defer release()
		return step(ctx)
	}
	for {
		if done, err := locked(); done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(rustfsPurgePause):
		}
	}
}

// rustfsPurgePause lets the other replicas have the policy lock, which they ask for every 100 ms.
const rustfsPurgePause = 250 * time.Millisecond

// forceDelete deletes the bucket with its objects, or one batch of them where RustFS refuses that (purgeStep): since
// 1.0.2 it does for every bucket with Object Lock.
func (r *rustfsBackend) forceDelete(ctx context.Context, bucket string) (gone bool, err error) {
	_, err = r.adminS3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &bucket},
		s3.WithAPIOptions(smithyhttp.AddHeaderValue("x-rustfs-force-delete", "true")))
	if deleteRefused(err) {
		return purgeStep(ctx, r.adminS3, bucket)
	}
	err = ignoreNoBucket(err)
	return err == nil, err
}

// The caller holds the policy lock from the ownership check through the delete.
func (r *rustfsBackend) dropFromPolicy(ctx context.Context, bucket string) error {
	names, creating, err := r.projectPolicy(ctx)
	if err != nil {
		return err
	}
	kept := make([]string, 0, len(names))
	for _, n := range names {
		if n != bucket {
			kept = append(kept, n)
		}
	}
	return r.putProjectPolicy(ctx, kept, creating)
}

// --- quota ---

// bucketQuota returns a bucket's HARD quota in bytes, 0 when none is set. isAdminNotFound(err) = no such bucket.
func (r *rustfsBackend) bucketQuota(ctx context.Context, bucket string) (int64, error) {
	if !adminValueRe.MatchString(bucket) {
		return 0, fmt.Errorf("rustfs: invalid bucket name %q", bucket)
	}
	var q struct {
		Quota *int64 `json:"quota"`
	}
	if err := r.adminDo(ctx, "GET", "/quota/"+bucket, nil, nil, &q); err != nil {
		return 0, err
	}
	if q.Quota == nil {
		return 0, nil
	}
	return *q.Quota, nil
}

// bucketQuotaWait is bucketQuota for decisions: it waits out the 503 RustFS 1.0.4 answers ("authoritative bucket
// usage is not available yet") until the scanner has seen a new bucket, and fails closed after that.
func (r *rustfsBackend) bucketQuotaWait(ctx context.Context, bucket string) (int64, error) {
	var ae *adminError
	for range 8 {
		q, err := r.bucketQuota(ctx, bucket)
		if !errors.As(err, &ae) || ae.Status != http.StatusServiceUnavailable {
			return q, err
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return 0, ErrObjectStoreBusy
}

// putBucketQuota retries a 503 for a while: the API answers that right after a RustFS start (rustfs#8014).
func (r *rustfsBackend) putBucketQuota(ctx context.Context, bucket string, bytes int64) error {
	if !adminValueRe.MatchString(bucket) {
		return fmt.Errorf("rustfs: invalid bucket name %q", bucket)
	}
	doc := map[string]any{"quota": bytes, "quota_type": "HARD"}
	var err error
	for range 5 {
		err = r.adminJSON(ctx, "PUT", "/quota/"+bucket, nil, doc, nil)
		var ae *adminError
		if !errors.As(err, &ae) || ae.Status != http.StatusServiceUnavailable {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return err
}

// quotaLeft is the project quota minus the quotas of its buckets other than `except`.
func (r *rustfsBackend) quotaLeft(ctx context.Context, names []string, except string) (int64, error) {
	left := r.quotaBytes
	for _, n := range names {
		if n == except {
			continue
		}
		q, err := r.bucketQuotaWait(ctx, n)
		if err != nil && !isAdminNotFound(err) {
			return 0, err
		}
		left -= q
	}
	return left, nil
}

// SetBucketQuota sets the bucket's size cap. An object-count cap does not exist on RustFS. With a project quota
// a bucket must keep a quota, and all of them together must fit in it.
func (r *rustfsBackend) SetBucketQuota(ctx context.Context, bucket string, maxSizeBytes, maxObjects int64, enabled bool) error {
	if err := checkBucketQuota(maxSizeBytes, maxObjects, enabled); err != nil {
		return err
	}
	if enabled && maxObjects > 0 {
		return ErrBucketFeatureUnsupported
	}
	ctx, release, err := r.lockPolicy(ctx)
	if err != nil {
		return err
	}
	defer release()
	names, err := r.projectBuckets(ctx)
	if err != nil {
		return err
	}
	owned := false
	for _, n := range names {
		owned = owned || n == bucket
	}
	if !owned {
		return fmt.Errorf("%w: %q", ErrBucketNotOwned, bucket)
	}
	if r.disabled {
		old, err := r.bucketQuotaWait(ctx, bucket)
		if err != nil {
			return err
		}
		if raisesLimit(old, maxSizeBytes, enabled) {
			return ErrBucketQuotaIncrease
		}
	}
	if !enabled {
		if r.quotaBytes > 0 {
			return fmt.Errorf("%w: this project has a storage limit, so every bucket needs a quota", ErrProjectQuotaExceeded)
		}
		err := r.adminDo(ctx, "DELETE", "/quota/"+bucket, nil, nil, nil)
		if isAdminNotFound(err) {
			return nil
		}
		return err
	}
	if r.quotaBytes > 0 {
		left, err := r.quotaLeft(ctx, names, bucket)
		if err != nil {
			return err
		}
		if maxSizeBytes > left {
			return fmt.Errorf("%w: %d bytes left for this bucket", ErrProjectQuotaExceeded, left)
		}
	}
	return r.putBucketQuota(ctx, bucket, maxSizeBytes)
}

// GetBucketSettings: the S3 part as usual; quota from the admin API, no website, no RGW placement fields.
func (r *rustfsBackend) GetBucketSettings(ctx context.Context, bucket string) (*BucketSettings, error) {
	s, err := r.s3Settings(ctx, bucket)
	if err != nil {
		return nil, err
	}
	s.Caps = r.Caps()
	if q, err := r.bucketQuota(ctx, bucket); s.read("quota", err) && q > 0 {
		s.Quota = BucketQuota{Enabled: true, MaxSize: q, MaxObjects: -1}
	}
	return s, nil
}

// --- access ---

// SetBucketRead flips the anonymous s3:GetObject statement. RustFS decides on the policy, so no ACL is involved.
func (r *rustfsBackend) SetBucketRead(ctx context.Context, bucket, acl string) error {
	if err := r.needS3(); err != nil {
		return err
	}
	return r.setPublicRead(ctx, bucket, acl != "")
}

// --- website: gated off until per-bucket DNS serving is verified on the pinned version ---

func (r *rustfsBackend) GetBucketWebsite(context.Context, string) (*BucketWebsite, error) {
	return nil, ErrWebsiteUnsupported
}

func (r *rustfsBackend) EnableBucketWebsite(context.Context, string, string, string) (*BucketWebsite, error) {
	return nil, ErrWebsiteUnsupported
}

func (r *rustfsBackend) DisableBucketWebsite(context.Context, string) error {
	return ErrWebsiteUnsupported
}
