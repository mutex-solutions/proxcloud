package githubapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPrivateRunnerStatus(t *testing.T) {
	c, _, mux := fixture(t)
	c.app.Purpose = Runners
	proof := RunnerOrganization{"example", 9, 14, 5}
	mux.HandleFunc("GET api.github.com/app/installations/14", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"id":14,"app_id":7,"account":{"type":"Organization","id":9,"login":"example"}}`)
	})
	mux.HandleFunc("POST api.github.com/app/installations/14/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"permissions":{"organization_self_hosted_runners":"read"}}` {
			t.Fatal("unexpected scope")
		}
		w.WriteHeader(201)
		io.WriteString(w, `{"token":"test-only","expires_at":"2023-11-14T23:00:00Z","permissions":{"organization_self_hosted_runners":"read"}}`)
	})
	const path = "GET api.github.com/orgs/example/actions/"
	mux.HandleFunc(path+"runner-groups", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"total_count":1,"runner_groups":[{"id":8,"name":"Default"}]}`)
	})
	public := false
	mux.HandleFunc(path+"runner-groups/8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":8,"name":"Default","inherited":false,"allows_public_repositories":%t}`, public)
	})
	var body string
	code, calls := 200, 0
	mux.HandleFunc(path+"runners/42", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer test-only" {
			t.Fatal("wrong organization detail request")
		}
		w.WriteHeader(code)
		io.WriteString(w, body)
	})
	for _, tc := range []struct {
		json             string
		ok, online, busy bool
	}{
		{`{"id":42,"name":"vm","status":"online","busy":true}`, true, true, true},
		{`{"id":42,"name":"vm","status":"online","busy":false}`, true, true, false},
		{`{"id":42,"name":"vm","status":"offline","busy":false}`, true, false, false},
		{`{"id":43,"name":"vm","status":"online","busy":false}`, false, false, false},
		{`{"id":42,"name":"VM","status":"online","busy":false}`, false, false, false},
		{`{"id":42,"name":"vm","status":"online"}`, false, false, false},
		{`{"id":42,"name":"vm","status":"unknown","busy":false}`, false, false, false},
	} {
		body = tc.json
		status, err := c.PrivateRunnerStatus(t.Context(), proof, "Default", 8, 42, "vm")
		if (err == nil) != tc.ok || status.Online != tc.online || status.Busy != tc.busy {
			t.Fatal("wrong status evidence")
		}
	}
	body = "private provider failure"
	code = 404
	if _, err := c.PrivateRunnerStatus(t.Context(), proof, "Default", 8, 42, "vm"); err == nil || strings.Contains(err.Error(), body) {
		t.Fatal("404 or sensitive response accepted")
	}
	before := calls
	public = true
	if _, err := c.PrivateRunnerStatus(t.Context(), proof, "Default", 8, 42, "vm"); err == nil {
		t.Fatal("public group accepted")
	}
	public = false
	if _, err := c.PrivateRunnerStatus(t.Context(), proof, "Default", 9, 42, "vm"); err == nil {
		t.Fatal("wrong group accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.PrivateRunnerStatus(ctx, proof, "Default", 8, 42, "vm"); !errors.Is(err, context.Canceled) || calls != before {
		t.Fatal("status read after refusal")
	}
}
