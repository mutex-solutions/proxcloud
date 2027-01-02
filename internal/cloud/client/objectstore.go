package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/shopspring/decimal"
)

// objectstore.go = what every object-store backend implements. A bucket's externalId == the bucket name.
// Bucket data = {bucketName, objectCount, sizeInGb, sizeInBytes, quotaBytes?, storageBackend, objectLockEnabled?, pastUsage?, usageCountedAt?},
// KeepLastUsage resolves usageUnknown, quotaUnknown and usageIfOlder against the previous row.

// objectBackend is the bucket surface. cephBackend talks to RGW; rustfsBackend reuses its plain-S3 data plane
// and replaces everything RGW does through Admin Ops or bucket ownership (users, quota, usage, ownership).
type objectBackend interface {
	Caps() ObjectCaps

	// Tenant identity.
	EnsureProjectUser(ctx context.Context, displayName string) (access, secret string, err error)
	PurgeProjectUser(ctx context.Context) error
	ChildUID(name string) string
	CreateChildKey(ctx context.Context, uid, displayName string) (access, secret string, err error)
	DeleteChildKey(ctx context.Context, uid string) error
	// RotateKey replaces the key of uid and hands the new pair to save, which keeps it. access is "" when there is no new
	// pair that is kept.
	RotateKey(ctx context.Context, uid string, save func(access, secret string) error) (access, secret string, err error)
	Endpoints() (s3Endpoint, websiteEndpoint, region string)

	// Buckets.
	CreateBucket(ctx context.Context, o CreateBucketOpts) (map[string]any, error)
	GetBucket(ctx context.Context, name string) (map[string]any, error)
	ListBuckets(ctx context.Context) ([]map[string]any, error)
	DeleteBucket(ctx context.Context, name string) error
	ForceDeleteBucket(ctx context.Context, bucket string) error
	BucketAPIs(ctx context.Context, bucket string) ([]string, error)
	UpdateBucketMetadata(ctx context.Context, bucket string, metadata map[string]string) error

	// Objects.
	ListBucketObjects(ctx context.Context, bucket, prefix string) ([]map[string]any, error)
	CreateFolder(ctx context.Context, bucket, folderName string) error
	UploadBucketObject(ctx context.Context, bucket, objectName, contentType string, contentLength int64, payload io.Reader) error
	DeleteBucketObject(ctx context.Context, bucket, objectName string) error
	UpdateBucketObject(ctx context.Context, bucket, objectName string, metadata map[string]string) error
	DownloadObject(ctx context.Context, bucket, objectName string) ([]byte, string, error)
	OpenObject(ctx context.Context, bucket, objectName string) (*ObjectStream, error)

	// Configuration.
	stampObjectLock(ctx context.Context, bucket string, data map[string]any)
	GetBucketSettings(ctx context.Context, bucket string) (*BucketSettings, error)
	SetBucketVersioning(ctx context.Context, bucket string, enabled bool) error
	SetObjectLockDefaults(ctx context.Context, bucket, mode string, days int32) error
	SetBucketQuota(ctx context.Context, bucket string, maxSizeBytes, maxObjects int64, enabled bool) error
	SetBucketLifecycle(ctx context.Context, bucket string, rules []LifecycleRule) error
	SetBucketCORS(ctx context.Context, bucket string, rules []CORSRule) error
	SetBucketTags(ctx context.Context, bucket string, tags map[string]string) error

	// Access.
	BucketAccess(ctx context.Context, bucket string) (BucketAccess, error)
	SetBucketRead(ctx context.Context, bucket, acl string) error
	GrantBucketAccess(ctx context.Context, bucket, uid string, p BucketPermission) error
	RevokeBucketAccess(ctx context.Context, bucket, uid string) error
	ListBucketGrants(ctx context.Context, bucket string) ([]BucketGrant, error)
	GetBucketPolicyJSON(ctx context.Context, bucket string) (string, error)
	SetBucketPolicyJSON(ctx context.Context, bucket, policyJSON string) error

	// Static website.
	GetBucketWebsite(ctx context.Context, bucket string) (*BucketWebsite, error)
	EnableBucketWebsite(ctx context.Context, bucket, indexDoc, errorDoc string) (*BucketWebsite, error)
	DisableBucketWebsite(ctx context.Context, bucket string) error
}

