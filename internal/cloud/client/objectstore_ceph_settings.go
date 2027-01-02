package client

// objectstore_ceph_settings.go — the per-bucket configuration surface behind the client "Bucket settings"
// panel (the same fields Ceph's own dashboard shows). Every capability here was verified against a live
// RGW before being exposed; the ones that are NOT exposed, and why:
//
//   - Encryption (SSE-S3): PutBucketEncryption returns 200 on a cluster with no KMS backend, and then
//     every PutObject fails 400 InvalidRequest — the bucket is bricked for writes. Needs
//     rgw_crypt_sse_s3_backend (Vault) first, then a write+HeadObject probe. Deliberately absent.
//   - Replication: requires a multisite zonegroup; this is a single-zone cluster (rules=0).
//   - MFA Delete: per-user TOTP provisioned out of band (radosgw-admin mfa). Out of scope.
//   - Index type / placement rule: fixed by the placement target at bucket creation → READ-ONLY here.

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// Versioning states.
const (
	VersioningEnabled   = "Enabled"
	VersioningSuspended = "Suspended"
	VersioningDisabled  = "Disabled" // never enabled; S3 has no way back to this once enabled
)

// Object-lock retention modes. COMPLIANCE is deliberately NOT offered — see SetObjectLockDefaults.
const (
	ObjectLockGovernance = "GOVERNANCE"
	ObjectLockCompliance = "COMPLIANCE"
)

// CreateBucketOpts are the create-TIME options. ObjectLockEnabled cannot be turned on later (S3 rule), so
// it has to be decided here; enabling it also forces versioning on.
type CreateBucketOpts struct {
	Name              string
	ObjectLockEnabled bool
}

// ObjectLockSettings is a bucket's default retention (nil when object lock is not enabled).
type ObjectLockSettings struct {
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode,omitempty"` // GOVERNANCE
	Days    int32  `json:"days,omitempty"`
}

// BucketQuota is the RGW per-bucket quota (Admin Ops, not S3). -1 means unlimited.
type BucketQuota struct {
	Enabled    bool  `json:"enabled"`
	MaxSize    int64 `json:"maxSizeBytes"`
	MaxObjects int64 `json:"maxObjects"`
}

// LifecycleRule is the subset of S3 lifecycle we expose (expiration-based cleanup).
type LifecycleRule struct {
	ID             string `json:"id"`
	Prefix         string `json:"prefix,omitempty"`
	Enabled        bool   `json:"enabled"`
	ExpirationDays int32  `json:"expirationDays,omitempty"`
	// NoncurrentDays expires OLD VERSIONS; only meaningful on a versioned bucket.
	NoncurrentDays int32 `json:"noncurrentVersionExpirationDays,omitempty"`
	// AbortIncompleteMultipartDays reclaims space from uploads that were never completed.
	AbortIncompleteMultipartDays int32 `json:"abortIncompleteMultipartUploadDays,omitempty"`
}

// CORSRule is the subset of S3 CORS we expose.
type CORSRule struct {
	AllowedMethods []string `json:"allowedMethods"`
	AllowedOrigins []string `json:"allowedOrigins"`
	AllowedHeaders []string `json:"allowedHeaders,omitempty"`
	ExposeHeaders  []string `json:"exposeHeaders,omitempty"`
	MaxAgeSeconds  int32    `json:"maxAgeSeconds,omitempty"`
}

// BucketSettings is the full read-back of a bucket's configuration.
type BucketSettings struct {
	Versioning    string              `json:"versioning"`
	ObjectLock    *ObjectLockSettings `json:"objectLock,omitempty"`
	Quota         BucketQuota         `json:"quota"`
	Lifecycle     []LifecycleRule     `json:"lifecycle"`
	CORS          []CORSRule          `json:"cors"`
	Tags          map[string]string   `json:"tags"`
	Grants        []BucketGrant       `json:"grants"`
	PolicyJSON    string              `json:"policyJson,omitempty"`
	Access        *BucketAccess       `json:"access,omitempty"` // absent when the store did not answer: not known
	Website       *BucketWebsite      `json:"website,omitempty"`
	Caps          ObjectCaps          `json:"caps"`
	IndexType     string              `json:"indexType,omitempty"`     // read-only
	PlacementRule string              `json:"placementRule,omitempty"` // read-only
	// Unread names the parts (by their JSON key) that could not be read: what stands there is not what the bucket has.
	Unread []string `json:"unread,omitempty"`
}

