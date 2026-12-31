package registrymirror

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

type handler func(http.ResponseWriter, *http.Request)

func (h handler) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h(w, r)
	res := w.Result()
	res.Request = r
	return res, nil
}

func resolve(w *Worker, repo string) int {
	b, _ := json.Marshal(registry.MirrorRequest{Repository: repo, Tag: "v1"})
	out := httptest.NewRecorder()
	w.ServeHTTP(out, httptest.NewRequest("POST", "/resolve", bytes.NewReader(b)))
	return out.Code
}

const testRepo = "pa/mirror/ghcr.io/team/app"

func testWorker(t *testing.T, quota int64, dest handler) *Worker {
	t.Helper()
	key := strings.Repeat("k", 32)
	w, err := New(t.Context(), "cache.example", "https://portal.example", key)
	if err != nil {
		t.Fatal(err)
	}
	w.trusted.Transport = handler(func(out http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "portal.example" {
			if user, k, _ := r.BasicAuth(); user != "registry-mirror" || k != key || r.Header.Get("X-Registry-Host") != "cache.example" {
				t.Error("worker authentication missing")
			}
			var op registry.MirrorOperation
			if err := json.NewDecoder(r.Body).Decode(&op); err != nil {
				t.Error(err)
			}
			if op.Report != nil {
				return
			}
			if op.CheckID != "" {
				_ = json.NewEncoder(out).Encode(registry.MirrorJob{Version: op.CheckID, Username: "robot", Password: "test-login"})
				return
			}
			_ = json.NewEncoder(out).Encode(registry.MirrorJob{Version: "one", Pass: "job", QuotaBytes: quota, Expires: time.Now().Add(time.Minute), Username: "robot", Password: "test-login"})
			return
		}
		if r.URL.Host != "cache.example" || r.Header.Get("Authorization") != "Bearer job" {
			t.Error("wrong destination or pass")
		}
		dest(out, r)
	})
	return w
}

func TestMirrorCopy(t *testing.T) {
	config := []byte(`{"os":"linux","architecture":"amd64"}`)
	layer := []byte("compressed layer")
	image := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"size":%d,"digest":%q},"layers":[{"size":%d,"digest":%q}]}`, len(config), sum(config), len(layer), sum(layer)))
	index := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"platform":{"os":"linux","architecture":"arm64"}},{"platform":{"os":"linux","architecture":"amd64"},"size":%d,"digest":%q}]}`, len(image), sum(image)))
	for _, tc := range []struct {
		name  string
		quota int64
		fail  int
		want  int
	}{{"success", 1 << 20, 0, 200}, {"budget", 100, 0, 403}, {"front full", 1 << 20, 403, 403}, {"rate limited", 1 << 20, 429, 429}, {"login refused", 1 << 20, 401, 401}, {"bad digest", 1 << 20, 502, 502}} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var writes []string
			var heads atomic.Int32
			w := testWorker(t, tc.quota, func(out http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				path := strings.TrimPrefix(r.URL.Path, "/v2/"+testRepo+"/")
				switch r.Method {
				case "HEAD":
					if path == "manifests/v1" && len(writes) == 4 {
						out.Header().Set("Docker-Content-Digest", sum(index))
						return
					}
					out.WriteHeader(404)
				case "POST":
					out.Header().Set("Location", r.URL.Path+"upload")
					out.WriteHeader(202)
				case "PUT":
					if tc.fail == 403 {
						out.WriteHeader(403)
						return
					}
					b, _ := io.ReadAll(r.Body)
					if strings.HasPrefix(path, "blobs/") && r.URL.Query().Get("digest") != sum(b) {
						t.Error("blob digest changed")
					}
					writes = append(writes, sum(b))
					out.Header().Set("Docker-Content-Digest", sum(b))
					out.WriteHeader(201)
				default:
					t.Errorf("unexpected method %s", r.Method)
				}
			})
			w.public.Transport = handler(func(out http.ResponseWriter, r *http.Request) {
				if r.URL.Host == "ghcr.io" && r.URL.Path == "/token" {
					u, p, _ := r.BasicAuth()
					if u != "robot" || p != "test-login" || r.URL.Query().Get("scope") != "repository:team/app:pull" {
						t.Error("wrong login or scope")
					}
					if tc.fail == 401 {
						out.WriteHeader(401)
						return
					}
					fmt.Fprint(out, `{"token":"pull"}`)
					return
				}
				if r.URL.Host == "cdn.example" {
					if r.Header.Get("Authorization") != "" {
						t.Error("authorization followed redirect")
					}
					out.Write(layer)
					return
				}
				if r.URL.Host != "ghcr.io" {
					t.Errorf("unexpected host %s", r.URL.Host)
				}
				if r.Header.Get("Authorization") != "Bearer pull" {
					out.Header().Set("WWW-Authenticate", `Bearer realm="https://ghcr.io/token",service="ghcr.io"`)
					out.WriteHeader(401)
					return
				}
				switch strings.TrimPrefix(r.URL.Path, "/v2/team/app/") {
				case "manifests/v1":
					heads.Add(1)
					if tc.fail == 429 {
						out.Header().Set("Retry-After", "120")
						out.WriteHeader(429)
						return
					}
					out.Header().Set("Docker-Content-Digest", sum(index))
				case "manifests/" + sum(index):
					out.Write(index)
				case "manifests/" + sum(image):
					out.Write(image)
				case "blobs/" + sum(config):
					if tc.fail == 502 {
						out.Write([]byte("invalid"))
						return
					}
					out.Write(config)
				case "blobs/" + sum(layer):
					out.Header().Set("Location", "https://cdn.example/layer")
					out.WriteHeader(307)
				default:
					t.Errorf("unexpected upstream path %s", r.URL.Path)
					out.WriteHeader(404)
				}
			})
			if tc.want == 200 {
				var wg sync.WaitGroup
				for range 16 {
					wg.Go(func() {
						if got := resolve(w, testRepo); got != 200 {
							t.Errorf("resolve: %d", got)
						}
					})
				}
				wg.Wait()
				if got := resolve(w, testRepo); got != 200 || heads.Load() != 1 {
					t.Errorf("warm cache: %d, %d checks", got, heads.Load())
				}
				if want := strings.Join([]string{sum(config), sum(layer), sum(image), sum(index)}, ","); strings.Join(writes, ",") != want {
					t.Errorf("writes: %v", writes)
				}
			} else {
				if got := resolve(w, testRepo); got != tc.want {
					t.Errorf("resolve: %d, want %d", got, tc.want)
				}
				if len(writes) != 0 {
					t.Error("wrote an invalid image")
				}
				if tc.fail == 429 {
					if got := resolve(w, testRepo); got != 429 || heads.Load() != 1 || time.Until(w.paused["pa/ghcr.io"].until) < time.Minute {
						t.Error("did not respect Retry-After")
					}
				}
			}
		})
	}
}

