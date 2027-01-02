//go:build integration

package integration

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
)

// After a Remove and a new install the store does not know the S3 user of an older project. The real RustFS says so in its
// own words, and a rotation of the key makes the user again.
func TestRustFSUserMissing(t *testing.T) {
	ctx, cfg := startRustFS(t, nil)
	cfg.RGWUID, cfg.ProjectAccessKey, cfg.ProjectSecretKey = "pc-p1", "pc-p1", "secret-of-the-store-before"
	store, err := client.NewRustFS(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateBucket(ctx, client.CreateBucketOpts{Name: "photos"}); !errors.Is(err, client.ErrStoreUserMissing) {
		t.Fatalf("create for a user the store does not know: %v", err)
	}
	if _, _, err := store.RotateKey(ctx, "pc-p1", func(string, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateBucket(ctx, client.CreateBucketOpts{Name: "photos"}); err != nil {
		t.Fatalf("create after the rotation, with no bucket left of the first try: %v", err)
	}
}

// Cut the first lease after RustFS accepted the S3 PUT but before any quota
// or grant. A different client must be able to finish from the policy alone.
func TestRustFSCreateBucketTakeover(t *testing.T)        { interruptedCreate(t, false) }
func TestRustFSPurgeAfterInterruptedCreate(t *testing.T) { interruptedCreate(t, true) }

func interruptedCreate(t *testing.T, purge bool) {
	ctx, cfg := startRustFS(t, nil)
	cfg.RGWUID, cfg.DefaultQuotaBytes = "pc-p1", 1<<30
	owner, err := client.NewRustFS(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	access, secret, err := owner.EnsureProjectUser(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	work, lose := context.WithCancel(ctx)
	defer lose()
	first := cfg
	first.PolicyLock = func(context.Context, string) (context.Context, func(), error) { return work, func() {}, nil }
	first.InternalHTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err == nil && r.Method == http.MethodPut && r.URL.Path == "/photos" && resp.StatusCode == http.StatusOK {
			lose()
		}
		return resp, err
	})}
	interrupted, err := client.NewRustFS(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	o := client.CreateBucketOpts{Name: "photos"}
	if _, err := interrupted.CreateBucket(ctx, o); err == nil || work.Err() == nil {
		t.Fatalf("expected create to stop after bucket PUT: %v", err)
	}
	head := &s3.HeadBucketInput{Bucket: &o.Name}
	if purge { // the project is deleted instead: the name is free again
		root := s3Of(cfg, cfg.AdminAccessKey, cfg.AdminSecretKey)
		if _, err := root.HeadBucket(ctx, head); err != nil {
			t.Fatal(err)
		}
		if err := owner.PurgeProjectUser(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := root.HeadBucket(ctx, head); err == nil {
			t.Fatal("the bucket outlived its project")
		}
		return
	}
	user := s3Of(cfg, access, secret)
	if _, err := user.HeadBucket(ctx, head); !isForbidden(err) {
		t.Fatalf("unfinished bucket visible to user: %v", err)
	}
	other := cfg
	other.RGWUID = "pc-p2"
	foreign, err := client.NewRustFS(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := foreign.CreateBucket(ctx, o); !errors.Is(err, client.ErrBucketNameTaken) {
		t.Fatalf("other project: %v", err)
	}
	if _, err := owner.CreateBucket(ctx, o); err != nil {
		t.Fatal(err)
	}
	if _, err := user.HeadBucket(ctx, head); err != nil {
		t.Fatal(err)
	}
	if data, err := owner.GetBucket(ctx, o.Name); err != nil || data["quotaBytes"] != cfg.DefaultQuotaBytes {
		t.Fatalf("bucket quota: %v, %v", data, err)
	}
}