// read notes the part whose read ended with err, and reports whether the part has a value. One of the codes says that the
// bucket has no such configuration, or that the store has no such feature.
func (s *BucketSettings) read(part string, err error, absent ...string) bool {
	if err != nil && !notFound(err, append(absent, "NotImplemented", "MethodNotAllowed")...) {
		slog.Warn("bucket settings: a part could not be read", "part", part, "err", err)
		s.Unread = append(s.Unread, part)
	}
	return err == nil
}

// notFound reports whether an S3 error means "this configuration was never set" (not a real failure).
func notFound(err error, codes ...string) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, c := range codes {
		if strings.Contains(msg, c) {
			return true
		}
	}
	return false
}

// --- versioning ---

// SetBucketVersioning enables or suspends versioning. S3 has no "off" once enabled — suspending stops new
// versions but keeps the existing ones (which continue to consume billable space).
func (b *cephBackend) SetBucketVersioning(ctx context.Context, bucket string, enabled bool) error {
	if err := b.needS3(); err != nil {
		return err
	}
	status := s3types.BucketVersioningStatusSuspended
	if enabled {
		status = s3types.BucketVersioningStatusEnabled
	}
	_, err := b.s3.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket: &bucket, VersioningConfiguration: &s3types.VersioningConfiguration{Status: status},
	})
	return err
}

// --- object lock ---

// SetObjectLockDefaults sets the bucket's default retention. Only GOVERNANCE is accepted:
// COMPLIANCE objects cannot be deleted by ANYONE until retention expires, which would make the project's
// RGW user un-purgeable and therefore block project deletion entirely. Requires a bucket that was CREATED
// with object lock enabled.
func (b *cephBackend) SetObjectLockDefaults(ctx context.Context, bucket, mode string, days int32) error {
	if err := b.needS3(); err != nil {
		return err
	}
	if strings.EqualFold(mode, ObjectLockCompliance) {
		return fmt.Errorf("%w: COMPLIANCE retention is not offered, because nobody could delete the objects or the project before it ends; use GOVERNANCE", ErrInvalidBucketSetting)
	}
	if !strings.EqualFold(mode, ObjectLockGovernance) {
		return fmt.Errorf("%w: object lock mode %q is not known; use GOVERNANCE", ErrInvalidBucketSetting, mode)
	}
	if days <= 0 {
		return fmt.Errorf("%w: object lock days must be 1 or more, not %d", ErrInvalidBucketSetting, days)
	}
	_, err := b.s3.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{
		Bucket: &bucket,
		ObjectLockConfiguration: &s3types.ObjectLockConfiguration{
			ObjectLockEnabled: s3types.ObjectLockEnabledEnabled,
			Rule: &s3types.ObjectLockRule{DefaultRetention: &s3types.DefaultRetention{
				Mode: s3types.ObjectLockRetentionModeGovernance, Days: awsv2.Int32(days),
			}},
		},
	})
	return err
}

// --- quota (RGW Admin Ops) ---

// SetBucketQuota caps a single bucket's size and/or object count; one of them may be left without a limit (0 or -1).
// Uses the ADMIN keys (this is not an S3 call), so it works even on a client without project data keys.
func (b *cephBackend) SetBucketQuota(ctx context.Context, bucket string, maxSizeBytes, maxObjects int64, enabled bool) error {
	if err := checkBucketQuota(maxSizeBytes, maxObjects, enabled); err != nil {
		return err
	}
	// Two reductions must not race and let the second one raise the first limit again.
	if b.disabled && b.policyLock != nil {
		work, release, err := b.policyLock(ctx, "ceph-quota:"+b.adminURL+"/"+bucket)
		if err != nil {
			return err
		}
		defer release()
		ctx = work
	}
	// The same admin read proves ownership and gives both live limits.
	st, err := b.adminBucketInfo(ctx, bucket)
	if err != nil {
		return err
	}
	old := st.BucketQuota
	if b.disabled && old.Enabled && (raisesLimit(old.MaxSize, maxSizeBytes, enabled) || raisesLimit(old.MaxObjects, maxObjects, enabled)) {
		return ErrBucketQuotaIncrease
	}
	size, objs := "-1", "-1"
	if maxSizeBytes > 0 {
		size = fmt.Sprint(maxSizeBytes)
	}
	if maxObjects > 0 {
		objs = fmt.Sprint(maxObjects)
	}
	q := urlValues(
		"quota", "",
		"bucket", bucket,
		"uid", b.uid,
		"max-size", size,
		"max-objects", objs,
		"enabled", fmt.Sprint(enabled),
	)
	return b.adminDo(ctx, "PUT", "/bucket", q, nil, nil)
}

