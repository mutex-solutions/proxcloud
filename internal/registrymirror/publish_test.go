package registrymirror

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

// Change the portal's answer while a blob is being written. The original
// pass still has minutes left; expiry alone cannot fence this publication.
func TestMirrorPublishRechecksJob(t *testing.T) {
	config := []byte(`{"os":"linux","architecture":"amd64"}`)
	image := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"size":%d,"digest":%q},"layers":[]}`, len(config), sum(config)))
	for _, tc := range []struct {
		name    string
		code    int
		version string
		want    int
	}{
		{"unchanged", 200, "one", 200},
		{"draining", 403, "", 503},
		{"replaced", 200, "two", 503},
		{"portal unavailable", 503, "", 503},
		{"another fill rate limited", 429, "", 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := testWorker(t, 0, nil)
			var blob, tag bool
			var jobs, reports int
			w.trusted.Transport = handler(func(out http.ResponseWriter, r *http.Request) {
				if r.URL.Host == "portal.example" {
					var op registry.MirrorOperation
					if err := json.NewDecoder(r.Body).Decode(&op); err != nil || op.Repository != testRepo || op.Tag != "v1" {
						t.Error("wrong job request")
					}
					if op.Report != nil {
						reports++
						return
					}
					jobs++
					job := registry.MirrorJob{Version: "one", Pass: "initial", Expires: time.Now().Add(5 * time.Minute), QuotaBytes: 1 << 20}
					if blob {
						if tc.code != 200 {
							out.WriteHeader(tc.code)
							return
						}
						job.Version, job.Pass = tc.version, "renewed"
					}
					_ = json.NewEncoder(out).Encode(job)
					return
				}
				switch {
				case r.Method == "HEAD":
					out.WriteHeader(404)
				case r.Method == "POST":
					out.Header().Set("Location", r.URL.Path+"upload")
					out.WriteHeader(202)
				case r.Method == "PUT" && r.URL.Query().Get("digest") == sum(config):
					_, _ = io.Copy(io.Discard, r.Body)
					blob = true
					out.WriteHeader(201)
				case r.Method == "PUT" && r.URL.Path == "/v2/"+testRepo+"/manifests/v1":
					tag = true
					if !blob || r.Header.Get("Authorization") != "Bearer renewed" {
						t.Error("published without renewed pass")
					}
					out.Header().Set("Docker-Content-Digest", sum(image))
					out.WriteHeader(201)
				default:
					t.Errorf("unexpected local request %s %s", r.Method, r.URL.Path)
					out.WriteHeader(500)
				}
			})
			w.public.Transport = handler(func(out http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v2/team/app/manifests/v1":
					out.Header().Set("Docker-Content-Digest", sum(image))
				case "/v2/team/app/manifests/" + sum(image):
					_, _ = out.Write(image)
				case "/v2/team/app/blobs/" + sum(config):
					_, _ = out.Write(config)
				default:
					t.Errorf("unexpected source request %s", r.URL.Path)
					out.WriteHeader(500)
				}
			})
			got := resolve(w, testRepo)
			if got != tc.want || !blob || jobs != 2 || tag != (tc.want == 200) {
				t.Errorf("status=%d blob=%t jobs=%d published=%t", got, blob, jobs, tag)
			}
			if tc.want != 200 && (reports != 0 || len(w.paused) != 0 || len(w.fresh) != 0) {
				t.Errorf("stale job polluted mirror state: reports=%d paused=%d fresh=%d", reports, len(w.paused), len(w.fresh))
			}
		})
	}
}

func TestMirrorLoginChangeInvalidatesWorkerState(t *testing.T) {
	for _, status := range []int{200, 404, 401, 429, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			digest := sum([]byte("cached image"))
			w := testWorker(t, 1<<20, func(out http.ResponseWriter, r *http.Request) {
				if r.Method != "HEAD" {
					t.Error("a cache hit must not write")
				}
				out.Header().Set("Docker-Content-Digest", digest)
			})
			req := registry.MirrorRequest{Repository: testRepo, Tag: "v1"}
			old := stamp{version: "old", until: time.Now().Add(time.Minute), status: status, digest: digest}
			if status == 200 || status == 404 {
				w.fresh[req] = old
			} else {
				w.paused["pa/ghcr.io"] = old
			}
			heads := 0
			w.public.Transport = handler(func(out http.ResponseWriter, r *http.Request) {
				heads++
				if r.Method != "HEAD" {
					t.Error("unexpected download")
				}
				out.Header().Set("Docker-Content-Digest", digest)
			})
			for range 2 {
				if got := resolve(w, testRepo); got != 200 {
					t.Fatalf("new login received stale status %d", got)
				}
			}
			if heads != 1 || w.fresh[req].version != "one" {
				t.Fatalf("heads=%d fresh=%+v", heads, w.fresh[req])
			}
		})
	}
}

func TestMirrorPersistedPauseDoesNotBecomeOutage(t *testing.T) {
	for _, status := range []int{401, 429, 503} {
		w := testWorker(t, 1, nil)
		w.public.Transport = handler(func(out http.ResponseWriter, r *http.Request) {
			t.Error("paused mirror contacted the source")
			out.WriteHeader(500)
		})
		w.trusted.Transport = handler(func(out http.ResponseWriter, r *http.Request) { out.WriteHeader(429) })
		if got := resolve(w, testRepo); got != 429 {
			t.Fatalf("no worker state: got %d, want 429", got)
		}
		old := stamp{version: "one", status: status, until: time.Now().Add(time.Minute)}
		w.paused["pa/ghcr.io"] = old
		if got := resolve(w, testRepo); got != status || w.paused["pa/ghcr.io"] != old {
			t.Errorf("paused status=%d, want %d without extending retry", got, status)
		}
	}
}