func TestMirrorBoundaries(t *testing.T) {
	for _, raw := range []string{"https://user@ghcr.io/", "http://ghcr.io/", "https://ghcr.io:444/", "https://10.0.0.1/"} {
		u, _ := url.Parse(raw)
		if publicURL(u) {
			t.Error(raw)
		}
	}
	for _, address := range []string{"127.0.0.1:443", "[::1]:443", "192.168.1.1:443", "8.8.8.8:80"} {
		if allowDial("tcp", address, nil) == nil {
			t.Error(address)
		}
	}
	w := testWorker(t, 1, nil)
	w.projects["pa"] = 2
	if resolve(w, testRepo) != 429 || resolve(w, "pa/mirror/ghcr.io/../app") != 400 {
		t.Error("project cap or invalid repository")
	}
	for i := range 8 {
		w.running[registry.MirrorRequest{Tag: fmt.Sprint(i)}] = &call{}
	}
	if resolve(w, "pb/mirror/ghcr.io/team/app") != 429 {
		t.Error("site cap")
	}
}

func TestMirrorCheckDoesNotWrite(t *testing.T) {
	for _, status := range []int{200, 401, 403, 404} {
		w := testWorker(t, 0, func(http.ResponseWriter, *http.Request) { t.Error("a check used the cache") })
		w.public.Transport = handler(func(out http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v2/team/app/manifests/v1" || r.Method != "HEAD" {
				t.Error("unexpected request")
			}
			if u, p, ok := r.BasicAuth(); !ok {
				out.Header().Set("WWW-Authenticate", `Basic realm="ghcr.io"`)
				out.WriteHeader(401)
				return
			} else if u != "robot" || p != "test-login" {
				t.Error("wrong candidate login")
			}
			out.Header().Set("Docker-Content-Digest", sum([]byte("manifest")))
			out.WriteHeader(status)
		})
		b, _ := json.Marshal(registry.MirrorRequest{Repository: testRepo, Tag: "v1", CheckID: "trial"})
		out := httptest.NewRecorder()
		w.ServeHTTP(out, httptest.NewRequest("POST", "/resolve", bytes.NewReader(b)))
		if (status == 200) != (out.Code == 200 && out.Header().Get("Mirror-Checked") == "trial") || len(w.fresh) != 0 || len(w.paused) != 0 {
			t.Errorf("check status %d: %d", status, out.Code)
		}
	}
}
