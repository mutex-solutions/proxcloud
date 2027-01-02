package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// mockRGW emulates the RGW Admin Ops JSON API (/admin/*) + a minimal S3 endpoint on one server, so the
// ceph backend can be exercised without a live cluster. It records the last Authorization header so a test
// can assert the request was SigV4-signed.
type mockRGW struct {
	lastAuth   string
	lastSHA256 string
	// userGetStatus overrides the GET /admin/user status (0 = 404 "absent"). Set to 403 to prove an
	// auth failure is NOT mistaken for an absent user.
	userGetStatus int
	// bucketOwner overrides the owner returned for single-bucket admin reads ("" = the client's uid). Set
	// to a different uid to prove the ownership guard rejects a foreign bucket.
	bucketOwner string
	// sawBucketDelete records that a DELETE /admin/bucket was issued (the owner guard must prevent it for
	// a foreign bucket).
	sawBucketDelete bool
}

func (m *mockRGW) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.lastAuth = r.Header.Get("Authorization")
		if strings.HasPrefix(r.URL.Path, "/admin") {
			// RGW rejects SigV4 without x-amz-content-sha256; it must also be in SignedHeaders.
			m.lastSHA256 = r.Header.Get("X-Amz-Content-Sha256")
			if m.lastSHA256 == "" {
				t.Errorf("admin %s %s sent without X-Amz-Content-Sha256", r.Method, r.URL.Path)
			}
			if !strings.Contains(m.lastAuth, "x-amz-content-sha256") {
				t.Errorf("x-amz-content-sha256 not in SignedHeaders: %q", m.lastAuth)
			}
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/admin/user"):
			switch r.Method {
			case http.MethodGet:
				status := m.userGetStatus
				if status == 0 {
					status = http.StatusNotFound // default: absent → force create
				}
				http.Error(w, `{"Code":"NoSuchUser"}`, status)
			case http.MethodPut:
				if r.URL.Query().Has("quota") {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"user_id":"proj1","keys":[{"user":"proj1","access_key":"AKPROJ","secret_key":"SKPROJ"}]}`))
			case http.MethodDelete:
				w.WriteHeader(http.StatusOK)
			}
		case strings.HasPrefix(r.URL.Path, "/admin/bucket"):
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodDelete {
				m.sawBucketDelete = true
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.URL.Query().Get("uid") != "" { // list
				_, _ = w.Write([]byte(`[{"bucket":"b1","owner":"proj1","usage":{"rgw.main":{"size":2147483648,"num_objects":3}}}]`))
				return
			}
			// Single-bucket info. Buckets live in RGW's default tenant, so the ref is the plain name and no
			// `tenant` param is ever sent — enforce that contract so a regression is caught.
			if got := r.URL.Query().Get("bucket"); got != "b1" {
				t.Errorf("admin bucket ref = %q; want b1", got)
			}
			if r.URL.Query().Has("tenant") {
				t.Error("we do not use RGW tenants; no tenant param must be sent")
			}
			// bucketOwner returns whatever owner the mock is configured with (default = the client's uid).
			owner := m.bucketOwner
			if owner == "" {
				owner = "proj1"
			}
			_, _ = w.Write([]byte(`{"bucket":"b1","owner":"` + owner + `","usage":{"rgw.main":{"size":1073741824,"num_objects":1}}}`))
		default: // treat as S3
			m.s3(t, w, r)
		}
	})
}

func (m *mockRGW) s3(t *testing.T, w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<Name>b1</Name><Prefix></Prefix><Delimiter>/</Delimiter><IsTruncated>false</IsTruncated>
<Contents><Key>file.txt</Key><Size>5</Size><LastModified>2026-01-01T00:00:00.000Z</LastModified></Contents>
<CommonPrefixes><Prefix>folder/</Prefix></CommonPrefixes>
</ListBucketResult>`))
		return
	}
	if r.Method == http.MethodPut && r.URL.Path == "/taken-bucket" {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>BucketAlreadyExists</Code>` +
			`<Message>bucket exists</Message></Error>`))
		return
	}
	// CreateBucket / PutObject / DeleteObject / DeleteBucket — accept.
	w.WriteHeader(http.StatusOK)
}

func newTestCeph(t *testing.T, url string, withProjectKeys bool) *Client {
	cfg := ObjectStoreConfig{
		S3Endpoint: url, AdminURL: url + "/admin", Region: "us-east-1",
		AdminAccessKey: "ADMINAK", AdminSecretKey: "ADMINSK",
		RGWUID: "proj1", DefaultQuotaBytes: 100 << 30,
	}
	if withProjectKeys {
		cfg.ProjectAccessKey, cfg.ProjectSecretKey = "AKPROJ", "SKPROJ"
	}
	cc, err := NewCephS3(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewCephS3: %v", err)
	}
	return cc
}

func TestCephBucketStatsTotals(t *testing.T) {
	st := adminBucketStat{Usage: map[string]struct {
		Size       int64 `json:"size"`
		SizeActual int64 `json:"size_actual"`
		NumObjects int64 `json:"num_objects"`
	}{
		"rgw.main":      {Size: 1000, NumObjects: 2},
		"rgw.multimeta": {SizeActual: 50, NumObjects: 1}, // size 0 → falls back to size_actual
	}}
	bytes, objects := st.totals()
	if bytes != 1050 || objects != 3 {
		t.Fatalf("totals = %d,%d; want 1050,3", bytes, objects)
	}
}

func TestCephEnsureUserAndQuota(t *testing.T) {
	m := &mockRGW{}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, false) // admin-only client

	access, secret, err := cc.EnsureProjectUser(context.Background(), "proxcloud-proj1")
	if err != nil {
		t.Fatalf("EnsureProjectUser: %v", err)
	}
	if access != "AKPROJ" || secret != "SKPROJ" {
		t.Fatalf("keys = %q/%q; want AKPROJ/SKPROJ", access, secret)
	}
	if !strings.HasPrefix(m.lastAuth, "AWS4-HMAC-SHA256") {
		t.Fatalf("admin request not SigV4-signed: %q", m.lastAuth)
	}
}

// A 403 on the existence probe must surface as an error — never be treated as "user absent" (which would
// blindly attempt a create and report the wrong cause).
func TestCephEnsureUserAuthErrorSurfaces(t *testing.T) {
	m := &mockRGW{userGetStatus: http.StatusForbidden}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, false)

	_, _, err := cc.EnsureProjectUser(context.Background(), "proxcloud-proj1")
	if err == nil {
		t.Fatal("EnsureProjectUser should fail when the user probe is denied")
	}
	if !strings.Contains(err.Error(), "lookup user") {
		t.Fatalf("want lookup-user error, got %v", err)
	}
}

func TestCephListBucketsStats(t *testing.T) {
	m := &mockRGW{}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, false)

	bs, err := cc.ListBuckets(context.Background())
	if err != nil {
		t.Fatalf("ListBuckets: %v", err)
	}
	if len(bs) != 1 {
		t.Fatalf("got %d buckets; want 1", len(bs))
	}
	if bs[0]["bucketName"] != "b1" {
		t.Fatalf("bucketName = %v", bs[0]["bucketName"])
	}
	if bs[0]["sizeInBytes"].(int64) != 2147483648 || bs[0]["objectCount"].(int64) != 3 {
		t.Fatalf("usage = %v/%v; want 2147483648/3", bs[0]["sizeInBytes"], bs[0]["objectCount"])
	}
	if s := bs[0]["sizeInGb"].(interface{ String() string }).String(); s != "2" {
		t.Fatalf("sizeInGb = %s; want 2", s)
	}
}

func TestBucketObjectLockReadback(t *testing.T) {
	for _, tt := range []struct {
		status int
		xml    string
		want   any
	}{
		{200, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`, true},
		{200, `<ObjectLockConfiguration/>`, nil},
		{404, `<Error><Code>ObjectLockConfigurationNotFoundError</Code></Error>`, false},
		{404, `<Error><Code>NoSuchObjectLockConfiguration</Code></Error>`, false},
		{404, `<Error><Code>NoSuchBucket</Code></Error>`, nil},
		{403, `<Error><Code>AccessDenied</Code><Message>ObjectLockConfigurationNotFoundError</Message></Error>`, nil},
		{400, `<Error><Code>InvalidRequest</Code></Error>`, nil},
		{500, `<Error><Code>InternalError</Code></Error>`, nil},
	} {
		admin := (&mockRGW{}).handler(t)
		var lockReads atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("object-lock") {
				lockReads.Add(1)
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.xml))
				return
			}
			admin.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		cc := newTestCeph(t, srv.URL, true)
		usage, err := cc.GetBucket(context.Background(), "b1")
		if err != nil || usage["sizeInBytes"] != int64(1073741824) || lockReads.Load() != 0 {
			t.Fatalf("usage read contacted object lock or lost usage: %v, %v (lock reads %d)", usage, err, lockReads.Load())
		}
		b, err := cc.GetBucketDetails(context.Background(), "b1")
		if err != nil || b["objectLockEnabled"] != tt.want || (tt.status < 500 && lockReads.Load() != 1) || (tt.status >= 500 && lockReads.Load() < 1) {
			t.Fatalf("object lock on %d: %v, %v (lock reads %d)", tt.status, b, err, lockReads.Load())
		}
		KeepLastUsage(b, usage)
		if usage["objectLockEnabled"] != tt.want {
			t.Fatalf("object lock after usage sync: %v", usage)
		}
	}
}

