package registryfront

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMirrorFront(t *testing.T) {
	r := newRig(t, t.TempDir(), nil)
	r.walk()
	repo := projA + "/mirror/ghcr.io/team/app"
	path := "/v2/" + repo + "/manifests/"
	var calls atomic.Int32
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Header.Get("Authorization") != "" || q.URL.Path != "/resolve" {
			t.Error("unexpected worker request")
		}
		calls.Add(1)
		w.WriteHeader(429)
	}))
	defer worker.Close()
	r.front.MirrorURL = worker.URL
	pass := func(project, kind string, quota int64) string {
		claim := portalClaim(kind, project, "", quota)
		claim["mirrors"] = []string{"ghcr.io"}
		return r.sign(claims{"access": grant(repo + ":pull,push"), "proxcloud": claim})
	}
	user := pass(projA, "user", mib)
	if res, _ := r.do("GET", path+"v1", pass(projB, "user", mib), nil); res.StatusCode != 401 {
		t.Error("project boundary")
	}
	if res, _ := r.do("GET", path+digest, user, nil); res.StatusCode != 200 {
		t.Error("digest fetch")
	}
	if res, _ := r.do("PUT", path+"v1", user, strings.NewReader("{}")); res.StatusCode != 403 {
		t.Error("customer push")
	}
	if res, msg := r.do("PUT", path+"v1", pass(projA, "mirror", 1), strings.NewReader("{}")); res.StatusCode != 403 || !strings.Contains(msg, "quota reached") {
		t.Error("unmetered worker")
	}
	if res, _ := r.do("PUT", path+"v1", pass(projA, "mirror", mib), strings.NewReader("{}")); res.StatusCode != 201 {
		t.Error("worker push")
	}
	if res, _ := r.do("HEAD", path+"v1", pass(projA, "mirror", mib), nil); res.StatusCode != 200 || calls.Load() != 0 {
		t.Error("recursive fetch")
	}
	if res, _ := r.do("GET", path+"v1", user, nil); res.StatusCode != 200 || calls.Load() != 1 {
		t.Error("cached image unavailable on 429")
	}
	worker.Close()
	if res, _ := r.do("GET", path+"v1", user, nil); res.StatusCode != 200 {
		t.Error("cached image unavailable with worker down")
	}
}
