package client

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// lockedBucket is a store's S3 side of the bucket b1 with Object Lock: one version a page, which only a delete with the
// governance bypass takes.
type lockedBucket struct {
	t        *testing.T
	versions int
	uploads  int
	gone     bool
}

func (b *lockedBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	w.Header().Set("Content-Type", "application/xml")
	switch {
	case r.Method == http.MethodDelete && q.Has("policy"):
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && q.Has("versions"):
		body := ""
		if b.versions > 0 {
			body = `<Version><Key>k</Key><VersionId>v</VersionId></Version>`
		}
		_, _ = io.WriteString(w, `<ListVersionsResult>`+body+`</ListVersionsResult>`)
	case r.Method == http.MethodPost && q.Has("delete"):
		if r.Header.Get("X-Amz-Bypass-Governance-Retention") != "true" {
			b.t.Error("versions deleted without the governance bypass")
		}
		b.versions--
		_, _ = io.WriteString(w, `<DeleteResult/>`)
	case r.Method == http.MethodGet && q.Has("uploads"):
		body := ""
		if b.uploads > 0 {
			body = `<Upload><Key>k</Key><UploadId>u</UploadId></Upload>`
		}
		_, _ = io.WriteString(w, `<ListMultipartUploadsResult>`+body+`</ListMultipartUploadsResult>`)
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		b.uploads--
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && r.URL.Path == "/b1" && b.versions == 0 && b.uploads == 0:
		b.gone = true
		w.WriteHeader(http.StatusNoContent)
	default:
		b.t.Errorf("unexpected %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusBadRequest)
	}
}

// RGW refuses the purge of a bucket: the project's own key empties it. Without that key the refusal stands.
func TestCephForceDeleteEmptiesALockedBucket(t *testing.T) {
	for _, withKey := range []bool{true, false} {
		b := &lockedBucket{t: t, versions: 3, uploads: 2}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case !strings.HasPrefix(r.URL.Path, "/admin/bucket"):
				b.ServeHTTP(w, r)
			case b.gone:
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodDelete:
				w.WriteHeader(http.StatusForbidden)
			default:
				_, _ = io.WriteString(w, `{"bucket":"b1","owner":"proj1"}`)
			}
		}))
		err := newTestCeph(t, srv.URL, withKey).ForceDeleteBucket(t.Context(), "b1")
		srv.Close()
		if (err == nil) != withKey || b.gone != withKey {
			t.Errorf("project key %t: %v, gone %t", withKey, err, b.gone)
		}
	}
}

// An outage in the forced delete is no refusal: nothing is emptied by hand. And each step of a purge takes the lock of
// the policies again, and with it asks whose bucket it is.
func TestRustFSForceDeleteOfALockedBucket(t *testing.T) {
	for _, c := range []struct {
		name         string
		forced       int
		loseAfter    int // the project loses the bucket's name after so many reads of its policy
		gone, failed bool
	}{
		{name: "refused", forced: http.StatusForbidden, gone: true},
		{name: "outage", forced: http.StatusNotImplemented, failed: true},
		{name: "another project's meanwhile", forced: http.StatusForbidden, loseAfter: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, reads := &lockedBucket{t: t, versions: 3}, 0
			cc := rustfsClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch path := strings.TrimPrefix(r.URL.Path, rustfsAdminPath+"/"); {
				case path == "info-canned-policy":
					reads++
					names := []string{"b1"}
					if c.loseAfter > 0 && reads > c.loseAfter {
						names = nil
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"policy": projectPolicyDoc(names)})
				case path == "add-canned-policy", path == "set-user-or-group-policy":
				case r.Header.Get("x-rustfs-force-delete") != "":
					w.WriteHeader(c.forced)
				default:
					b.ServeHTTP(w, r)
				}
			}))
			err := cc.ForceDeleteBucket(t.Context(), "b1")
			if (err != nil) != c.failed || b.gone != c.gone {
				t.Fatalf("%v, gone %t", err, b.gone)
			}
			if want := map[string]int{"refused": 0, "outage": 3, "another project's meanwhile": 1}[c.name]; b.versions != want {
				t.Fatalf("%d versions left, want %d", b.versions, want)
			}
		})
	}
}