func TestCephGetBucket(t *testing.T) {
	m := &mockRGW{}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, false)

	b, err := cc.GetBucket(context.Background(), "b1")
	if err != nil {
		t.Fatalf("GetBucket: %v", err)
	}
	if b["sizeInBytes"].(int64) != 1073741824 || b["objectCount"].(int64) != 1 {
		t.Fatalf("usage = %v/%v; want 1073741824/1", b["sizeInBytes"], b["objectCount"])
	}
}

// The RGW namespace is global and the admin key can address any bucket by name, so an admin-by-name read
// (GetBucket stats) MUST refuse a bucket owned by another uid — otherwise a recycled name on a stale cache
// row leaks the other project's object count/size (finding F4).
func TestCephGetBucketRefusesForeignOwner(t *testing.T) {
	m := &mockRGW{bucketOwner: "someone-else"}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, false) // this client's uid is "proj1"

	if _, err := cc.GetBucket(context.Background(), "b1"); !errors.Is(err, ErrBucketNotOwned) {
		t.Fatalf("GetBucket on a foreign bucket: want ErrBucketNotOwned, got %v", err)
	}
}

// Teardown force-delete must not purge a recycled bucket name now owned by another project (finding F3):
// it is a no-op success (so the caller archives the stale row) and NO delete is issued.
func TestCephForceDeleteRefusesForeignOwner(t *testing.T) {
	m := &mockRGW{bucketOwner: "someone-else"}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, false)

	if err := cc.ForceDeleteBucket(context.Background(), "b1"); err != nil {
		t.Fatalf("ForceDeleteBucket on a foreign bucket should be a no-op, got %v", err)
	}
	if m.sawBucketDelete {
		t.Fatal("a DELETE /admin/bucket was issued for a bucket owned by another project")
	}
}