// --- lifecycle ---

// Keep the project client's signing, checksums, headers and S3 errors, but handle
// the XML ourselves. The SDK drops store extensions such as RustFS's
// DelMarkerExpiration and RGW's ArchiveZone even on an unchanged rule.
type lifecycleConfiguration struct {
	XMLName     xml.Name        `xml:"LifecycleConfiguration"`
	XMLNS       string          `xml:"xmlns,attr"`
	Rules       []lifecycleRule `xml:"Rule"`
	minimumSize s3types.TransitionDefaultMinimumObjectSize
}

func (lc *lifecycleConfiguration) BeforeDeserialization(_ context.Context, in *smithyhttp.InterceptorContext) error {
	if in.Response == nil || in.Response.StatusCode/100 != 2 {
		return nil // Leave errors for the SDK.
	}
	body, err := io.ReadAll(in.Response.Body)
	if err != nil {
		return err
	}
	return xml.Unmarshal(body, lc)
}

func (lc *lifecycleConfiguration) AfterSerialization(_ context.Context, in *smithyhttp.InterceptorContext) error {
	body, err := xml.Marshal(lc)
	if err != nil {
		return err
	}
	req, err := in.Request.SetStream(bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/xml")
	*in.Request = *req
	return nil
}

// On read, retain both the original XML and the fields we understand. On write,
// supply only Text for an unchanged rule, only typed fields for a portal rule.
type lifecycleRule struct {
	Text                           string `xml:",innerxml"`
	ID, Status                     string `xml:",omitempty"`
	Prefix                         string `xml:",omitempty"` // legacy S3 filter
	Filter                         *lifecycleFilter
	Expiration                     *lifecycleExpiration
	NoncurrentVersionExpiration    *lifecycleNoncurrent
	AbortIncompleteMultipartUpload *lifecycleAbort
	DelMarkerExpiration            *struct{}
	Other                          *struct{} `xml:",any"`
}

type lifecycleFilter struct {
	Prefix string
	And    *lifecycleFilter
	Tag    *struct {
		Key, Value string
		Unknown    *struct{} `xml:",any"`
	}
	ObjectSizeGreaterThan, ObjectSizeLessThan, ArchiveZone *struct{}
	Unknown                                                *struct{} `xml:",any"`
}

// RGW 19.2.0 writes ObjectSizeGreaterThanw but ignores it on PUT. Replaying
// an unknown filter could expire the whole bucket.
func (f *lifecycleFilter) unrecognized() bool {
	for ; f != nil; f = f.And {
		if f.Unknown != nil || f.Tag != nil && f.Tag.Unknown != nil {
			return true
		}
	}
	return false
}

type lifecycleExpiration struct {
	Days  int32
	Date  *string
	Other *struct{} `xml:",any"`
}

type lifecycleNoncurrent struct {
	NoncurrentDays int32
	Other          *struct{} `xml:",any"`
}

type lifecycleAbort struct {
	DaysAfterInitiation int32
	Other               *struct{} `xml:",any"`
}

// place returns the prefix and whether the rule selects only some objects under it.
func (r lifecycleRule) place() (prefix string, some bool) {
	f := r.Filter
	if f == nil {
		return r.Prefix, false
	}
	if f.And != nil {
		return f.And.Prefix, true
	}
	return r.Prefix + f.Prefix, f.Tag != nil || f.ObjectSizeGreaterThan != nil || f.ObjectSizeLessThan != nil || f.ArchiveZone != nil || f.Unknown != nil
}

// Only a missing configuration means there are no rules. Returning an empty list on
// other read errors would let the next save remove rules the customer never saw.
func (b *cephBackend) bucketLifecycle(ctx context.Context, bucket string) (*lifecycleConfiguration, error) {
	var lc lifecycleConfiguration
	res, err := b.s3.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: &bucket}, func(o *s3.Options) {
		o.Interceptors.AddBeforeDeserialization(&lc)
	})
	if configurationAbsent(err, "NoSuchLifecycleConfiguration") {
		return &lifecycleConfiguration{}, nil
	}
	if err != nil {
		return nil, err
	}
	lc.minimumSize = res.TransitionDefaultMinimumObjectSize
	return &lc, nil
}

