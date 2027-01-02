package client

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// The settings of a bucket come from several reads. What a bucket does not have, and what a store does not offer, is an
// empty part; a part whose read failed is named, and the other parts stay.
func TestBucketSettingsNameWhatCouldNotBeRead(t *testing.T) {
	absent := map[string]string{"versioning": "", "cors": "NoSuchCORSConfiguration", "tagging": "NoSuchTagSet", "policy": "NoSuchBucketPolicy", "acl": "NoSuchKey",
		"website": "NoSuchWebsiteConfiguration", "object-lock": "ObjectLockConfigurationNotFoundError", "lifecycle": "NoSuchLifecycleConfiguration"}
	failing := []string{}
	refusal, status := "AccessDenied", http.StatusForbidden
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fail := func(status int, code string) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "<Error><Code>"+code+"</Code></Error>")
		}
		if r.URL.Path == "/bucket" || strings.Contains(r.URL.Path, "/quota/") {
			if slices.Contains(failing, "admin") {
				fail(http.StatusForbidden, "AccessDenied")
				return
			}
			_, _ = io.WriteString(w, `{"owner":"pc-p1","bucket_quota":{"enabled":true,"max_size":5,"max_objects":-1},"quota":5}`)
			return
		}
		for part, code := range absent {
			switch {
			case !r.URL.Query().Has(part):
			case slices.Contains(failing, part):
				fail(status, refusal)
				return
			case part == "versioning":
				_, _ = io.WriteString(w, `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`)
				return
			default:
				fail(http.StatusNotFound, code)
				return
			}
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL)
		fail(http.StatusNotFound, "NoSuchKey")
	}))
	defer store.Close()
	cfg := ObjectStoreConfig{S3Endpoint: store.URL, AdminURL: store.URL, Region: "r1", AdminAccessKey: "a", AdminSecretKey: "s",
		ProjectAccessKey: "p", ProjectSecretKey: "s", RGWUID: "pc-p1"}
	for name, open := range map[string]func() (*Client, error){
		"ceph":   func() (*Client, error) { return NewCephS3(t.Context(), cfg) },
		"rustfs": func() (*Client, error) { return NewRustFS(t.Context(), cfg) },
	} {
		cc, err := open()
		if err != nil {
			t.Fatal(err)
		}
		read := func(parts ...string) *BucketSettings {
			t.Helper()
			failing = parts
			s, err := cc.GetBucketSettings(t.Context(), "b1")
			if err != nil {
				t.Fatalf("%s, %v fail: %v", name, parts, err)
			}
			return s
		}
		if s := read(); len(s.Unread) != 0 || s.Versioning != "Enabled" || s.Quota.MaxSize != 5 {
			t.Errorf("%s: a bucket without configuration: %+v", name, s)
		}
		if s := read("cors"); !slices.Equal(s.Unread, []string{"cors"}) || s.Versioning != "Enabled" || s.Quota.MaxSize != 5 {
			t.Errorf("%s: one part failed: %+v", name, s)
		}
		want := []string{"versioning", "cors", "tags", "grants", "policyJson", "website", "quota"}
		if name == "rustfs" {
			want = slices.DeleteFunc(want, func(p string) bool { return p == "website" }) // it has none
		}
		if s := read("versioning", "cors", "tagging", "policy", "admin"); !slices.Equal(s.Unread, want) {
			t.Errorf("%s: %v could not be read, want %v", name, s.Unread, want)
		}
		refusal, status = "NotImplemented", http.StatusNotImplemented
		if s := read("versioning", "cors", "tagging"); len(s.Unread) != 0 {
			t.Errorf("%s: what the store does not offer counts as unread: %v", name, s.Unread)
		}
		refusal, status = "AccessDenied", http.StatusForbidden
	}
}
