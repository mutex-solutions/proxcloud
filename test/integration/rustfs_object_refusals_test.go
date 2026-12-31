//go:build integration

package integration

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
)

// TestRustFSObjectNamesAndRefusals runs on the pinned RustFS: names with spaces, a plus sign and other scripts work for
// upload, metadata, download and delete, and what the store refuses is read as the caller's 4xx.
func TestRustFSObjectNamesAndRefusals(t *testing.T) {
	ctx, cfg := startRustFS(t, nil)
	cfg.RGWUID = "pc-p1"
	cc, err := client.NewRustFS(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProjectAccessKey, cfg.ProjectSecretKey, err = cc.EnsureProjectUser(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if cc, err = client.NewRustFS(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	const bucket = "names"
	if _, err := cc.CreateBucket(ctx, client.CreateBucketOpts{Name: bucket}); err != nil {
		t.Fatal(err)
	}
	upload := func(name string, body []byte) error {
		return cc.UploadBucketObject(ctx, bucket, name, "text/plain", int64(len(body)), bytes.NewReader(body))
	}
	names := []string{"a b+c.txt", "Übersicht/日本 🎉.pdf", "100%/a&b=c?.txt", "x;filename=y.exe"}
	for _, name := range names {
		if err := upload(name, []byte(name)); err != nil {
			t.Errorf("upload %q: %v", name, err)
			continue
		}
		if err := cc.UpdateBucketObject(ctx, bucket, name, map[string]string{"team": "a"}); err != nil {
			t.Errorf("metadata of %q: %v", name, err)
		}
		if data, _, err := cc.DownloadObject(ctx, bucket, name); err != nil || string(data) != name {
			t.Errorf("download %q: %q %v", name, data, err)
		}
		if err := cc.DeleteBucketObject(ctx, bucket, name); err != nil {
			t.Errorf("delete %q: %v", name, err)
		}
	}
	if left, err := cc.ListBucketObjects(ctx, bucket, ""); err != nil || len(left) != 0 {
		t.Errorf("left after the deletes: %v %v", left, err)
	}

	refused := func(what string, err error, want ...int) {
		t.Helper()
		if status, msg := client.StoreRefusal(err); !slices.Contains(want, status) {
			t.Errorf("%s: %d %q from %v, want %v", what, status, msg, err, want)
		} else {
			t.Logf("%s: %d %s", what, status, msg)
		}
	}
	refused("upload into another bucket", upload("../other/secret.txt", []byte("x")), http.StatusBadRequest, http.StatusForbidden)
	for _, name := range []string{"x\r\ny", strings.Repeat("n", 1025)} {
		refused("upload of a name the store refuses", upload(name, []byte("x")), http.StatusBadRequest)
	}
	_, err = cc.OpenObject(ctx, bucket, "gone")
	refused("object that is gone", err, http.StatusNotFound)
	refused("lock on a bucket without object lock", cc.SetObjectLockDefaults(ctx, bucket, "GOVERNANCE", 1), http.StatusBadRequest, http.StatusNotFound, http.StatusConflict)

	if err := cc.SetBucketQuota(ctx, bucket, 1<<20, 0, true); err != nil {
		t.Fatal(err)
	}
	// RustFS answers 503 to the first uploads after a quota was set, and the portal passes that on: it cannot send a
	// customer's stream twice.
	err = upload("big", make([]byte, 8<<20))
	for try := 0; errors.Is(err, client.ErrObjectStoreBusy) && try < 20; try++ {
		time.Sleep(100 * time.Millisecond)
		err = upload("big", make([]byte, 8<<20))
	}
	refused("upload over the quota", err, http.StatusConflict)
}
