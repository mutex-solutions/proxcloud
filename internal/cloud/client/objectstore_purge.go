package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// purgeBatch is how many versions one purgeStep deletes: on RustFS the step holds the lock of the store's policies.
const purgeBatch = 500

// deleteRefused says that the store answered the forced delete of a bucket and refused it, as RustFS does for every
// bucket with Object Lock and for one whose own policy denies it. An outage is not that.
func deleteRefused(err error) bool {
	status := 0
	var reply *smithyhttp.ResponseError
	var admin *adminError
	if errors.As(err, &reply) {
		status = reply.HTTPStatusCode()
	} else if errors.As(err, &admin) {
		status = admin.Status
	}
	return status == http.StatusForbidden || status == http.StatusConflict
}

// purgeStep brings a bucket whose forced delete was refused one bounded step nearer to its end: a batch of versions and
// delete markers, then the open multipart uploads, then the bucket. gone is true after the last step. What a step deleted
// is no longer listed, so a purge that was cut goes on where it stopped. For the end of a project only: it passes over
// GOVERNANCE retention and lifts legal holds. The caller has checked whose bucket it is.
func purgeStep(ctx context.Context, store *s3.Client, bucket string) (gone bool, err error) {
	// The customer's policy can deny everybody, the store's administrator too.
	_, err = store.DeleteBucketPolicy(ctx, &s3.DeleteBucketPolicyInput{Bucket: &bucket})
	if err != nil && !notFound(err, "NoSuchBucketPolicy") {
		return notFound(err, "NoSuchBucket"), ignoreNoBucket(err)
	}
	page, err := store.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: &bucket, MaxKeys: awsv2.Int32(purgeBatch)})
	if err != nil {
		return false, err
	}
	var ids []s3types.ObjectIdentifier
	for _, v := range page.Versions {
		ids = append(ids, s3types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
	}
	for _, m := range page.DeleteMarkers {
		ids = append(ids, s3types.ObjectIdentifier{Key: m.Key, VersionId: m.VersionId})
	}
	if len(ids) > 0 {
		return false, purgeVersions(ctx, store, bucket, ids)
	}
	uploads, err := store.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: &bucket})
	if err != nil {
		return false, err
	}
	for _, u := range uploads.Uploads {
		_, err := store.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: &bucket, Key: u.Key, UploadId: u.UploadId})
		if err != nil && !notFound(err, "NoSuchUpload") {
			return false, err
		}
	}
	if len(uploads.Uploads) > 0 {
		return false, nil
	}
	_, err = store.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &bucket})
	err = ignoreNoBucket(err)
	return err == nil, err
}

func ignoreNoBucket(err error) error {
	if notFound(err, "NoSuchBucket") {
		return nil
	}
	return err
}

func purgeVersions(ctx context.Context, store *s3.Client, bucket string, ids []s3types.ObjectIdentifier) error {
	remove := func(ids []s3types.ObjectIdentifier) ([]s3types.Error, error) {
		out, err := store.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: &bucket, BypassGovernanceRetention: awsv2.Bool(true),
			Delete: &s3types.Delete{Objects: ids, Quiet: awsv2.Bool(true)}})
		if err != nil {
			return nil, err
		}
		return out.Errors, nil
	}
	refused, err := remove(ids)
	if err != nil || len(refused) == 0 {
		return err
	}
	// The bypass does not cover a legal hold, which a customer can set with the project's key. Whether one was in the way
	// shows the second try.
	ids = ids[:0]
	for _, e := range refused {
		_, _ = store.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{Bucket: &bucket, Key: e.Key, VersionId: e.VersionId,
			LegalHold: &s3types.ObjectLockLegalHold{Status: s3types.ObjectLockLegalHoldStatusOff}})
		ids = append(ids, s3types.ObjectIdentifier{Key: e.Key, VersionId: e.VersionId})
	}
	if refused, err = remove(ids); err != nil || len(refused) == 0 {
		return err
	}
	first := refused[0]
	held, err := store.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{Bucket: &bucket, Key: first.Key, VersionId: first.VersionId})
	if err == nil && held.Retention != nil && held.Retention.Mode == s3types.ObjectLockRetentionModeCompliance {
		return fmt.Errorf("bucket %s holds objects under COMPLIANCE retention, one of them until %s: nobody can delete them before it ends. "+
			"The deletion goes on by itself after that", bucket, awsv2.ToTime(held.Retention.RetainUntilDate).UTC().Format(time.RFC3339))
	}
	return fmt.Errorf("the object store refused to delete %d object versions of bucket %s: %s %s", len(refused), bucket,
		awsv2.ToString(first.Code), awsv2.ToString(first.Message))
}