// The happy path still deletes when the bucket IS ours.
func TestCephForceDeleteOwnBucket(t *testing.T) {
	m := &mockRGW{} // owner defaults to the client's uid
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, false)

	if err := cc.ForceDeleteBucket(context.Background(), "b1"); err != nil {
		t.Fatalf("ForceDeleteBucket on our own bucket: %v", err)
	}
	if !m.sawBucketDelete {
		t.Fatal("expected a DELETE /admin/bucket for our own bucket")
	}
}

// The purge of a user that is not there is done when RGW says so itself. Any other 404 may be a wrong admin URL.
func TestCephPurgeOfAnAbsentUser(t *testing.T) {
	for body, done := range map[string]bool{`{"Code":"NoSuchUser"}`: true, `<h1>Not Found</h1>`: false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, body, http.StatusNotFound) }))
		defer srv.Close()
		if err := newTestCeph(t, srv.URL, false).PurgeProjectUser(t.Context()); (err == nil) != done {
			t.Errorf("purge answered 404 %s: %v", body, err)
		}
	}
}

// A bucket/key name with characters outside the admin allow-list must be rejected BEFORE any network
// call — attacker-influenced input must not shape the Admin Ops request URL (CWE-918). The mock server
// fails the test if it is ever reached with such a name.
func TestCephAdminRejectsUnsafeNameBeforeRequest(t *testing.T) {
	reached := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/admin") {
			reached = true
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, false)

	for _, bad := range []string{"a b", "a/b", "a?x=1", "a#f", "http://evil", "a\r\nHost: x"} {
		if _, err := cc.GetBucket(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "unsafe") {
			t.Errorf("GetBucket(%q): want an 'unsafe' rejection, got %v", bad, err)
		}
	}
	if reached {
		t.Fatal("an admin request was sent with an unsafe bucket name (guard did not fire before the network call)")
	}
}

