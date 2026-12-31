//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaascred"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const installerBucket = "cnpg-backups"

// installerStore makes the backup bucket and its user with the installer's own program: Object Lock with a default
// retention, one bucket for every project.
func installerStore(t *testing.T, cfg client.ObjectStoreConfig, spec map[string]any) (changed bool) {
	t.Helper()
	buckets, _ := json.Marshal(map[string]any{installerBucket: spec})
	cmd := exec.Command("python3", "../../installer/playbooks/files/rustfs-bootstrap.py")
	cmd.Env = append(os.Environ(), "S3_URL="+cfg.S3Endpoint, "ROOT_ACCESS="+cfg.AdminAccessKey, "ROOT_SECRET="+cfg.AdminSecretKey, "BUCKETS="+string(buckets))
	out, err := cmd.Output()
	var answer struct{ Changed bool }
	if err != nil || json.Unmarshal(out, &answer) != nil {
		t.Fatalf("rustfs-bootstrap.py: %v, %s", err, out)
	}
	return answer.Changed
}

// TestRustFSPortalBackupStore: the installer's program gives the portal database a key that reads and writes only below
// portal/ and a rule that frees what was deleted there, but nothing that is still under retention and nothing outside that folder.
func TestRustFSPortalBackupStore(t *testing.T) {
	forInstallerRustFS(t, fastDays, portalBackupStore)
}

func portalBackupStore(ctx context.Context, t *testing.T, cfg client.ObjectStoreConfig) {
	spec := map[string]any{"secret": "shared-0123456789abcdef", "portal": "portal-0123456789abcdef"}
	if !installerStore(t, cfg, spec) || installerStore(t, cfg, spec) {
		t.Fatal("the installer's program must change the store once, and then nothing")
	}
	bucket := awsv2.String(installerBucket)
	root, portal := s3Of(cfg, cfg.AdminAccessKey, cfg.AdminSecretKey), s3Of(cfg, installerBucket+"-portal", "portal-0123456789abcdef")
	write := func(c *s3.Client, key string) error {
		_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: &key, Body: strings.NewReader("data")})
		return err
	}
	remove := func(c *s3.Client, key string) {
		t.Helper()
		if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: bucket, Key: &key}); err != nil {
			t.Fatalf("delete %s: %v", key, err)
		}
	}
	held := func(prefix string) (n int) {
		t.Helper()
		out, err := root.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: bucket, Prefix: &prefix})
		if err != nil {
			t.Fatal(err)
		}
		return len(out.Versions) + len(out.DeleteMarkers)
	}

	// The key: what barman-cloud does below portal/, and nothing elsewhere.
	if _, err := portal.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: bucket}); err != nil {
		t.Fatalf("HeadBucket: %v", err)
	}
	if err := write(portal, "portal/site/locked"); err != nil {
		t.Fatal(err)
	}
	if _, err := portal.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: bucket, Prefix: awsv2.String("portal/site/")}); err != nil {
		t.Fatalf("list below portal/: %v", err)
	}
	if err := write(portal, "backups/other"); !isForbidden(err) {
		t.Errorf("write outside portal/: %v, want forbidden", err)
	}
	if _, err := portal.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: bucket, Prefix: awsv2.String("backups/")}); !isForbidden(err) {
		t.Errorf("list outside portal/: %v, want forbidden", err)
	}
	if err := write(root, "backups/other"); err != nil {
		t.Fatal(err)
	}
	other := awsv2.String("backups/other")
	if _, err := portal.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: other}); !isForbidden(err) {
		t.Errorf("read outside portal/: %v, want forbidden", err)
	}
	if _, err := portal.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: bucket, Key: other}); !isForbidden(err) {
		t.Errorf("delete outside portal/: %v, want forbidden", err)
	}
	// The limit the runbook states: HeadBucket needs a ListBucket without a prefix, so names outside are listed.
	all, err := portal.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: bucket})
	if err != nil || !slices.ContainsFunc(all.Contents, func(o s3types.Object) bool { return awsv2.ToString(o.Key) == *other }) {
		t.Errorf("list without a prefix: %v, want the name %s (else correct the runbook)", err, *other)
	}
	remove(portal, "portal/site/locked") // under retention: the rule must leave it

	// Files whose lock has ended: here, written without one.
	if _, err := root.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{Bucket: bucket,
		ObjectLockConfiguration: &s3types.ObjectLockConfiguration{ObjectLockEnabled: s3types.ObjectLockEnabledEnabled}}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"portal/site/free", "backups/free"} {
		if err := write(root, key); err != nil {
			t.Fatal(err)
		}
		remove(root, key)
	}
	for began := time.Now(); held("portal/site/free") != 0; time.Sleep(time.Second) {
		if time.Since(began) > 90*time.Second {
			t.Fatal("the store kept a deleted file below portal/")
		}
	}
	if locked, other := held("portal/site/locked"), held("backups/free"); locked != 2 || other != 2 {
		t.Errorf("held under retention %d and outside portal/ %d, want the version and the delete marker of each", locked, other)
	}
}

