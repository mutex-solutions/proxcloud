//go:build integration

package integration

import (
	"errors"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
)

// After a Remove and a new install the store does not know the S3 user of an older project. The real RustFS says so in its
// own words, and a rotation of the key makes the user again.
func TestRustFSUserMissing(t *testing.T) {
	ctx := t.Context()
	cfg := startRustFS(ctx, t, nil)
	cfg.RGWUID, cfg.ProjectAccessKey, cfg.ProjectSecretKey = "pc-p1", "pc-p1", "secret-of-the-store-before"
	store, err := client.NewRustFS(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateBucket(ctx, client.CreateBucketOpts{Name: "photos"}); !errors.Is(err, client.ErrStoreUserMissing) {
		t.Fatalf("create for a user the store does not know: %v", err)
	}
	if _, _, err := store.RotateKey(ctx, "pc-p1", "pc-p1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateBucket(ctx, client.CreateBucketOpts{Name: "photos"}); err != nil {
		t.Fatalf("create after the rotation, with no bucket left of the first try: %v", err)
	}
}