// GetBucketDetails adds a best-effort settings read to the usage and ownership checks in GetBucket.
func (c *Client) GetBucketDetails(ctx context.Context, name string) (map[string]any, error) {
	d, err := c.GetBucket(ctx, name)
	if err == nil && d != nil {
		c.stampObjectLock(ctx, name, d)
	}
	return d, err
}

// ObjectCaps says what the backend offers, so the UI hides the rest. The API enforces it too: a backend
// returns ErrBucketFeatureUnsupported for anything marked false here.
type ObjectCaps struct {
	Backend      string `json:"backend"`
	Website      bool   `json:"website"`
	QuotaObjects bool   `json:"quotaObjects"` // a bucket quota may cap the object count, not only bytes
}

// bucketGiB converts bytes → GiB: bytes / 1073741824, 2dp HALF_UP.
func bucketGiB(bytes int64) string {
	return decimal.NewFromInt(bytes).DivRound(decimal.NewFromInt(1073741824), 2).String()
}

// ErrBucketFeatureUnsupported is returned when the provider's object-store backend does not offer the
// requested bucket feature (see ObjectCaps).
var ErrBucketFeatureUnsupported = errors.New("cloud: this object storage backend does not offer this bucket feature")

// ErrWebsiteUnsupported is the same sentinel, kept for the website call sites' readability.
var ErrWebsiteUnsupported = ErrBucketFeatureUnsupported

// ErrProjectQuotaExceeded is returned when a bucket or bucket quota would exceed the project's object-store
// quota, on backends where ProxCloud has to enforce it (RustFS has no per-user quota).
var ErrProjectQuotaExceeded = errors.New("cloud: project object storage quota exceeded")

// ErrBucketNotEmpty is S3's refusal to delete a bucket that still holds objects.
var ErrBucketNotEmpty = errors.New("cloud: the bucket is not empty; delete its objects first")

// ErrObjectStoreBusy is RustFS answering 503: on its quota API for too long, because its scanner has not caught up, or to
// an upload, as it does to the first ones after a quota was set.
var ErrObjectStoreBusy = errors.New("cloud: object storage is busy, please try again")

// ErrInvalidBucketSetting marks a value of a bucket setting that no store takes: the caller's mistake, named in the text.
var ErrInvalidBucketSetting = errors.New("invalid bucket setting")

// ErrBucketQuotaIncrease refuses more room on a disabled provider, including removal of a limit.
var ErrBucketQuotaIncrease = errors.New("cloud: cannot raise a bucket quota on a disabled provider")

func raisesLimit(current, requested int64, enabled bool) bool {
	return current > 0 && (!enabled || requested <= 0 || requested > current)
}

// checkBucketQuota refuses a quota that would limit nothing: the stores read 0 and less as "no limit", so a wrong value
// would switch the quota off. -1 is how GetBucketSettings says "no limit", for one of the two next to a real one.
func checkBucketQuota(maxSizeBytes, maxObjects int64, enabled bool) error {
	if enabled && (maxSizeBytes < -1 || maxObjects < -1 || maxSizeBytes <= 0 && maxObjects <= 0) {
		return fmt.Errorf("%w: a quota needs maxSizeBytes or maxObjects above 0; send enabled false to remove it", ErrInvalidBucketSetting)
	}
	return nil
}

// ErrKeyUnsure says that a rotation was cut where the store may have replaced the secret already, and nobody has the new one.
var ErrKeyUnsure = errors.New("the S3 key may have been replaced already, and the new secret is not known")