// TestRustFSSharedBackupStore: on the installer's store each project's key reaches the folders of its own databases, as the
// backup tools need it, and not those of another project, and it does not get past the retention. On the version the
// installer pins and on the platform's.
func TestRustFSSharedBackupStore(t *testing.T) {
	forInstallerRustFS(t, nil, sharedBackupStore)
}

// forInstallerRustFS runs test on the RustFS version the installer pins and on the platform's.
func forInstallerRustFS(t *testing.T, env map[string]string, test func(context.Context, *testing.T, client.ObjectStoreConfig)) {
	t.Helper()
	pins, err := os.ReadFile("../../installer/playbooks/group_vars/all/versions.yml")
	if err != nil {
		t.Fatal(err)
	}
	pin := regexp.MustCompile(`(?m)^  rustfs: (\S+)$`).FindSubmatch(pins)
	bom, err := platformlife.Current()
	if pin == nil || err != nil {
		t.Fatalf("no RustFS pin of the installer, or no BOM: %v", err)
	}
	for name, image := range map[string]string{"installer": "ghcr.io/rustfs/rustfs:" + string(pin[1]), "platform": bom.BOM.Images.Rustfs} {
		t.Run(name, func(t *testing.T) {
			ctx, cfg := runRustFS(t, image, env)
			test(ctx, t, cfg)
		})
	}
}

