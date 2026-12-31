//go:build integration

package integration

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
)

// TestRustFSBucketAccess puts policies with a customer's own S3 key on the pinned RustFS and compares what the portal
// says with what requests without a key get: what works must never be reported as closed, and "yes" must work.
func TestRustFSBucketAccess(t *testing.T) {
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
	bucket := "photos"
	if _, err := cc.CreateBucket(ctx, client.CreateBucketOpts{Name: bucket}); err != nil {
		t.Fatal(err)
	}
	own := s3Of(cfg, cfg.ProjectAccessKey, cfg.ProjectSecretKey)
	for _, key := range []string{"page", "pub/page"} {
		if _, err := own.PutObject(ctx, &s3.PutObjectInput{Bucket: &bucket, Key: &key, Body: strings.NewReader("x")}); err != nil {
			t.Fatal(err)
		}
	}
	works := func(method, path string) bool {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, cfg.S3Endpoint+path, strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode != 200 && res.StatusCode != 403 {
			t.Fatalf("%s %s without a key: HTTP %d", method, path, res.StatusCode)
		}
		return res.StatusCode == 200
	}
	compare := func(name, state string) {
		t.Helper()
		access, err := cc.BucketAccess(ctx, bucket)
		if err != nil || access.State != state {
			t.Errorf("%s: %+v %v, want %s", name, access, err, state)
		}
		for what, got := range map[string]struct {
			said  string
			works bool
		}{
			"read":  {access.Read, works("GET", "/photos/page") || works("GET", "/photos/pub/page")},
			"list":  {access.List, works("GET", "/photos?list-type=2") || works("GET", "/photos?versions")},
			"write": {access.Write, works("PUT", "/photos/new")},
		} {
			if got.works && got.said == "no" || !got.works && got.said == "yes" {
				t.Errorf("%s: %s is %q, a request without a key works: %t", name, what, got.said, got.works)
			}
		}
	}
	compare("no policy", client.AccessPrivate)

	// RustFS keeps the ACLs of a bucket and of an object and lets nobody in by them, so the policy alone decides.
	page := "page"
	if _, err := own.PutBucketAcl(ctx, &s3.PutBucketAclInput{Bucket: &bucket, ACL: s3types.BucketCannedACLPublicReadWrite}); err != nil {
		t.Logf("bucket ACL refused: %v", err)
	}
	if _, err := own.PutObjectAcl(ctx, &s3.PutObjectAclInput{Bucket: &bucket, Key: &page, ACL: s3types.ObjectCannedACLPublicRead}); err != nil {
		t.Logf("object ACL refused: %v", err)
	}
	compare("public ACLs", client.AccessPrivate)

	const objects, whole = `"Resource":"arn:aws:s3:::photos/*"`, `"Resource":["arn:aws:s3:::photos","arn:aws:s3:::photos/*"]`
	const read = `{"Sid":"Everybody","Effect":"Allow","Principal":"*","Action":"s3:GetObject",` + objects + `}`
	const mine = `{"Sid":"Mine","Effect":"Allow","Principal":{"AWS":["pc-p2"]},"Action":["s3:GetObject"],` + objects + `}`
	const deny = `{"Sid":"NoWrite","Effect":"Deny","Principal":"*","Action":"s3:PutObject",` + objects + `}`
	put := func(name, stmts string) {
		t.Helper()
		policy := `{"Version":"2012-10-17","Statement":[` + stmts + `]}`
		if _, err := own.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: &bucket, Policy: &policy}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, tc := range []struct{ name, stmts, state string }{
		{"read", read, client.AccessPublic},
		{"one folder", `{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::photos/pub/*"}`, client.AccessPublic},
		{"list", `{"Effect":"Allow","Principal":"*","Action":"s3:ListBucket","Resource":"arn:aws:s3:::photos"}`, client.AccessPublic},
		{"write", `{"Effect":"Allow","Principal":"*","Action":"s3:PutObject",` + objects + `}`, client.AccessPublic},
		{"everything", `{"Effect":"Allow","Principal":"*","Action":"s3:*",` + whole + `}`, client.AccessPublic},
		{"everything on objects", `{"Effect":"Allow","Principal":"*","Action":"s3:*",` + objects + `}`, client.AccessPublic},
		{"another key", mine, client.AccessPrivate},
		{"principal pattern", `{"Effect":"Allow","Principal":{"AWS":"**"},"Action":"s3:GetObject",` + objects + `}`, client.AccessCustom},
		{"empty principal", `{"Effect":"Allow","Principal":{"AWS":""},"Action":"s3:GetObject",` + objects + `}`, client.AccessCustom},
		{"any address", `{"Effect":"Allow","Principal":"*","Action":"s3:GetObject",` + objects + `,"Condition":{"IpAddress":{"aws:SourceIp":"0.0.0.0/0"}}}`, client.AccessCustom},
		{"NotAction", `{"Effect":"Allow","Principal":"*","NotAction":"s3:PutObject",` + whole + `}`, client.AccessCustom},
		{"NotResource", `{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","NotResource":"arn:aws:s3:::photos/page"}`, client.AccessCustom},
		{"denied again", read + `,{"Effect":"Deny","Principal":"*","Action":"s3:GetObject",` + objects + `}`, client.AccessPrivate},
		{"one object denied", read + `,{"Effect":"Deny","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::photos/page"}`, client.AccessCustom},
	} {
		put(tc.name, tc.stmts)
		compare(tc.name, tc.state)
		if err := cc.SetBucketRead(ctx, bucket, ""); err != nil {
			t.Fatalf("%s: make private: %v", tc.name, err)
		}
		compare(tc.name+", made private", client.AccessPrivate)
	}

	// Public and private again keep what the customer wrote for a key, and every Deny.
	put("own statements", read+`,`+mine+`,`+deny)
	for _, acl := range []string{"public-read", ""} {
		if err := cc.SetBucketRead(ctx, bucket, acl); err != nil {
			t.Fatal(err)
		}
		policy, err := cc.GetBucketPolicyJSON(ctx, bucket)
		if err != nil || !strings.Contains(policy, `"Mine"`) || !strings.Contains(policy, `"NoWrite"`) || strings.Contains(policy, `"Everybody"`) != (acl != "") {
			t.Fatalf("policy after %q: %s %v", acl, policy, err)
		}
	}
	compare("private again", client.AccessPrivate)

	// Everything but reading, listing and writing. This is the last case: the Deny also stops the project's own key.
	put("other actions", `{"Effect":"Allow","Principal":"*","Action":"s3:*",`+whole+`},{"Effect":"Deny","Principal":"*","Action":[`+
		`"s3:GetObject","s3:GetObjectVersion","s3:ListBucket","s3:ListBucketVersions","s3:PutObject","s3:DeleteObject",`+
		`"s3:DeleteObjectVersion","s3:PutObjectAcl","s3:PutBucketPolicy","s3:PutBucketAcl","s3:DeleteBucket"],`+whole+`}`)
	compare("other actions", client.AccessCustom)
	if !works("GET", "/photos?policy") {
		t.Error("the policy cannot be read without a key: this case proves nothing")
	}
}
