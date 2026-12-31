//go:build integration

package integration

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
)

// The real store keeps an object and a folder of the same name apart, and a delete from the console takes only the one
// that was named. RustFS keeps objects as folders on its disk, so a stand-in cannot show this.
func TestRustFSDeletesOnlyTheNamedObject(t *testing.T) {
	ctx, cfg := startRustFS(t, nil)
	bucket := "photos"
	root := s3Of(cfg, cfg.AdminAccessKey, cfg.AdminSecretKey)
	if _, err := root.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	cfg.ProjectAccessKey, cfg.ProjectSecretKey = cfg.AdminAccessKey, cfg.AdminSecretKey
	cc, err := client.NewRustFS(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"report", "report-2.txt", "report.bak", "other", "dir", "dir/a", "dir/b", "dir2/c"} {
		// Only a reader: the body of a request cannot be read twice.
		if err := cc.UploadBucketObject(ctx, bucket, name, "text/plain", 1, struct{ io.Reader }{strings.NewReader("x")}); err != nil {
			t.Fatalf("upload %s: %v", name, err)
		}
	}
	if err := cc.CreateFolder(ctx, bucket, "dir"); err != nil {
		t.Fatal(err)
	}
	list := func() string {
		t.Helper()
		out, err := root.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &bucket})
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, o := range out.Contents {
			keys = append(keys, *o.Key)
		}
		slices.Sort(keys)
		return strings.Join(keys, " ")
	}
	for _, tc := range []struct{ name, left string }{
		{"", "dir dir/ dir/a dir/b dir2/c other report report-2.txt report.bak"},
		{"/", "dir dir/ dir/a dir/b dir2/c other report report-2.txt report.bak"},
		{"report", "dir dir/ dir/a dir/b dir2/c other report-2.txt report.bak"},
		{"dir", "dir/ dir/a dir/b dir2/c other report-2.txt report.bak"},
		{"dir", "dir/ dir/a dir/b dir2/c other report-2.txt report.bak"}, // no such object now, only the folder
		{"dir/", "dir2/c other report-2.txt report.bak"},
	} {
		if err := cc.DeleteBucketObject(ctx, bucket, tc.name); (err != nil) != (tc.name == "") {
			t.Fatalf("delete %q: %v", tc.name, err)
		}
		if got := list(); got != tc.left {
			t.Fatalf("after the delete of %q: %s\nwant %s", tc.name, got, tc.left)
		}
	}
}