func TestCephListBucketObjects(t *testing.T) {
	m := &mockRGW{}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, true) // needs project S3 keys

	objs, err := cc.ListBucketObjects(context.Background(), "b1", "")
	if err != nil {
		t.Fatalf("ListBucketObjects: %v", err)
	}
	var dirs, files int
	for _, o := range objs {
		if o["directory"].(bool) {
			dirs++
			if o["name"] != "folder/" || o["displayName"] != "folder" {
				t.Fatalf("dir row = %v", o)
			}
		} else {
			files++
			if o["name"] != "file.txt" || o["sizeInBytes"].(int64) != 5 {
				t.Fatalf("file row = %v", o)
			}
		}
	}
	if dirs != 1 || files != 1 {
		t.Fatalf("got %d dirs, %d files; want 1,1", dirs, files)
	}
}

func TestCephCreateBucketAdminOnlyFails(t *testing.T) {
	m := &mockRGW{}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, false) // no project keys → data ops must error, not panic

	if _, err := cc.CreateBucket(context.Background(), CreateBucketOpts{Name: "b1"}); err == nil {
		t.Fatal("CreateBucket on admin-only client should error")
	}
}

func TestCephCreateBucket(t *testing.T) {
	m := &mockRGW{}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, true)

	data, err := cc.CreateBucket(context.Background(), CreateBucketOpts{Name: "b1"})
	if err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	if data["bucketName"] != "b1" || data["sizeInBytes"].(int64) != 0 || data["objectLockEnabled"] != false {
		t.Fatalf("fresh bucket data = %v", data)
	}
	if data["storageBackend"] != BackendCephS3 {
		t.Fatalf("storageBackend = %v; want %s", data["storageBackend"], BackendCephS3)
	}
}

// The website URL is virtual-hosted (<bucket>.<websiteHost>), which is why the wildcard cert/DNS exists —
// it is NOT the path-style S3 data endpoint. And the public-read policy must name the TENANTED bucket ARN.
func TestCephWebsiteNeedsAnEndpoint(t *testing.T) {
	cfg := ObjectStoreConfig{S3Endpoint: "https://s3.example", ProjectAccessKey: "a", ProjectSecretKey: "b"}
	b, err := newCephBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if b.Caps().Website {
		t.Fatal("no s3WebsiteEndpoint: website must not be offered")
	}
	if _, err := b.EnableBucketWebsite(context.Background(), "b", "", ""); !errors.Is(err, ErrWebsiteUnsupported) {
		t.Fatalf("enable err = %v", err)
	}
	cfg.S3WebsiteEndpoint = "https://s3-website.example"
	if b, err = newCephBackend(cfg); err != nil || !b.Caps().Website {
		t.Fatalf("with an endpoint: caps %+v err %v", b.Caps(), err)
	}
	notAllowed := &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusMethodNotAllowed}}}
	if !errors.Is(websiteErr(notAllowed), ErrWebsiteUnsupported) {
		t.Fatal("a 405 means the gateway has no website API")
	}
}

func TestCephWebsiteURLAndPolicy(t *testing.T) {
	cc, err := NewCephS3(context.Background(), ObjectStoreConfig{
		S3Endpoint: "https://s3.example", S3WebsiteEndpoint: "https://s3-website.example/",
		AdminURL: "https://s3.example/admin", Region: "us-east-1", RGWUID: "proj1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := cephOf(cc).websiteURL("my-site"); got != "https://my-site.s3-website.example" {
		t.Errorf("websiteURL = %q", got)
	}
	if got := cephOf(cc).bucketARN("my-site"); got != "arn:aws:s3:::my-site/*" {
		t.Errorf("bucketARN = %q; want untenanted form", got)
	}
	stmt := cephOf(cc).websiteStmt("my-site")
	if stmt.Sid != sidWebsiteRead || stmt.Effect != "Allow" {
		t.Errorf("website stmt = %+v", stmt)
	}
	if !strings.Contains(string(stmt.Action), "s3:GetObject") || !strings.Contains(string(stmt.Resource), "arn:aws:s3:::my-site/*") {
		t.Errorf("website stmt action/resource = %s / %s", stmt.Action, stmt.Resource)
	}
	// No website endpoint configured → no URL (the provider does not offer website hosting).
	bare, _ := NewCephS3(context.Background(), ObjectStoreConfig{S3Endpoint: "https://s3.example", Region: "us-east-1"})
	if got := cephOf(bare).websiteURL("b"); got != "" {
		t.Errorf("websiteURL without endpoint = %q; want empty", got)
	}
}
func TestCephCreateBucketNameTaken(t *testing.T) {
	m := &mockRGW{}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, true)

	_, err := cc.CreateBucket(context.Background(), CreateBucketOpts{Name: "taken-bucket"})
	if !errors.Is(err, ErrBucketNameTaken) {
		t.Fatalf("want ErrBucketNameTaken, got %v", err)
	}
}

