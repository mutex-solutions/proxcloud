package githubapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestRunnerAppEvidence(t *testing.T) {
	c, cfg, mux := fixture(t)
	cfg.Purpose = Runners
	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}
	for _, p := range []map[string]string{{"contents": "read"}, {runnerPermission: "read"}, {runnerPermission: "write", "members": "read"}, {runnerPermission: "write", "actions": "read"}} {
		if checkPermissions(Runners, p) == nil {
			t.Fatal("excess or wrong permissions")
		}
	}
	if err := checkPermissions(Runners, map[string]string{runnerPermission: "write", "metadata": "read"}); err != nil {
		t.Fatal(err)
	}
	const redirect = "https://console.example.invalid/github/callback"
	ctx := t.Context()
	if _, err := c.ExchangeRunner(ctx, "code", redirect, "example"); err == nil {
		t.Fatal("builds client accepted for runners")
	}
	c.app.Purpose = Runners
	if _, err := c.Exchange(ctx, "code", redirect); err == nil {
		t.Fatal("runners client read repositories")
	}
	if _, err := c.Open(ctx, 12, Repository{ID: 2, FullName: "example/fixture"}); err == nil {
		t.Fatal("runners client opened repository token")
	}
	mux.HandleFunc("POST github.com/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		if json.NewDecoder(r.Body).Decode(&req) != nil || req["code"] != "code" || req["client_id"] != cfg.ClientID || req["redirect_uri"] != redirect || req["scope"] != "" {
			t.Fatal("wrong OAuth exchange")
		}
		io.WriteString(w, `{"access_token":"fixture-user","token_type":"bearer"}`)
	})
	user := func(r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-user" {
			t.Fatal("not user-scoped")
		}
	}
	mux.HandleFunc("GET api.github.com/user", func(w http.ResponseWriter, r *http.Request) { user(r); io.WriteString(w, `{"id":5}`) })
	account, kind, app, status := "example", "Organization", 7, 200
	mux.HandleFunc("GET api.github.com/user/installations", func(w http.ResponseWriter, r *http.Request) {
		user(r)
		fmt.Fprintf(w, `{"total_count":1,"installations":[{"id":14,"app_id":%d,"account":{"id":9,"type":%q,"login":%q}}]}`, app, kind, account)
	})
	mux.HandleFunc("GET api.github.com/orgs/example/actions/runners", func(w http.ResponseWriter, r *http.Request) {
		user(r)
		if r.URL.Query().Get("per_page") != "1" {
			t.Fatal("unbounded sample")
		}
		w.WriteHeader(status)
		io.WriteString(w, `{"total_count":0,"runners":[]}`)
	})
	for _, tc := range []struct {
		desc, org, kind string
		app, status     int
		ok              bool
	}{
		{"admin", "example", "Organization", 7, 200, true}, {"reader", "example", "Organization", 7, 403, false}, {"not visible", "other", "Organization", 7, 200, false}, {"personal", "example", "User", 7, 200, false}, {"wrong app", "example", "Organization", 8, 200, false}, {"unavailable", "example", "Organization", 7, 503, false},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			account, kind, app, status = tc.org, tc.kind, tc.app, tc.status
			proof, err := c.ExchangeRunner(ctx, "code", redirect, "EXAMPLE")
			if tc.ok {
				if err != nil || proof != (RunnerOrganization{"example", 9, 14, 5}) {
					t.Fatal(proof, err)
				}
			} else if err == nil || proof != (RunnerOrganization{}) {
				t.Fatal("failed proof escaped", proof, err)
			}
		})
	}
}

