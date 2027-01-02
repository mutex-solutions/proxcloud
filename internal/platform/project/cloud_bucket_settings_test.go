package project

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
)

func TestBucketNameErr(t *testing.T) {
	for _, ok := range []string{"abc", "my-bucket", "logs.2026", "a1-b2.c3", "pcp-b-0123456789abcdef"} {
		if bucketNameErr(ok) != nil {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "ab", "My_Bucket", "my bucket", "-start", "end-", "a..b", "10.0.0.1", "UPPER", "x" + string(make([]byte, 63))} {
		if bucketNameErr(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestGrantPermissionErr(t *testing.T) {
	for _, ok := range []string{"READ", "READ_WRITE", "FULL"} {
		if grantPermissionErr(ok) != nil {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "read", "WRITE", "ADMIN"} {
		if grantPermissionErr(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestObjectNameErr(t *testing.T) {
	for _, ok := range []string{"a", "/etc/passwd", "a b+c.txt", "Übersicht/日本 🎉.pdf", "a..b/.hidden/...", "x;filename=y.exe", strings.Repeat("n", 1024)} {
		if err := objectNameErr(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "../b/secret.txt", "a/./b", "a/..", "x\r\nSet-Cookie: evil=1", "a\x00", "a\x7f", "\xff", strings.Repeat("ü", 513)} {
		if err := objectNameErr(bad); err == nil || err.Status != http.StatusBadRequest {
			t.Errorf("%q: %v, want a 400", bad, err)
		}
	}
}

// What the store or its client refuses because of the request is the caller's 4xx with the reason, never "internal.error".
// A refusal of the project's own key stays an internal error: nothing the caller sent is wrong.
func TestFailBucketFeature(t *testing.T) {
	var status int
	var code, message string
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "<Error><Code>"+code+"</Code><Message>"+message+"</Message></Error>")
	}))
	defer store.Close()
	cfg := client.ObjectStoreConfig{S3Endpoint: store.URL, AdminURL: store.URL, Region: "r1", AdminAccessKey: "a", AdminSecretKey: "s",
		ProjectAccessKey: "p", ProjectSecretKey: "s", RGWUID: "pc-p1"}
	ceph, err := client.NewCephS3(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	rustfs, err := client.NewRustFS(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	answer := func(err error) (int, string) {
		w := httptest.NewRecorder()
		(&Handler{}).failBucketFeature(w, err)
		return w.Code, w.Body.String()
	}
	for _, tc := range []struct {
		status        int
		code, message string
		want          int
		text          string
	}{
		{400, "InvalidRequest", "Bucket quota exceeded. Current usage: 3 bytes, limit: 3 bytes", 409, "limit"},
		{403, "QuotaExceeded", "", 409, "limit"},
		{400, "KeyTooLongError", "Your key is too long", 400, "Your key is too long"},
		{400, "InvalidArgument", "", 400, "InvalidArgument"},
		{404, "NoSuchKey", "", 404, "no object of this name"},
		{404, "NoSuchBucket", "", 404, "NoSuchBucket"},
		{403, "AccessDenied", "", 403, "AccessDenied"},
		{412, "PreconditionFailed", "", 400, "PreconditionFailed"},
		{403, "InvalidAccessKeyId", "", 409, "Rotate the project's S3 key"},
		{403, "SignatureDoesNotMatch", "", 409, "Rotate the project's S3 key"},
		{403, "RequestTimeTooSkewed", "", 500, "internal.error"},
		{501, "NotImplemented", "", 500, "internal.error"},
	} {
		status, code, message = tc.status, tc.code, tc.message
		for name, cc := range map[string]*client.Client{"ceph": ceph, "rustfs": rustfs} {
			got, body := answer(cc.UploadBucketObject(t.Context(), "b1", "a", "", 1, strings.NewReader("x")))
			if got != tc.want || !strings.Contains(body, tc.text) {
				t.Errorf("%s, store %d %s: %d %s, want %d with %q", name, tc.status, tc.code, got, body, tc.want, tc.text)
			}
		}
	}
	if got, body := answer(fmt.Errorf("%w: cut", client.ErrKeyUnsure)); got != http.StatusServiceUnavailable || !strings.Contains(body, "Rotate the key once more") {
		t.Errorf("a rotation that was cut: %d %s", got, body)
	}
	status, code = 500, "MustNotBeAsked"
	for name, cc := range map[string]*client.Client{"ceph": ceph, "rustfs": rustfs} {
		for text, err := range map[string]error{
			"COMPLIANCE":    cc.SetObjectLockDefaults(t.Context(), "b1", "COMPLIANCE", 1),
			"NONSENSE":      cc.SetObjectLockDefaults(t.Context(), "b1", "NONSENSE", 1),
			"days":          cc.SetObjectLockDefaults(t.Context(), "b1", "GOVERNANCE", 0),
			"lifecycle":     cc.SetBucketLifecycle(t.Context(), "b1", []client.LifecycleRule{{Enabled: true}}),
			"maxSizeBytes":  cc.SetBucketQuota(t.Context(), "b1", -1, 0, true),
			"enabled false": cc.SetBucketQuota(t.Context(), "b1", 0, 0, true),
			"maxObjects":    cc.SetBucketQuota(t.Context(), "b1", 1<<30, -5, true),
		} {
			if got, body := answer(err); got != http.StatusBadRequest || !strings.Contains(body, text) {
				t.Errorf("%s, %s: %d %s, want a 400 that names it", name, text, got, body)
			}
		}
	}
}
