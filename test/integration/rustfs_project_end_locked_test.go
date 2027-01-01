//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"golang.org/x/sync/errgroup"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// oddKeys are keys that a client can write and XML has no character for (the store refuses control characters itself): a
// list of the store with one of them as it is cannot be read.
var oddKeys = []string{"odd/\uFFFE", "odd/%2B+ \uFFFF"}

// lockedStore is the pinned RustFS with the buckets of one project that is being deleted, and the customer's own S3 key.
type lockedStore struct {
	db             *pgdoc.DB
	h              *project.Handler
	projects       *project.Service
	store          *client.Client
	customer, root *s3.Client
	s3Of           func(access, secret string) *s3.Client
	creds          *cephcred.Repo
	keys           *cephcred.KeyRepo
}

func newLockedStore(t *testing.T) (context.Context, *lockedStore) {
	t.Helper()
	ctx, cfg := startRustFS(t, nil)
	cfg.RGWUID = "pc-p1"
	cc, err := client.NewRustFS(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	access, secret, err := cc.EnsureProjectUser(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	own := cfg
	own.ProjectAccessKey, own.ProjectSecretKey = access, secret
	if cc, err = client.NewRustFS(ctx, own); err != nil {
		t.Fatal(err)
	}
	db, enc := freshPG(t), textcrypt.New("test-key")
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "s3", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "rustfs", "region": cfg.Region, "s3Endpoint": cfg.S3Endpoint, "adminApiUrl": cfg.AdminURL, "uidPrefix": "pc-"},
		"secret": pgdoc.M{"adminAccessKey": enc.Encrypt(cfg.AdminAccessKey), "adminSecretKey": enc.Encrypt(cfg.AdminSecretKey)}})
	mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "status": project.StatusDeleteInProgress, "services": []pgdoc.M{{"serviceId": "s3"}}})
	bills, users := billing.NewRepo(db), user.NewRepo(db)
	s := &lockedStore{db: db, store: cc, customer: s3Of(cfg, access, secret), root: s3Of(cfg, cfg.AdminAccessKey, cfg.AdminSecretKey),
		projects: project.NewService(project.NewRepo(db), org.NewRepo(db), bills, users, nil)}
	s.h = project.NewHandler(s.projects, nil, nil, users, nil, bills, cloud.NewRepo(db),
		externalservice.NewService(externalservice.NewRepo(db), enc), nil, nil, "r1")
	s.s3Of = func(access, secret string) *s3.Client { return s3Of(cfg, access, secret) }
	s.creds, s.keys = cephcred.New(db, enc), cephcred.NewKeyRepo(db, enc)
	s.h.SetCephCreds(s.creds, s.keys)
	if err := s.creds.Save(ctx, &cephcred.Credential{ProjectID: "p1", ServiceID: "s3", RGWUID: "pc-p1", AccessKey: access, SecretKey: secret}); err != nil {
		t.Fatal(err)
	}
	return ctx, s
}

func (s *lockedStore) bucket(t *testing.T, ctx context.Context, name string, lock bool) {
	t.Helper()
	if _, err := s.store.CreateBucket(ctx, client.CreateBucketOpts{Name: name, ObjectLockEnabled: lock}); err != nil {
		t.Fatal(err)
	}
}

func (s *lockedStore) put(ctx context.Context, bucket, key string, mode s3types.ObjectLockMode, until time.Time) error {
	in := &s3.PutObjectInput{Bucket: &bucket, Key: &key, Body: strings.NewReader("x")}
	if mode != "" {
		in.ObjectLockMode, in.ObjectLockRetainUntilDate = mode, &until
	}
	_, err := s.customer.PutObject(ctx, in)
	return err
}

func (s *lockedStore) gone(ctx context.Context, bucket string) bool {
	_, err := s.root.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &bucket})
	var absent *s3types.NotFound
	return errors.As(err, &absent)
}

