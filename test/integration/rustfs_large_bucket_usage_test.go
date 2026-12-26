//go:build integration

package integration

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"golang.org/x/sync/errgroup"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// The size the portal reads and bills follows a bucket with thousands of folders. RustFS keeps its count of a bucket and
// reads it back for the next one; above 1 MiB it does that through a temporary file, for which the pod's read-only root has
// no place but the BOM's tmpDir. The volume here comes from a store without it, where no count ends any more, also not after
// a restart: the BOM's store counts it, what was written and what was deleted.
func TestRustFSCountsALargeBucketAgain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cur, err := platformlife.Current()
	if err != nil {
		t.Fatal(err)
	}
	store := slices.IndexFunc(cur.BOM.Components, func(c platformlife.Component) bool { return c.Name == "objectstore" })
	const key, secret, noTmpDir = "pctestrootaccess", "0123456789abcdef0123456789abcdef", ""
	tmpDir, volume := cur.BOM.Components[store].TmpDir, fmt.Sprintf("pc-large-bucket-%d", time.Now().UnixNano())
	var c testcontainers.Container
	var cc *client.Client
	var root *s3.Client
	t.Cleanup(func() {
		if c != nil {
			_ = c.Terminate(context.Background(), testcontainers.RemoveVolumes(volume))
		}
	})
	// start replaces the store's pod on its volume. What the store adds up while it takes objects is lost in it.
	start := func(tmpDir string) {
		t.Helper()
		if c != nil {
			if err := c.Terminate(ctx); err != nil {
				t.Fatal(err)
			}
		}
		env := map[string]string{
			"RUSTFS_ACCESS_KEY": key, "RUSTFS_SECRET_KEY": secret, "RUSTFS_CONSOLE_ENABLE": "false", "RUSTFS_OBS_LOG_DIRECTORY": "",
			"RUSTFS_SCANNER_SPEED": "fastest", "RUSTFS_SCANNER_CYCLE": "1", // it counts once a minute, and slowly, on a platform
		}
		if tmpDir != noTmpDir {
			env["TMPDIR"] = tmpDir
		}
		var err error
		c, err = testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Image:              cur.BOM.Images.Rustfs,
				Env:                env,
				Entrypoint:         []string{"/usr/bin/rustfs"}, // as the chart's pod
				Cmd:                []string{},
				HostConfigModifier: func(hc *container.HostConfig) { hc.ReadonlyRootfs = true },
				Mounts:             testcontainers.Mounts(testcontainers.VolumeMount(volume, "/data")),
				ExposedPorts:       []string{"9000/tcp"},
				WaitingFor:         wait.ForHTTP("/health/ready").WithPort("9000/tcp").WithStartupTimeout(90 * time.Second),
			},
			Started: true,
		})
		if err != nil {
			t.Fatalf("start RustFS: %v", err)
		}
		endpoint, err := c.PortEndpoint(ctx, "9000/tcp", "http")
		if err != nil {
			t.Fatal(err)
		}
		if cc, err = client.NewRustFS(ctx, client.ObjectStoreConfig{S3Endpoint: endpoint, Region: "us-east-1", AdminAccessKey: key, AdminSecretKey: secret, RGWUID: "pc-large"}); err != nil {
			t.Fatal(err)
		}
		root = s3.New(s3.Options{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider(key, secret, ""), BaseEndpoint: &endpoint, UsePathStyle: true})
	}
	object := func(folder int, name string) *string {
		return awsv2.String(fmt.Sprintf("database/wal/%08d/%s", folder, name))
	}
	names := []string{"a", "b"} // a folder with one object is not kept apart
	put := func(bucket string, folders, from int) {
		t.Helper()
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(32)
		for i := range folders {
			g.Go(func() error {
				for _, name := range names {
					if _, err := root.PutObject(gctx, &s3.PutObjectInput{Bucket: &bucket, Key: object(from+i, name), Body: strings.NewReader("0123456789")}); err != nil {
						return err
					}
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	fault := func() {
		t.Helper()
		if err := wait.ForLog("Read-only file system (os error 30)").WithStartupTimeout(time.Minute).WaitUntilReady(ctx, c); err != nil {
			t.Fatalf("the store does not miss a directory for temporary files: %v", err)
		}
	}
	// sizes is what a sync reads: the number of objects of each bucket the store has a count for.
	sizes := func() map[string]any {
		out := map[string]any{}
		list, _ := cc.ListBuckets(ctx) // an error: not up yet
		for _, b := range list {
			if b["usageUnknown"] == nil {
				out[b["bucketName"].(string)] = b["objectCount"]
			}
		}
		return out
	}
	counted := func(what string, large, small int64) {
		t.Helper()
		want, got := map[string]any{"large": large, "small": small}, map[string]any{}
		for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			if got = sizes(); maps.Equal(got, want) {
				return
			}
		}
		t.Fatalf("%s: %v, want %v", what, got, want)
	}

	start(noTmpDir)
	if _, _, err := cc.EnsureProjectUser(ctx, ""); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"large", "small"} {
		if _, err := cc.CreateBucket(ctx, client.CreateBucketOpts{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	put("small", 1, 0)
	start(noTmpDir)
	counted("a small store counts without a directory", 0, 2)
	put("large", 6000, 0)

	// The fault, or this test proves nothing: from here on no count ends, and a restart does not help.
	fault()
	put("large", 5, 6000)
	for _, name := range names {
		if _, err := root.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: awsv2.String("small"), Key: object(0, name)}); err != nil {
			t.Fatal(err)
		}
	}
	start(noTmpDir)
	fault()
	if got := sizes(); got["large"] == int64(12010) {
		t.Fatalf("the store counts without a directory for temporary files: %v", got)
	}

	start(tmpDir)
	counted("the BOM's store counts the volume", 12010, 0)
	put("large", 5, 6005)
	put("small", 1, 1)
	start(tmpDir)
	counted("and once more", 12020, 2)
}