func sharedBackupStore(ctx context.Context, t *testing.T, cfg client.ObjectStoreConfig) {
	installerStore(t, cfg, map[string]any{"secret": "shared-0123456789abcdef"})
	const projectA, projectB, provider = "665f0123456789abcdef0001", "665f0123456789abcdef0002", "665f0123456789abcdef00aa"
	const dbA, dbA2, dbB = "backups/pc-d-aaaaaaa1", "backups/pc-d-aaaaaaa2", "backups/pc-d-bbbbbbb1"
	bucket := awsv2.String(installerBucket)
	root, shared := s3Of(cfg, cfg.AdminAccessKey, cfg.AdminSecretKey), s3Of(cfg, "cnpg-backups-svc", "shared-0123456789abcdef")
	put := func(c *s3.Client, key string) (string, error) {
		out, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: &key, Body: strings.NewReader("data of " + key)})
		if err != nil {
			return "", err
		}
		return awsv2.ToString(out.VersionId), nil
	}
	read := func(c *s3.Client, key string) error {
		out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: &key})
		if err != nil {
			return err
		}
		defer out.Body.Close()
		if body, err := io.ReadAll(out.Body); err != nil || string(body) != "data of "+key {
			t.Errorf("%s holds %q, %v", key, body, err)
		}
		return nil
	}
	list := func(c *s3.Client, prefix string) (int, error) {
		out, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: bucket, Prefix: &prefix, Delimiter: awsv2.String("/")})
		if err != nil {
			return 0, err
		}
		return len(out.Contents) + len(out.CommonPrefixes), nil
	}

	// What the databases wrote with the provider's key before.
	versionA, err := put(shared, dbA+"/pc-d-aaaaaaa1/base/1/data.tar")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := put(shared, dbB+"/pc-d-bbbbbbb1/base/1/data.tar"); err != nil {
		t.Fatal(err)
	}

	creds := dbaascred.New(freshPG(t), textcrypt.New("test-key"))
	ensure := func(project string, paths ...string) *s3.Client {
		t.Helper()
		for i := range paths {
			paths[i] = installerBucket + "/" + paths[i]
		}
		access, secret, err := creds.EnsureShared(ctx, cfg, project, provider, func(context.Context) ([]string, error) { return paths, nil })
		if err != nil {
			t.Fatal(err)
		}
		return s3Of(cfg, access, secret)
	}
	a, b := ensure(projectA, dbA), ensure(projectB, dbB)

	// barman-cloud: HeadBucket before everything, then a listing of the server's folder, and the files.
	if _, err := a.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: bucket}); err != nil {
		t.Errorf("HeadBucket: %v", err)
	}
	if n, err := list(a, dbA+"/pc-d-aaaaaaa1/base/"); err != nil || n != 1 {
		t.Errorf("a listing of the own folder: %d, %v", n, err)
	}
	if err := read(a, dbA+"/pc-d-aaaaaaa1/base/1/data.tar"); err != nil {
		t.Errorf("a file from before the change of key: %v", err)
	}
	for _, key := range []string{dbA + "/pc-d-aaaaaaa1/wals/0000000100000000/000000010000000000000001", dbA + "-binlog/server-1/bin.000001"} {
		if _, err := put(a, key); err != nil {
			t.Errorf("write %s: %v", key, err)
		} else if err := read(a, key); err != nil {
			t.Errorf("read %s: %v", key, err)
		}
	}
	big := dbA + "/pc-d-aaaaaaa1/base/2/data.tar"
	if up, err := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: bucket, Key: &big}); err != nil {
		t.Errorf("CreateMultipartUpload: %v", err)
	} else if part, err := a.UploadPart(ctx, &s3.UploadPartInput{Bucket: bucket, Key: &big, UploadId: up.UploadId, PartNumber: awsv2.Int32(1),
		Body: bytes.NewReader([]byte("data")), ChecksumAlgorithm: s3types.ChecksumAlgorithmCrc32}); err != nil {
		t.Errorf("UploadPart: %v", err)
	} else if _, err := a.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: bucket, Key: &big, UploadId: up.UploadId,
		MultipartUpload: &s3types.CompletedMultipartUpload{Parts: []s3types.CompletedPart{{PartNumber: awsv2.Int32(1), ETag: part.ETag, ChecksumCRC32: part.ChecksumCRC32}}}}); err != nil {
		t.Errorf("CompleteMultipartUpload: %v", err)
	}
	// Its own retention policy deletes files without naming a version.
	if out, err := a.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: bucket, Delete: &s3types.Delete{Objects: []s3types.ObjectIdentifier{{Key: &big}}}}); err != nil || len(out.Errors) != 0 {
		t.Errorf("DeleteObjects: %v, %v", out, err)
	}

	// The other project's folder.
	other := dbB + "/pc-d-bbbbbbb1/base/1/data.tar"
	if err := read(b, other); err != nil {
		t.Errorf("B reads its own: %v", err)
	}
	if err := read(a, other); !isForbidden(err) {
		t.Errorf("A reads B's file: %v", err)
	}
	if _, err := put(a, other); !isForbidden(err) {
		t.Errorf("A writes B's file: %v", err)
	}
	if _, err := a.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: bucket, Key: &other}); !isForbidden(err) {
		t.Errorf("A deletes B's file: %v", err)
	}
	for _, prefix := range []string{dbB + "/", "backups/", "", "backups/pc-d-aaaaaaa"} {
		if n, err := list(a, prefix); !isForbidden(err) {
			t.Errorf("A lists %q: %d, %v", prefix, n, err)
		}
		if _, err := a.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: bucket, Prefix: &prefix}); !isForbidden(err) {
			t.Errorf("A lists the versions of %q: %v", prefix, err)
		}
	}
	copied, source := dbA+"/copy", installerBucket+"/"+other
	if _, err := a.CopyObject(ctx, &s3.CopyObjectInput{Bucket: bucket, Key: &copied, CopySource: &source}); !isForbidden(err) {
		t.Errorf("A copies B's file: %v", err)
	}

	// The retention holds for the project's own files too.
	locked := dbA + "/pc-d-aaaaaaa1/base/1/data.tar"
	for _, bypass := range []bool{false, true} {
		if _, err := a.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: bucket, Key: &locked, VersionId: &versionA, BypassGovernanceRetention: &bypass}); !isForbidden(err) {
			t.Errorf("a locked version was deleted (bypass %v): %v", bypass, err)
		}
	}
	if _, err := a.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{Bucket: bucket, Key: &locked, VersionId: &versionA, BypassGovernanceRetention: awsv2.Bool(true),
		Retention: &s3types.ObjectLockRetention{}}); !isForbidden(err) {
		t.Errorf("the retention of a file was taken away: %v", err)
	}
	if _, err := a.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: bucket,
		VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusSuspended}}); !isForbidden(err) {
		t.Errorf("PutBucketVersioning: %v", err)
	}

	// A second database of the project: the same key, and the first one's folder stays. The pass of the portal repeats
	// this while the databases write, and no write may fail for it.
	if _, err := put(a, dbA2+"/x"); !isForbidden(err) {
		t.Errorf("a folder nobody asked for: %v", err)
	}
	done := make(chan []error)
	stop := make(chan struct{})
	go func() {
		var failed []error
		for {
			select {
			case <-stop:
				done <- failed
				return
			default:
				if _, err := put(a, dbA+"/pc-d-aaaaaaa1/wals/busy"); err != nil {
					failed = append(failed, err)
				}
			}
		}
	}()
	for range 50 {
		ensure(projectA, dbA2)
	}
	close(stop)
	if failed := <-done; len(failed) != 0 {
		t.Errorf("%d writes failed while the user was asserted again, the first with %v", len(failed), failed[0])
	}
	for _, key := range []string{dbA2 + "/x", dbA + "/x"} {
		if _, err := put(a, key); err != nil {
			t.Errorf("write %s after the second database: %v", key, err)
		}
	}
	if c, err := creds.Get(ctx, projectA, provider); err != nil || !slices.Equal(c.Paths, []string{installerBucket + "/" + dbA, installerBucket + "/" + dbA2}) {
		t.Errorf("the record holds %+v, %v", c, err)
	}

	// The installer's own user: a new secret on request, and never past the retention.
	if !installerStore(t, cfg, map[string]any{"secret": "rotated-0123456789abcdef", "rotate": true}) {
		t.Error("the new secret was not reported as a change")
	}
	if installerStore(t, cfg, map[string]any{"secret": "rotated-0123456789abcdef"}) {
		t.Error("a second run changed something")
	}
	if err := read(shared, other); !isForbidden(err) {
		t.Errorf("the old secret still opens the store: %v", err)
	}
	rotated := s3Of(cfg, "cnpg-backups-svc", "rotated-0123456789abcdef")
	if err := read(rotated, other); err != nil {
		t.Errorf("the new secret: %v", err)
	}
	if _, err := rotated.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: bucket, Key: &locked, VersionId: &versionA, BypassGovernanceRetention: awsv2.Bool(true)}); !isForbidden(err) {
		t.Errorf("the installer's user gets past the retention: %v", err)
	}
	if _, err := put(a, dbA+"/y"); err != nil {
		t.Errorf("a project's key after the change of the installer's: %v", err)
	}

	// The project is gone: so is its user, not its files. The removal waits for a pass that is at this project, and one that
	// comes later finds no database and makes no user.
	user, revoked := client.SharedBackupUser(projectA, provider), make(chan error, 1)
	if _, _, err := creds.EnsureShared(ctx, cfg, projectA, provider, func(context.Context) ([]string, error) {
		go func() { revoked <- creds.Revoke(ctx, cfg, projectA, provider, user) }()
		select {
		case err := <-revoked:
			t.Fatalf("the user was removed in the middle of a pass: %v", err)
		case <-time.After(time.Second):
		}
		return []string{installerBucket + "/" + dbA}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-revoked; err != nil {
		t.Fatal(err)
	}
	if access, _, err := creds.EnsureShared(ctx, cfg, projectA, provider, func(context.Context) ([]string, error) { return nil, nil }); access != "" || err != nil {
		t.Errorf("a project without a database got the user %q, %v", access, err)
	}
	if c, err := creds.Get(ctx, projectA, provider); c != nil || err != nil {
		t.Errorf("the record of the removed user: %+v, %v", c, err)
	}
	if err := read(a, locked); !isForbidden(err) {
		t.Errorf("the removed user reads: %v", err)
	}
	if err := read(root, locked); err != nil {
		t.Errorf("the files of the removed user: %v", err)
	}
}