// lifecycleView reports whether rebuilding the rule would lose filters or actions.
func lifecycleView(r lifecycleRule) (LifecycleRule, bool) {
	prefix, some := r.place()
	v := LifecycleRule{ID: r.ID, Enabled: r.Status == "Enabled", Prefix: prefix}
	extra := some || r.Other != nil || r.DelMarkerExpiration != nil
	if e := r.Expiration; e != nil {
		v.ExpirationDays = e.Days
		extra = extra || e.Date != nil || e.Other != nil
	}
	if n := r.NoncurrentVersionExpiration; n != nil {
		v.NoncurrentDays = n.NoncurrentDays
		extra = extra || n.Other != nil
	}
	if a := r.AbortIncompleteMultipartUpload; a != nil {
		v.AbortIncompleteMultipartDays = a.DaysAfterInitiation
		extra = extra || a.Other != nil
	}
	return v, extra
}

// SetBucketLifecycle replaces the bucket's lifecycle rules; an empty list removes the configuration.
func (b *cephBackend) SetBucketLifecycle(ctx context.Context, bucket string, rules []LifecycleRule) error {
	if err := b.needS3(); err != nil {
		return err
	}
	for i, r := range rules {
		if r.ID == "" {
			return fmt.Errorf("%w: lifecycle rule %d has no id", ErrInvalidBucketSetting, i+1)
		}
		if min(r.ExpirationDays, r.NoncurrentDays, r.AbortIncompleteMultipartDays) < 0 {
			return fmt.Errorf("%w: lifecycle rule %q has a number of days below 0", ErrInvalidBucketSetting, r.ID)
		}
	}
	lc, err := b.bucketLifecycle(ctx, bucket)
	if err != nil {
		return err
	}
	if len(rules) == 0 {
		_, err := b.s3.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: &bucket})
		return err
	}
	live := make(map[string]lifecycleRule, len(lc.Rules))
	for _, r := range lc.Rules {
		if _, exists := live[r.ID]; exists {
			return fmt.Errorf("%w: duplicate lifecycle rule %q; edit it with an S3 client", ErrInvalidBucketSetting, r.ID)
		}
		live[r.ID] = r
	}
	out := lifecycleConfiguration{XMLNS: "http://s3.amazonaws.com/doc/2006-03-01/"}
	for _, r := range rules {
		if old, ok := live[r.ID]; ok {
			if old.Filter.unrecognized() {
				return fmt.Errorf("%w: lifecycle rule %q has an unrecognized filter; check it with an S3 client", ErrInvalidBucketSetting, r.ID)
			}
			view, extra := lifecycleView(old)
			if r == view {
				out.Rules = append(out.Rules, lifecycleRule{Text: old.Text})
				continue
			}
			if extra {
				return fmt.Errorf("%w: lifecycle rule %q has other filters or actions; edit it with an S3 client", ErrInvalidBucketSetting, r.ID)
			}
		}
		if max(r.ExpirationDays, r.NoncurrentDays, r.AbortIncompleteMultipartDays) == 0 {
			return fmt.Errorf("%w: lifecycle rule %q does nothing; set expirationDays, noncurrentVersionExpirationDays or abortIncompleteMultipartUploadDays to 1 or more", ErrInvalidBucketSetting, r.ID)
		}
		lr := lifecycleRule{ID: r.ID, Status: "Disabled", Filter: &lifecycleFilter{Prefix: r.Prefix}}
		if r.Enabled {
			lr.Status = "Enabled"
		}
		if r.ExpirationDays > 0 {
			lr.Expiration = &lifecycleExpiration{Days: r.ExpirationDays}
		}
		if r.NoncurrentDays > 0 {
			lr.NoncurrentVersionExpiration = &lifecycleNoncurrent{NoncurrentDays: r.NoncurrentDays}
		}
		if r.AbortIncompleteMultipartDays > 0 {
			lr.AbortIncompleteMultipartUpload = &lifecycleAbort{DaysAfterInitiation: r.AbortIncompleteMultipartDays}
		}
		out.Rules = append(out.Rules, lr)
	}
	_, err = b.s3.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: &bucket, TransitionDefaultMinimumObjectSize: lc.minimumSize,
	}, func(o *s3.Options) { o.Interceptors.AddAfterSerialization(&out) })
	return err
}

