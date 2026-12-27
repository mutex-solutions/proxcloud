package registryfront

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const templateID = "abcdef0123456789abcd"
const templateA = "t/" + projA + "/" + templateID

func (r *rig) templatePass(kind, project, tag, entry string, quota int64) string {
	return r.sign(claims{"access": grant(entry), "proxcloud": portalClaim(kind, project, tag, quota)})
}

func TestTemplateBorder(t *testing.T) {
	r := newRig(t, t.TempDir(), nil)
	r.walk()
	for _, tc := range []struct {
		kind, project, repo, tag, method, path, action string
		status                                         int
	}{
		{"sandbox", projA, templateA, "", "GET", "/manifests/v1", "pull", 200},
		{"build", projA, templateA, "", "HEAD", "/blobs/" + digest, "pull", 200},
		{"build", projA, projA + "/app", "", "GET", "/manifests/v1", "pull", 200},
		{"build", projA, templateA, "v1", "POST", "/blobs/uploads/", "push", 202},
		{"portal", "", templateA, "", "GET", "/tags/list", "pull", 200},
		{"portal", "", templateA, "", "DELETE", "/manifests/v1", "delete", 200},
		{"user", projA, templateA, "", "GET", "/manifests/v1", "pull", 403},
		{"cluster", projA, templateA, "", "GET", "/manifests/v1", "pull", 403},
		{"function", projA, templateA, "", "GET", "/manifests/v1", "pull", 403},
		{"mirror", projA, templateA, "", "GET", "/manifests/v1", "pull", 403},
		{"user", "t", templateA, "", "GET", "/manifests/v1", "pull", 403},
		{"sandbox", projB, templateA, "", "GET", "/manifests/v1", "pull", 401},
		{"build", projB, templateA, "v1", "POST", "/blobs/uploads/", "push", 401},
		{"sandbox", projA, projA + "/app", "", "GET", "/manifests/v1", "pull", 403},
		{"sandbox", projA, templateA + "/extra", "", "GET", "/manifests/v1", "pull", 404},
		{"portal", "", "t/" + projA + "/app", "", "GET", "/manifests/v1", "pull", 404},
		{"sandbox", projA, templateA, "", "POST", "/blobs/uploads/", "push", 403},
		{"build", projA, templateA, "", "POST", "/blobs/uploads/", "push", 403},
		{"portal", "", templateA, "", "POST", "/blobs/uploads/", "push", 403},
		{"portal", "", templateA, "", "PUT", "/manifests/v1", "push", 403},
		{"build", projA, templateA, "v1", "PUT", "/manifests/v2", "push", 403},
		{"build", projA, templateA, digest, "PUT", "/manifests/" + digest, "push", 403},
		{"build", projA, templateA, "v1", "DELETE", "/manifests/v1", "delete", 403},
	} {
		p := r.templatePass(tc.kind, tc.project, tc.tag, tc.repo+":"+tc.action, mib)
		path := "/v2/" + tc.repo + tc.path
		res, body := r.do(tc.method, path, p, nil)
		want := []string(nil)
		if tc.status < 300 {
			want = []string{tc.method + " " + path}
		}
		if got := r.behind.asked(); res.StatusCode != tc.status || !slices.Equal(got, want) {
			t.Errorf("%s %s %s: %d %s, Zot asked %v; want %d %v", tc.kind, tc.method, path, res.StatusCode, body, got, tc.status, want)
		}
	}
}