// A project ends with everything a customer can lock in it: retained versions of more than one batch, a delete marker,
// an open multipart upload, a legal hold and a bucket policy that denies everybody. The bucket of another project stays.
func TestRustFSProjectEndsWithLockedObjects(t *testing.T) {
	ctx, s := newLockedStore(t)
	year := time.Now().Add(365 * 24 * time.Hour)
	for _, name := range []string{"locked", "empty", "held", "denied"} {
		s.bucket(t, ctx, name, true)
	}
	s.bucket(t, ctx, "denied-open", false)
	foreign, key := "foreign", "a b/ü+&.txt"
	if _, err := s.root.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &foreign}); err != nil {
		t.Fatal(err)
	}

	var puts errgroup.Group
	puts.SetLimit(16)
	for i := range 520 {
		puts.Go(func() error {
			return s.put(ctx, "locked", fmt.Sprintf("many/%d", i), s3types.ObjectLockModeGovernance, year)
		})
	}
	if err := puts.Wait(); err != nil {
		t.Fatal(err)
	}
	locked, held := "locked", "held"
	for range 2 {
		if err := s.put(ctx, locked, key, s3types.ObjectLockModeGovernance, year); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.customer.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &locked, Key: &key}); err != nil {
		t.Fatal(err)
	}
	upload, err := s.customer.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &locked, Key: &key})
	if err != nil {
		t.Fatal(err)
	}
	part := &s3.UploadPartInput{Bucket: &locked, Key: &key, UploadId: upload.UploadId, PartNumber: awsv2.Int32(1), Body: strings.NewReader("part")}
	if _, err := s.customer.UploadPart(ctx, part); err != nil {
		t.Fatal(err)
	}
	for _, odd := range oddKeys {
		if err := s.put(ctx, locked, odd, s3types.ObjectLockModeGovernance, year); err != nil {
			t.Fatal(err)
		}
		// The upload is there. The SDK cannot read the answer, which names the key as it is.
		_, err := s.customer.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &locked, Key: &odd})
		var unread *smithy.DeserializationError
		if err != nil && !errors.As(err, &unread) {
			t.Fatal(err)
		}
	}
	for _, key := range append([]string{key}, oddKeys...) {
		if err := s.put(ctx, held, key, s3types.ObjectLockModeGovernance, year); err != nil {
			t.Fatal(err)
		}
		if _, err := s.customer.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{Bucket: &held, Key: &key,
			LegalHold: &s3types.ObjectLockLegalHold{Status: s3types.ObjectLockLegalHoldStatusOn}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"denied", "denied-open"} {
		if err := s.put(ctx, name, key, "", year); err != nil {
			t.Fatal(err)
		}
		policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":["*"]},"Action":["s3:*"],"Resource":["arn:aws:s3:::` + name + `","arn:aws:s3:::` + name + `/*"]}]}`
		if _, err := s.customer.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: &name, Policy: &policy}); err != nil {
			t.Fatal(err)
		}
	}

	// The customer's own delete of the bucket is still refused, and a teardown never touches a bucket of somebody else.
	if err := s.store.DeleteBucket(ctx, locked); !errors.Is(err, client.ErrBucketNotEmpty) {
		t.Fatalf("a customer's delete of a bucket with objects: %v", err)
	}
	if err := s.store.ForceDeleteBucket(ctx, foreign); err != nil || s.gone(ctx, foreign) {
		t.Fatalf("a bucket that is not the project's: %v, gone %t", err, s.gone(ctx, foreign))
	}
	if err := s.store.ForceDeleteBucket(ctx, held); err != nil || !s.gone(ctx, held) {
		t.Fatalf("a bucket with a legal hold: %v, gone %t", err, s.gone(ctx, held))
	}

	if err := s.h.TeardownProject(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"locked", "empty", "denied", "denied-open"} {
		if !s.gone(ctx, name) {
			t.Errorf("bucket %s outlived its project", name)
		}
	}
	if s.gone(ctx, foreign) {
		t.Error("the bucket of another project is gone")
	}
	// The name is free again, and nothing of the upload comes back with it.
	if _, err := s.root.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &locked}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.root.ListParts(ctx, &s3.ListPartsInput{Bucket: &locked, Key: &key, UploadId: upload.UploadId}); err == nil {
		t.Error("the open upload outlived its project")
	}
	if p, err := s.projects.GetProjectByID(ctx, "p1"); err != nil || p.Status != project.StatusDeleted || len(p.ProvisionFailures) != 0 {
		t.Errorf("project after its end: %+v %v", p, err)
	}
}

// A customer can set COMPLIANCE retention with an S3 client, and then nobody can delete the object before it ends. The
// project says so to the operator, and its end goes on by itself afterwards. Meanwhile the customer's keys open nothing.
func TestRustFSProjectEndWaitsForCompliance(t *testing.T) {
	ctx, s := newLockedStore(t)
	s.bucket(t, ctx, "worm", true)
	until := time.Now().Add(12 * time.Second).UTC()
	if err := s.put(ctx, "worm", "record", s3types.ObjectLockModeCompliance, until); err != nil {
		t.Fatal(err)
	}
	extra := &cephcred.S3Key{ProjectID: "p1", ServiceID: "s3", Name: "ci", RGWUID: "pc-p1-ci"}
	if err := s.keys.Create(ctx, extra, func(ctx context.Context) (string, string, error) {
		return s.store.CreateChildKey(ctx, extra.RGWUID, "ci")
	}); err != nil {
		t.Fatal(err)
	}
	bucket := "worm"
	if err := s.store.GrantBucketAccess(ctx, bucket, extra.RGWUID, "READ_WRITE"); err != nil {
		t.Fatal(err)
	}
	customers := map[string]*s3.Client{"the project's key": s.customer, "an extra key": s.s3Of(extra.AccessKey, extra.SecretKey)}
	for name, c := range customers {
		if _, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &bucket}); err != nil {
			t.Fatalf("%s before the end: %v", name, err)
		}
	}
	if err := s.h.TeardownProject(ctx, "p1"); err == nil {
		t.Fatal("the project ended with an object that cannot be deleted")
	}
	for name, c := range customers {
		if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: &bucket, Key: &name, Body: strings.NewReader("x")}); err == nil {
			t.Errorf("%s still writes while the project is being deleted", name)
		}
	}
	if left, err := s.keys.List(ctx, "p1", "s3"); err != nil || len(left) != 0 {
		t.Errorf("extra keys left: %v %v", left, err)
	}
	// The platform holds the project's new key.
	if own, err := s.creds.Get(ctx, "p1", "s3"); err != nil || own == nil {
		t.Errorf("the project's own key: %v %v", own, err)
	} else if _, err := s.s3Of(own.AccessKey, own.SecretKey).ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &bucket}); err != nil {
		t.Errorf("the project's own key as it is stored: %v", err)
	}
	p, err := s.projects.GetProjectByID(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	why := p.ProvisionFailures["s3"].Message
	if p.Status != project.StatusDeleteInProgress || !strings.Contains(why, "worm") || !strings.Contains(why, "COMPLIANCE") || !strings.Contains(why, until.Format("2006-01-02T15:04")) {
		t.Fatalf("status %s, reason %q", p.Status, why)
	}
	time.Sleep(time.Until(until.Add(2 * time.Second)))
	if err := s.h.TeardownProject(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if p, err = s.projects.GetProjectByID(ctx, "p1"); err != nil || p.Status != project.StatusDeleted || len(p.ProvisionFailures) != 0 || !s.gone(ctx, "worm") {
		t.Fatalf("after the retention: %+v %v", p, err)
	}
}

// The provider's uidPrefix was changed after the project got its store user. RustFS answers the purge of a user it does not
// know as done, so the name of the real one has to come from what was stored: the credential, or the binding without one.
// A credential that cannot be read keeps the project and its record until it can.
func TestRustFSProjectEndFindsItsUserAfterAPrefixChange(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("credential lost=%t", lost), func(t *testing.T) {
			ctx, s := newLockedStore(t)
			s.bucket(t, ctx, "data", false)
			if err := s.put(ctx, "data", "record", "", time.Time{}); err != nil {
				t.Fatal(err)
			}
			mustInsert(t, s.db, "cloudResource", pgdoc.M{"_id": "row", "projectId": "p1", "serviceId": "s3", "type": cloud.TypeBucket, "externalId": "data"})
			set := func(table, id string, doc pgdoc.M) {
				t.Helper()
				if _, err := s.db.C(table).SetByID(ctx, id, doc, nil); err != nil {
					t.Fatal(err)
				}
			}
			set("externalService", "s3", pgdoc.M{"config.uidPrefix": "new-"})
			set("project", "p1", pgdoc.M{"services": []pgdoc.M{{"serviceId": "s3", "provider": "rustfs", "rgwUid": "pc-p1"}}})
			// The sync asks for the buckets of the same user: of one the store does not know it would hear that there are none,
			// and take them out of the portal and off the bill.
			rows, services := cloud.NewRepo(s.db), externalservice.NewService(externalservice.NewRepo(s.db), textcrypt.New("test-key"))
			if err := syncjob.New(project.NewRepo(s.db), services, rows, nil).SyncOne(ctx, "p1", "s3"); err != nil {
				t.Fatal(err)
			}
			if kept, err := rows.FindByServiceAndType(ctx, "s3", cloud.TypeBucket); err != nil || len(kept) != 1 || kept[0].ExternalID != "data" {
				t.Fatalf("buckets after a sync: %+v %v", kept, err)
			}
			const cred = "p1_s3"
			set("cephRgwCredential", cred, pgdoc.M{"accessKey": 5}) // not a document the platform can decode
			if err := s.h.TeardownProject(ctx, "p1"); err == nil {
				t.Fatal("the teardown says it is clean without having read whose buckets to delete")
			}
			p, err := s.projects.GetProjectByID(ctx, "p1")
			if err != nil || p.Status != project.StatusDeleteInProgress || !strings.Contains(p.ProvisionFailures["s3"].Message, "credential") {
				t.Fatalf("project while the credential cannot be read: %+v %v", p, err)
			}
			for _, kept := range [][2]string{{"cephRgwCredential", cred}, {"cloudResource", "row"}} {
				if ok, err := s.db.C(kept[0]).Exists(ctx, pgdoc.M{"_id": kept[1]}); err != nil || !ok {
					t.Fatalf("%s is gone: %v", kept[0], err)
				}
			}
			if lost {
				if err := s.creds.Delete(ctx, "p1", "s3"); err != nil {
					t.Fatal(err)
				}
			} else {
				set("cephRgwCredential", cred, pgdoc.M{"accessKey": "pc-p1"})
			}
			if err := s.h.TeardownProject(ctx, "p1"); err != nil {
				t.Fatal(err)
			}
			if p, err = s.projects.GetProjectByID(ctx, "p1"); err != nil || p.Status != project.StatusDeleted || len(p.ProvisionFailures) != 0 || !s.gone(ctx, "data") {
				t.Fatalf("after the end: %+v %v, bucket gone %t", p, err, s.gone(ctx, "data"))
			}
		})
	}
}