// --- CORS ---

// corsMethods are the methods that S3 takes in a CORS rule, in capitals only.
var corsMethods = []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPost, http.MethodDelete}

// SetBucketCORS replaces the bucket's CORS rules; an empty list removes the configuration.
func (b *cephBackend) SetBucketCORS(ctx context.Context, bucket string, rules []CORSRule) error {
	if err := b.needS3(); err != nil {
		return err
	}
	if len(rules) == 0 {
		_, err := b.s3.DeleteBucketCors(ctx, &s3.DeleteBucketCorsInput{Bucket: &bucket})
		return err
	}
	out := make([]s3types.CORSRule, 0, len(rules))
	for i, r := range rules {
		if len(r.AllowedMethods) == 0 || len(r.AllowedOrigins) == 0 || slices.Contains(r.AllowedOrigins, "") {
			return fmt.Errorf("%w: CORS rule %d needs at least one method and one origin, and no empty origin", ErrInvalidBucketSetting, i+1)
		}
		for _, m := range r.AllowedMethods {
			if !slices.Contains(corsMethods, m) {
				return fmt.Errorf("%w: CORS rule %d has the method %q; use %s", ErrInvalidBucketSetting, i+1, m, strings.Join(corsMethods, ", "))
			}
		}
		if r.MaxAgeSeconds < 0 {
			return fmt.Errorf("%w: CORS rule %d has a maxAgeSeconds below 0", ErrInvalidBucketSetting, i+1)
		}
		cr := s3types.CORSRule{
			AllowedMethods: r.AllowedMethods, AllowedOrigins: r.AllowedOrigins,
			AllowedHeaders: r.AllowedHeaders, ExposeHeaders: r.ExposeHeaders,
		}
		if r.MaxAgeSeconds > 0 {
			cr.MaxAgeSeconds = awsv2.Int32(r.MaxAgeSeconds)
		}
		out = append(out, cr)
	}
	_, err := b.s3.PutBucketCors(ctx, &s3.PutBucketCorsInput{
		Bucket: &bucket, CORSConfiguration: &s3types.CORSConfiguration{CORSRules: out},
	})
	return err
}

// --- tagging ---

// SetBucketTags replaces the bucket's tag set; an empty map removes it.
func (b *cephBackend) SetBucketTags(ctx context.Context, bucket string, tags map[string]string) error {
	if err := b.needS3(); err != nil {
		return err
	}
	if len(tags) == 0 {
		_, err := b.s3.DeleteBucketTagging(ctx, &s3.DeleteBucketTaggingInput{Bucket: &bucket})
		return err
	}
	set := make([]s3types.Tag, 0, len(tags))
	for k, v := range tags {
		set = append(set, s3types.Tag{Key: awsv2.String(k), Value: awsv2.String(v)})
	}
	_, err := b.s3.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{
		Bucket: &bucket, Tagging: &s3types.Tagging{TagSet: set},
	})
	return err
}

// --- read-back ---

// GetBucketSettings reads the whole configuration panel in one shot. An absent
// configuration is normal, but an unreadable lifecycle must not look empty.
func (b *cephBackend) GetBucketSettings(ctx context.Context, bucket string) (*BucketSettings, error) {
	s, err := b.s3Settings(ctx, bucket)
	if err != nil {
		return nil, err
	}
	s.Caps = b.Caps()
	if site, err := b.GetBucketWebsite(ctx, bucket); s.read("website", err) {
		s.Website = site
	}
	// Quota + the read-only placement fields come from Admin Ops (admin keys).
	if st, err := b.adminBucketInfo(ctx, bucket); s.read("quota", err) {
		s.Quota = BucketQuota{Enabled: st.BucketQuota.Enabled, MaxSize: st.BucketQuota.MaxSize, MaxObjects: st.BucketQuota.MaxObjects}
		s.IndexType, s.PlacementRule = st.IndexType, st.PlacementRule
	}
	return s, nil
}