// The purge of a project's user that an earlier pass of the deletion removed is done. Any other refusal is not.
func TestCephPurgeOfAUserThatIsGone(t *testing.T) {
	status := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		if status == http.StatusNotFound {
			_, _ = w.Write([]byte(`{"Code":"NoSuchUser"}`))
		}
	}))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, false)
	for code, done := range map[int]bool{http.StatusOK: true, http.StatusNotFound: true, http.StatusForbidden: false, http.StatusServiceUnavailable: false} {
		status = code
		if err := cc.PurgeProjectUser(t.Context()); (err == nil) != done {
			t.Errorf("the store answers %d: %v", code, err)
		}
	}
}

// A rotation returns the key it made, also when the user has a key left over from an earlier rotation, and leaves only
// that one.
func TestCephRotateKeyLeavesOnlyTheNewKey(t *testing.T) {
	keys := []adminKey{{AccessKey: "X", SecretKey: "sx"}, {AccessKey: "ORPHAN", SecretKey: "so"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/admin/user" || q.Get("uid") != "proj1" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(adminUser{UserID: "proj1", Keys: keys})
		case http.MethodPut:
			// RGW lists the keys by name, not by age.
			keys = append([]adminKey{{AccessKey: "FRESH", SecretKey: "sf"}}, keys...)
			_ = json.NewEncoder(w).Encode(keys)
		case http.MethodDelete:
			keys = slices.DeleteFunc(keys, func(k adminKey) bool { return k.AccessKey == q.Get("access-key") })
		}
	}))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, false)
	// A new key that could not be kept retires nothing: the caller still has the old one.
	lost := errors.New("database away")
	if access, _, err := cc.RotateKey(t.Context(), "proj1", func(string, string) error { return lost }); access != "" || !errors.Is(err, lost) || errors.Is(err, ErrKeyUnsure) || len(keys) != 3 {
		t.Fatalf("the new key was not kept: %q, %v, %+v at the store", access, err, keys)
	}
	keys = keys[1:]
	kept := ""
	access, secret, err := cc.RotateKey(t.Context(), "proj1", func(access, secret string) error {
		if len(keys) != 3 {
			t.Errorf("an old key went before the new one was kept: %+v", keys)
		}
		kept = access + "/" + secret
		return nil
	})
	if err != nil || access != "FRESH" || secret != "sf" || kept != "FRESH/sf" {
		t.Fatalf("rotated to %s/%s, kept %s: %v", access, secret, kept, err)
	}
	if len(keys) != 1 || keys[0].AccessKey != "FRESH" {
		t.Fatalf("keys left at the store: %+v", keys)
	}
}

// A change of an object's metadata copies the object onto itself, and the copy has only the headers it is sent: the ones
// the object has go with it.
func TestCephUpdateObjectKeepsItsHeaders(t *testing.T) {
	keep := map[string]string{"Content-Type": "text/plain", "Cache-Control": "max-age=60", "Content-Disposition": "inline",
		"Content-Encoding": "gzip", "Content-Language": "en"}
	var put http.Header
	missing := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case missing:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodHead:
			for k, v := range keep {
				w.Header().Set(k, v)
			}
		default:
			put = r.Header.Clone()
			_, _ = w.Write([]byte(`<CopyObjectResult><ETag>"e"</ETag></CopyObjectResult>`))
		}
	}))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, true)
	if err := cc.UpdateBucketObject(t.Context(), "bkt", "a%20b.txt", map[string]string{"owner": "x"}); err != nil {
		t.Fatal(err)
	}
	for k, v := range keep {
		if put.Get(k) != v {
			t.Errorf("the copy has %s %q, want %q", k, put.Get(k), v)
		}
	}
	if put.Get("x-amz-meta-owner") != "x" || put.Get("x-amz-copy-source") != "bkt/a%2520b.txt" {
		t.Errorf("the copy: %v", put)
	}
	put, missing = nil, true
	if err := cc.UpdateBucketObject(t.Context(), "bkt", "gone", nil); err == nil || put != nil {
		t.Fatalf("an object that is not there: %v, wrote %v", err, put)
	}
}