// StoreRefusal is the HTTP status and the text for a request that the store itself refused with a 4xx because of what was
// asked, or because it does not know the project's stored key. Status 0 is any other error, also its refusal of our clock.
func StoreRefusal(err error) (status int, msg string) {
	var reply *smithyhttp.ResponseError
	var api smithy.APIError
	if !errors.As(err, &reply) || !errors.As(err, &api) {
		return 0, ""
	}
	status = reply.HTTPStatusCode()
	switch code := api.ErrorCode(); {
	case status < 400 || status > 499:
		return 0, ""
	case strings.Contains(code, "QuotaExceeded"), strings.Contains(strings.ToLower(api.ErrorMessage()), "quota exceeded"):
		return http.StatusConflict, "The storage limit of this bucket or project is reached. Delete objects or raise the quota"
	case code == "NoSuchKey", code == "NotFound": // the second: a HEAD, whose answer has no body with a code
		return http.StatusNotFound, "The bucket has no object of this name"
	case code == "InvalidAccessKeyId", code == "SignatureDoesNotMatch":
		return http.StatusConflict, "The object store does not accept the stored S3 key of this project. Rotate the project's S3 key under " +
			"Storage > S3 access keys. If that does not help, contact your operator"
	case status == http.StatusUnauthorized, status == http.StatusForbidden && code != "AccessDenied" && code != "Forbidden":
		return 0, ""
	case status != http.StatusForbidden && status != http.StatusNotFound && status != http.StatusConflict:
		status = http.StatusBadRequest
	}
	return status, strings.TrimSpace("The object store refused the request (" + api.ErrorCode() + "). " + api.ErrorMessage())
}

// BucketWebsite is a bucket's static-website state. PublicObjects records the security-relevant fact that
// an enabled website makes every object in the bucket anonymously readable (via a bucket policy).
type BucketWebsite struct {
	Enabled       bool   `json:"enabled"`
	IndexDocument string `json:"indexDocument,omitempty"`
	ErrorDocument string `json:"errorDocument,omitempty"`
	URL           string `json:"url,omitempty"`
	PublicObjects bool   `json:"publicObjects"`
}

// Storage backends stamped on the bucket data so the client UI can label the storage.
const (
	BackendCephS3 = "CEPH_S3"
	BackendRustFS = "RUSTFS"
)

// usageKeys are the numbers of a bucket's row that are billed.
var usageKeys = []string{"sizeInBytes", "objectCount", "quotaBytes"}

// pastUsageKept bounds pastUsage: a day of syncs that each see a change. When it is full, older changes keep the first
// entry of each clock hour only, all an hour price needs, and after those the oldest goes. ponytail: a charge later than
// that bills the time of a dropped entry at the values of the next one. Ask the bill for its last charge if that matters.
const pastUsageKept = 96

// KeepLastUsage is how scanner-based usage reaches the cache: when fresh says usageUnknown, it keeps the old
// figures. A delayed or failed scan must never rate a bucket at 0. When a billed number changed it adds what the row had
// until now to pastUsage, [{until, sizeInBytes, objectCount, quotaBytes?}], oldest first: a charge that comes after
// units nobody charged bills them at that and not at the new size (billingresource.BucketProvider). Of several changes
// in one minute, the shortest unit a price can have, the first counts, since a unit is billed at the size it ends with.
func KeepLastUsage(old, fresh map[string]any) { keepLastUsage(old, fresh, time.Now().UTC()) }