func (b *cephBackend) objectLock(ctx context.Context, bucket string) (*ObjectLockSettings, error) {
	ol, err := b.s3.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: &bucket})
	if err != nil || ol.ObjectLockConfiguration == nil {
		return nil, err
	}
	l := &ObjectLockSettings{Enabled: ol.ObjectLockConfiguration.ObjectLockEnabled == s3types.ObjectLockEnabledEnabled}
	if r := ol.ObjectLockConfiguration.Rule; r != nil && r.DefaultRetention != nil {
		l.Mode = string(r.DefaultRetention.Mode)
		l.Days = awsv2.ToInt32(r.DefaultRetention.Days)
	}
	return l, nil
}

// configurationAbsent requires a definitive S3 404 for the requested configuration, not a missing bucket.
func configurationAbsent(err error, codes ...string) bool {
	var reply *smithyhttp.ResponseError
	var apiErr smithy.APIError
	return errors.As(err, &reply) && reply.HTTPStatusCode() == http.StatusNotFound &&
		errors.As(err, &apiErr) && slices.Contains(codes, apiErr.ErrorCode())
}

// stampObjectLock runs after the ownership check, with the project's S3 client. An unavailable
// configuration (including an access error, missing bucket or empty 200) says nothing about
// whether the bucket is locked.
func (b *cephBackend) stampObjectLock(ctx context.Context, bucket string, data map[string]any) {
	if b.s3 == nil {
		return
	}
	if lock, err := b.objectLock(ctx, bucket); err == nil && lock != nil && lock.Enabled {
		data["objectLockEnabled"] = true
	} else if configurationAbsent(err, "ObjectLockConfigurationNotFoundError", "ObjectLockConfigurationNotFound", "NoSuchObjectLockConfiguration") {
		data["objectLockEnabled"] = false
	}
}

// s3Settings reads the part of the panel plain S3 answers, shared by every backend.
func (b *cephBackend) s3Settings(ctx context.Context, bucket string) (*BucketSettings, error) {
	if err := b.needS3(); err != nil {
		return nil, err
	}
	s := &BucketSettings{Versioning: VersioningDisabled, Lifecycle: []LifecycleRule{}, CORS: []CORSRule{}, Tags: map[string]string{}, Grants: []BucketGrant{}}

	if v, err := b.s3.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: &bucket}); s.read("versioning", err) && v.Status != "" {
		s.Versioning = string(v.Status)
	}
	if lock, err := b.objectLock(ctx, bucket); err == nil {
		s.ObjectLock = lock
	} else if !notFound(err, "ObjectLockConfigurationNotFound", "NoSuchObjectLockConfiguration", "InvalidRequest") {
		return nil, err
	}
	lc, err := b.bucketLifecycle(ctx, bucket)
	if err != nil {
		return nil, err
	}
	for _, r := range lc.Rules {
		lr, _ := lifecycleView(r)
		s.Lifecycle = append(s.Lifecycle, lr)
	}
	if cs, err := b.s3.GetBucketCors(ctx, &s3.GetBucketCorsInput{Bucket: &bucket}); s.read("cors", err, "NoSuchCORSConfiguration") {
		for _, r := range cs.CORSRules {
			s.CORS = append(s.CORS, CORSRule{
				AllowedMethods: r.AllowedMethods, AllowedOrigins: r.AllowedOrigins,
				AllowedHeaders: r.AllowedHeaders, ExposeHeaders: r.ExposeHeaders,
				MaxAgeSeconds: awsv2.ToInt32(r.MaxAgeSeconds),
			})
		}
	}
	if tg, err := b.s3.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: &bucket}); s.read("tags", err, "NoSuchTagSet") {
		for _, t := range tg.TagSet {
			s.Tags[awsv2.ToString(t.Key)] = awsv2.ToString(t.Value)
		}
	}
	if grants, err := b.ListBucketGrants(ctx, bucket); s.read("grants", err) {
		s.Grants = grants
	}
	if pol, err := b.GetBucketPolicyJSON(ctx, bucket); s.read("policyJson", err) {
		s.PolicyJSON = pol
	}
	if access, err := b.BucketAccess(ctx, bucket); err == nil {
		s.Access = &access
	}
	return s, nil
}
