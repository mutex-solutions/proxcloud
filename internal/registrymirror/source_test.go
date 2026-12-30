package registrymirror

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

func TestMirrorRealmLoginRecipients(t *testing.T) {
	for _, tc := range []struct {
		source, origin, realm string
		allow                 bool
	}{
		{"docker.io", "registry-1.docker.io", "auth.docker.io", true},
		{"ghcr.io", "ghcr.io", "ghcr.io", true},
		{"ghcr.io", "ghcr.io", "auth.docker.io", false},
		{"ghcr.io", "ghcr.io", "auth.ghcr.io", false},
		{"ghcr.io", "redirect.example", "ghcr.io", false},
		{"custom.example", "custom.example", "auth.example", false},
		{"custom.example", "custom.example", "custom.example:444", false},
	} {
		t.Run(tc.source+"-"+tc.realm, func(t *testing.T) {
			w := testWorker(t, 1, nil)
			calls := 0
			w.public.Transport = handler(func(out http.ResponseWriter, r *http.Request) {
				calls++
				if !tc.allow {
					t.Error("contacted unapproved realm")
					return
				}
				if calls == 1 {
					if u, p, _ := r.BasicAuth(); u != "robot" || p != "fake" {
						t.Error("missing login")
					}
					out.Header().Set("Location", "https://other.example/token")
					out.WriteHeader(302)
					return
				}
				if r.Header.Get("Authorization") != "" {
					t.Error("login followed redirect")
				}
				fmt.Fprint(out, `{"token":"short-lived"}`)
			})
			j := copyJob{worker: w, ctx: t.Context(), req: registry.MirrorRequest{Repository: "pa/mirror/" + tc.source + "/team/app", Tag: "v1"}, MirrorJob: registry.MirrorJob{Username: "robot", Password: "fake"}}
			res := &http.Response{Request: httptest.NewRequest("GET", "https://"+tc.origin+"/v2/", nil), Header: make(http.Header)}
			res.Header.Set("WWW-Authenticate", `Bearer realm="https://`+tc.realm+`/token"`)
			code := j.login(res)
			if tc.allow && (code != 200 || calls != 2) || !tc.allow && (code != 401 || calls != 0) {
				t.Fatalf("status %d, calls %d", code, calls)
			}
		})
	}
}

func TestMirrorEgressProbe(t *testing.T) {
	w := testWorker(t, 1, nil)
	calls := 0
	w.public.Transport = handler(func(out http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.String() != "https://registry-1.docker.io/v2/" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected probe")
		}
		out.WriteHeader(401)
	})
	for host, want := range map[string]int{"docker.io": 204, "other.example": 400} {
		out := httptest.NewRecorder()
		w.ServeHTTP(out, httptest.NewRequest("GET", "/egress?host="+host, nil))
		if out.Code != want {
			t.Errorf("%s: %d", host, out.Code)
		}
	}
	if calls != 1 {
		t.Error("expected one ping")
	}
}