func keepLastUsage(old, fresh map[string]any, now time.Time) {
	// The usage sync has no project S3 client. Keep the creation setting until a detail read says otherwise.
	if locked, ok := old["objectLockEnabled"].(bool); ok && fresh["objectLockEnabled"] == nil {
		fresh["objectLockEnabled"] = locked
	}
	keepUnknownUsage(old, fresh)
	past, _ := old["pastUsage"].([]any)
	changed := slices.ContainsFunc(usageKeys, func(k string) bool { return usageNumber(old[k]) != usageNumber(fresh[k]) })
	was := map[string]any{"until": now.Format(time.RFC3339)}
	if changed && (len(past) == 0 || !sameUnit(past[len(past)-1], was, time.Minute)) {
		for _, k := range usageKeys {
			if v, ok := old[k]; ok {
				was[k] = v
			}
		}
		past = append(slices.Clone(past), was)
	}
	for len(past) > pastUsageKept {
		drop := 0
		for i := 1; i < len(past)-1 && drop == 0; i++ {
			if sameUnit(past[i-1], past[i], time.Hour) {
				drop = i
			}
		}
		past = slices.Delete(past, drop, drop+1)
	}
	if len(past) > 0 {
		fresh["pastUsage"] = past
	}
}

// sameUnit reports whether two entries of pastUsage end in the same clock minute or hour.
func sameUnit(a, b any, unit time.Duration) bool {
	start := func(v any) (time.Time, error) {
		entry, _ := v.(map[string]any)
		s, _ := entry["until"].(string)
		at, err := time.Parse(time.RFC3339, s)
		return at.Truncate(unit), err
	}
	x, errX := start(a)
	y, errY := start(b)
	return errX == nil && errY == nil && x.Equal(y)
}

// usageNumber reads a usage number: an int64 from the store, a float64 once the row was stored, 0 when it is not there.
func usageNumber(v any) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case float64:
		return n
	}
	return 0
}

// keepUnknownUsage gives fresh the figures that hold for this row. The row's usageCountedAt is when the store last counted the
// bucket, by the store's clock. After its last start: what the store adds up since is right, and fresh stays as it is.
// Before it: the store adds to an old count, and usageIfOlder holds until it has counted the bucket again (rustfsUsage).
func keepUnknownUsage(old, fresh map[string]any) {
	if unknown, _ := fresh["quotaUnknown"].(bool); unknown {
		delete(fresh, "quotaUnknown")
		if quota, ok := old["quotaBytes"]; ok {
			fresh["quotaBytes"] = quota
		}
	}
	if fresh["storageBackend"] == BackendRustFS && fresh["usageCountedAt"] == nil && old["usageCountedAt"] != nil {
		fresh["usageCountedAt"] = old["usageCountedAt"]
	}
	if older, ok := fresh["usageIfOlder"].(map[string]any); ok {
		delete(fresh, "usageIfOlder")
		counted := usageNumber(fresh["usageCountedAt"])
		if counted == 0 {
			// For an old row the store's last completed scan can show a restart, but it
			// does not certify this bucket. Never save it as the bucket's count.
			counted = usageNumber(older["last"])
		}
		if counted > 0 && counted <= usageNumber(older["than"]) {
			for _, k := range []string{"objectCount", "sizeInBytes", "sizeInGb", "usageUnknown"} {
				if v, ok := older[k]; ok {
					fresh[k] = v
				}
			}
		}
	}
	if unknown, _ := fresh["usageUnknown"].(bool); !unknown {
		return
	}
	delete(fresh, "usageUnknown")
	for _, k := range []string{"objectCount", "sizeInBytes", "sizeInGb"} {
		if v, ok := old[k]; ok {
			fresh[k] = v
		} else {
			delete(fresh, k)
		}
	}
}

// bucketData builds the DataBucket map for a bucket, stamped with its object-store backend.
func bucketData(backend, name string, objectCount, bytes int64) map[string]any {
	return map[string]any{
		"bucketName":     name,
		"objectCount":    objectCount,
		"sizeInBytes":    bytes,
		"sizeInGb":       decimal.RequireFromString(bucketGiB(bytes)),
		"storageBackend": backend,
	}
}

// ObjectStream is an object being read: the caller copies Body out and closes it. Size is -1 when the store did not
// say it.
type ObjectStream struct {
	Body        io.ReadCloser
	ContentType string
	Size        int64
}
