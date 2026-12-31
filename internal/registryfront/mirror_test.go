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
		if calls.Add(1) == 1 {
			w.WriteHeader(429)
			return
		}
		w.WriteHeader(401)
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
	if res, _ := r.do("GET", path+"v1", user, nil); res.StatusCode != 200 || calls.Load() != 2 {
		t.Error("cached image unavailable after upstream refusal")
	}
	worker.Close()
	if res, _ := r.do("GET", path+"v1", user, nil); res.StatusCode != 200 {
		t.Error("cached image unavailable with worker down")
	}
}

func TestMirrorProbesArePortalOnly(t *testing.T) {
	r := newRig(t, t.TempDir(), nil)
	var calls atomic.Int32
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		calls.Add(1)
		if q.Header.Get("Authorization") != "" {
			t.Error("forwarded portal pass")
		}
		switch q.URL.Path {
		case "/egress":
			w.WriteHeader(204)
		case "/resolve":
			w.Header().Set("Mirror-Checked", "candidate")
		default:
			t.Error(q.URL.Path)
		}
	}))
	defer worker.Close()
	r.front.MirrorURL = worker.URL
	user := r.user(projA, projA+"/app:pull", mib)
	portal := r.sign(claims{"proxcloud": portalClaim("portal", "", "", 0)})
	for path, method := range map[string]string{"/mirror/check": "POST", "/mirror/egress?host=ghcr.io": "GET"} {
		for _, token := range []string{user, portal} {
			res, _ := r.do(method, path, token, strings.NewReader(`{"checkId":"candidate"}`))
			if (res.StatusCode == 204) != (token == portal) {
				t.Errorf("%s: %d", path, res.StatusCode)
			}
		}
	}
	if calls.Load() != 2 {
		t.Error("unexpected worker calls")
	}
}