func TestTemplateTagIsImmutable(t *testing.T) {
	r := newRig(t, t.TempDir(), nil)
	r.walk()
	// Leave room for either manifest, but not a second reservation after the first PUT.
	quota := r.counted(projA) + makes(templateA) + int64(len("second"))
	p := r.templatePass("build", projA, "v1", templateA+":pull,push", quota)
	manifests := "/v2/" + templateA + "/manifests/"
	path := manifests + "v1"
	var current atomic.Pointer[string]
	var writes atomic.Int64
	var missingDigest atomic.Bool
	zot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method == http.MethodHead {
			if d := current.Load(); d == nil || q.URL.Path != path {
				http.NotFound(w, q)
			} else if !missingDigest.Load() {
				w.Header().Set("Docker-Content-Digest", *d)
			}
			return
		}
		if q.URL.RawQuery != "" {
			t.Error("template manifest PUT forwarded query parameters")
		}
		writes.Add(1)
		b, _ := io.ReadAll(q.Body)
		d := fmt.Sprintf("sha256:%x", sha256.Sum256(b))
		current.Store(&d)
		w.Header().Set("Docker-Content-Digest", d)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(zot.Close)
	r.front.zot, _ = url.Parse(zot.URL)
	put := func(body string) *http.Response {
		res, _ := r.do("PUT", path+"?digest-algorithm=sha512&tag=alternate", p, strings.NewReader(body))
		return res
	}
	start, statuses := make(chan struct{}), make(chan int, 2)
	for _, body := range []string{"first", "second"} {
		go func() { <-start; statuses <- put(body).StatusCode }()
	}
	close(start)
	got := []int{<-statuses, <-statuses}
	slices.Sort(got)
	if !slices.Equal(got, []int{201, 409}) {
		t.Fatalf("two concurrent digests for one tag: %v", got)
	}
	winner := "first"
	if *current.Load() == fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("second"))) {
		winner = "second"
	}
	before := r.counted(projA)
	if res := put(winner); res.StatusCode != 201 || res.Header.Get("Docker-Content-Digest") != *current.Load() ||
		res.Header.Get("Location") != manifests+*current.Load() {
		t.Errorf("same digest retry: %d, headers %v", res.StatusCode, res.Header)
	}
	next := r.templatePass("build", projA, "v2", templateA+":pull,push", quota)
	if res, msg := r.do("PUT", manifests+"v2", next, strings.NewReader(winner)); res.StatusCode != 403 || !strings.Contains(msg, "registry quota reached") {
		t.Errorf("new tag at quota: %d %s", res.StatusCode, msg)
	}
	if count := r.counted(projA); writes.Load() != 1 || count != before {
		t.Errorf("extra PUTs or charges: %d PUTs, %d bytes (was %d)", writes.Load(), count, before)
	}
	missingDigest.Store(true)
	if status := put("third").StatusCode; status != 502 {
		t.Errorf("HEAD without a digest: %d", status)
	}
}

func TestTemplatesShareQuotaAndSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	r := newRig(t, dir, nil)
	r.walk()
	const quota = 4 * mib
	ordinary := r.user(projA, projA+"/app:pull,push", quota)
	build := r.templatePass("build", projA, "v1", templateA+":pull,push", quota)
	open := func() string {
		t.Helper()
		res, body := r.do("POST", "/v2/"+templateA+"/blobs/uploads/", build, nil)
		if res.StatusCode != 202 {
			t.Fatalf("template upload opening: %d %s", res.StatusCode, body)
		}
		return res.Header.Get("Location")
	}
	a, b := r.open(projA, ordinary), open()
	initial := r.counted(projA)
	waiting, release := io.Pipe()
	defer func() { _ = release.Close() }()
	first := make(chan int, 1)
	go func() {
		res, _ := r.do("PATCH", a, ordinary, io.MultiReader(bytes.NewReader(make([]byte, 2*mib)), waiting))
		first <- res.StatusCode
	}()
	eventually(t, "ordinary upload is counted while in flight", func() bool { return r.counted(projA) >= initial+2*mib })
	if res, msg := r.do("PATCH", b, build, bytes.NewReader(make([]byte, 2*mib))); res.StatusCode != 403 || !strings.Contains(msg, "registry quota reached") {
		t.Errorf("two 2 MiB uploads must share the 4 MiB quota: %d %s", res.StatusCode, msg)
	}
	_ = release.Close()
	if status := <-first; status != 202 {
		t.Fatalf("ordinary upload: %d", status)
	}
	if res, msg := r.do("PATCH", b, build, bytes.NewReader(make([]byte, mib))); res.StatusCode != 202 {
		t.Fatalf("1 MiB template upload: %d %s", res.StatusCode, msg)
	}
	// Invalid directories are not billed as templates or as a project called t. A second name for the same file counts once.
	if err := os.MkdirAll(filepath.Join(dir, "t", projA, "not-a-template"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "t", projA, "not-a-template", "junk"), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, templateA, uploadsDir, filepath.Base(b)),
		filepath.Join(dir, templateA, "blobs", "sha256", "same-layer")); err != nil {
		t.Fatal(err)
	}
	check := func(r *rig) {
		t.Helper()
		r.walk()
		p := r.templatePass("portal", "", "", "", 0)
		res, body := r.do("GET", "/usage", p, nil)
		var u struct {
			Projects  map[string]int64
			Templates map[string]map[string]int64
		}
		if err := json.Unmarshal([]byte(body), &u); err != nil || res.StatusCode != 200 || len(u.Projects) != 1 ||
			u.Projects[projA] != 3*mib || len(u.Templates) != 1 || len(u.Templates[projA]) != 1 || u.Templates[projA][templateID] != mib {
			t.Fatalf("usage %d %s: %v", res.StatusCode, body, err)
		}
		if res, _ := r.do("POST", "/v2/"+projA+"/app/blobs/uploads/", r.user(projA, projA+"/app:push", 3*mib), nil); res.StatusCode != 403 {
			t.Errorf("template bytes did not count towards ordinary quota: %d", res.StatusCode)
		}
	}
	check(r)
	check(newRig(t, dir, nil))
}