func TestRunnerGroupResolution(t *testing.T) {
	c, _, mux := fixture(t)
	c.app.Purpose = Runners
	proof := RunnerOrganization{"example", 9, 14, 5}
	ownerID, suspended := 9, "null"
	installationStatus, limited := http.StatusOK, false
	mux.HandleFunc("GET api.github.com/app/installations/14", func(w http.ResponseWriter, r *http.Request) {
		if limited {
			w.Header().Set("Retry-After", "60")
		}
		w.WriteHeader(installationStatus)
		fmt.Fprintf(w, `{"id":14,"app_id":7,"account":{"type":"Organization","id":%d,"login":"example"},"suspended_at":%s}`, ownerID, suspended)
	})
	granted := "read"
	mux.HandleFunc("POST api.github.com/app/installations/14/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"permissions":{"organization_self_hosted_runners":"read"}}` || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
			t.Fatal("wrong grant request")
		}
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"token":"fixture-installation","expires_at":"2023-11-14T23:00:00Z","permissions":{"organization_self_hosted_runners":%q}}`, granted)
	})
	list := `{"total_count":1,"runner_groups":[{"id":8,"name":"Default"}]}`
	mux.HandleFunc("GET api.github.com/orgs/example/actions/runner-groups", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-installation" {
			t.Fatal("wrong group lookup principal")
		}
		io.WriteString(w, list)
	})
	var detail string
	detailStatus := http.StatusOK
	mux.HandleFunc("GET api.github.com/orgs/example/actions/runner-groups/8", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-installation" {
			t.Fatal("wrong group detail principal")
		}
		w.WriteHeader(detailStatus)
		io.WriteString(w, detail)
	})
	const private = `{"id":8,"name":"Default","inherited":false,"allows_public_repositories":false}`
	for _, tc := range []struct {
		details string
		ok      bool
	}{{private, true}, {`{"id":8,"name":"Default","inherited":true,"allows_public_repositories":false,"inherited_allows_public_repositories":false}`, true}, {`{"id":8,"name":"Default","inherited":true,"allows_public_repositories":false,"inherited_allows_public_repositories":true}`, false}, {`{"id":8,"name":"Default","inherited":true,"allows_public_repositories":false}`, false}, {`{"id":8,"name":"Default","inherited":false,"allows_public_repositories":true}`, false}, {`{"id":8,"name":"Default","inherited":false}`, false}, {`{"id":8,"name":"Default","allows_public_repositories":false}`, false}, {strings.Replace(private, "Default", "other", 1), false}, {strings.Replace(private, "8", "9", 1), false}} {
		detail = tc.details
		id, err := c.PrivateRunnerGroup(t.Context(), proof, "Default")
		if (err == nil) != tc.ok || ((id == 8) != tc.ok) {
			t.Fatal(tc, id, err)
		}
	}
	detail = `{"id":8,"name":"Default","inherited":false,"allows_public_repositories":true}`
	var public *PublicRunnerGroupError
	if _, err := c.PrivateRunnerGroup(t.Context(), proof, "Default"); !errors.As(err, &public) || public.GroupID != 8 {
		t.Fatal("public group verdict was not definitive", err)
	}
	if _, err := c.RunnerRemovalSDK(t.Context(), proof, 8); err != nil {
		t.Fatal("public group could not be drained", err)
	}
	if _, err := c.RunnerRemovalSDK(t.Context(), proof, 9); err == nil {
		t.Fatal("removal accepted another group")
	}
	detailStatus = http.StatusNotFound
	if _, err := c.PrivateRunnerGroup(t.Context(), proof, "Default"); err == nil || errors.Is(err, ErrRunnerInstallationLost) {
		t.Fatal("group 404 was confused with uninstall", err)
	}
	detailStatus = http.StatusOK
	for _, status := range []int{http.StatusTooManyRequests, http.StatusForbidden, http.StatusServiceUnavailable, http.StatusNotFound} {
		installationStatus = status
		if _, err := c.PrivateRunnerGroup(t.Context(), proof, "Default"); errors.Is(err, ErrRunnerInstallationLost) != (status == http.StatusNotFound) {
			t.Fatal("wrong installation loss classification", status, err)
		}
	}
	limited = true
	if _, err := c.PrivateRunnerGroup(t.Context(), proof, "Default"); errors.Is(err, ErrRunnerInstallationLost) {
		t.Fatal("rate-limited lookup was confused with uninstall", err)
	}
	installationStatus, limited = http.StatusOK, false
	detail = private
	reject := func() {
		t.Helper()
		if id, e := c.PrivateRunnerGroup(t.Context(), proof, "Default"); e == nil || id != 0 {
			t.Fatal("unverified group accepted")
		}
	}
	ownerID = 10
	reject()
	ownerID = 9
	suspended = `"2023-11-14T00:00:00Z"`
	if _, err := c.PrivateRunnerGroup(t.Context(), proof, "Default"); !errors.Is(err, ErrRunnerInstallationLost) {
		t.Fatal("suspension was not a confirmed installation loss", err)
	}
	suspended = "null"
	granted = "write"
	reject()
	granted = "read"
	list = `{"total_count":2,"runner_groups":[{"id":8,"name":"Default"}]}`
	reject()
	list = `{"total_count":2,"runner_groups":[{"id":8,"name":"Default"},{"id":9,"name":"Default"}]}`
	reject()
	c.app.Purpose = Builds
	reject()
}

func TestRunnerInstallationGone(t *testing.T) {
	c, _, mux := fixture(t)
	installation, app := 200, 200
	mux.HandleFunc("GET api.github.com/app/installations/14", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
			t.Fatal("not asked as the App")
		}
		w.WriteHeader(installation)
		io.WriteString(w, `{"id":14,"suspended_at":"2023-11-14T00:00:00Z"}`)
	})
	mux.HandleFunc("GET api.github.com/app", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(app)
		io.WriteString(w, `{"id":7,"slug":"build-test","permissions":{"organization_self_hosted_runners":"write"}}`)
	})
	if gone, err := c.RunnerInstallationGone(t.Context(), 14); gone || err == nil {
		t.Fatal("a builds App answered for runners")
	}
	c.app.Purpose = Runners
	for _, tc := range []struct {
		installation, app int
		gone              bool
	}{{200, 200, false}, {401, 200, false}, {403, 200, false}, {429, 200, false}, {503, 200, false}, {404, 401, false}, {404, 404, false}, {404, 200, true}} {
		installation, app = tc.installation, tc.app
		gone, err := c.RunnerInstallationGone(t.Context(), 14)
		if gone != tc.gone || (err == nil) != (tc.gone || tc.installation == 200) {
			t.Fatal(tc, gone, err)
		}
	}
}
