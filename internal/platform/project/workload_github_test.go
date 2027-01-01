package project

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

func githubTestKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func githubTestJWKS(kid string, key *rsa.PrivateKey) jose.JSONWebKeySet {
	return jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{KeyID: kid, Key: key.Public(), Algorithm: string(jose.RS256), Use: "sig"}}}
}

func TestGitHubWorkloadClaims(t *testing.T) {
	key, other := githubTestKey(t), githubTestKey(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(githubTestJWKS("key", key))
	}))
	defer server.Close()
	now := time.Now().Truncate(time.Second)
	h := &Handler{githubIssuer: server.URL, githubJWKSURL: server.URL, githubNow: func() time.Time { return now }}
	rule := workloadRule{workloadRuleView: workloadRuleView{ID: "wi_example", Kind: workloadGitHub, Repository: "Example/Shop", Branch: "main"}}
	claims := map[string]any{"iss": server.URL, "aud": rule.audience(), "repository": "example/shop", "repository_id": "123",
		"sub": "repo:example@123/shop@456:ref:refs/heads/main", "ref_type": "branch", "ref": "refs/heads/main", "event_name": "push",
		"run_id": "99", "exp": now.Add(time.Minute).Unix(), "nbf": now.Unix(), "iat": now.Unix()}
	sign := func(alg jose.SignatureAlgorithm, signingKey any, change map[string]any) string {
		t.Helper()
		payload := maps.Clone(claims)
		maps.Copy(payload, change)
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: signingKey}, (&jose.SignerOptions{}).WithHeader("kid", "key"))
		if err != nil {
			t.Fatal(err)
		}
		proof, err := jwt.Signed(signer).Claims(payload).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return proof
	}
	refused := func(token, reason string) {
		t.Helper()
		_, err := h.verifyGitHub(t.Context(), rule, token)
		var got errProofRefused
		if !errors.As(err, &got) || !strings.Contains(got.reason, reason) {
			t.Errorf("got %v, want refusal containing %q", err, reason)
		}
	}

	// Unrelated inputs must not trigger a fetch even when the cache is cold.
	for _, c := range []struct {
		field, reason string
		value         any
	}{
		{"aud", "another audience", "sts.amazonaws.com"},
		{"aud", "more than one", []string{rule.audience(), "sts.amazonaws.com"}},
		{"iss", "issuer", "https://issuer.example.invalid"},
		{"repository", "another repository", "example/other"},
		{"exp", "expired", now.Add(-time.Second).Unix()},
	} {
		refused(sign(jose.RS256, key, map[string]any{c.field: c.value}), c.reason)
	}
	refused(sign(jose.HS256, []byte(strings.Repeat("x", 32)), nil), "not a signed")
	parts := strings.Split(sign(jose.RS256, key, nil), ".")
	refused("eyJhbGciOiJub25lIiwia2lkIjoia2V5In0."+parts[1]+".", "not a signed")
	refused("garbage", "not a signed")
	if n := requests.Load(); n != 0 {
		t.Fatalf("unrelated tokens triggered %d requests", n)
	}

	refused(sign(jose.RS256, other, nil), "signature")
	for _, c := range []struct {
		field, reason string
		value         any
	}{
		{"ref", "another branch", "refs/heads/release"},
		{"ref_type", "not run on a branch", "tag"}, // Same ref text still cannot pass as a tag.
		{"nbf", "not yet valid", now.Add(31 * time.Second).Unix()},
		{"iat", "issue time", now.Add(31 * time.Second).Unix()},
		{"run_id", "run ID", strings.Repeat("1", 21)},
		{"repository_id", "repository ID", "not-a-number"},
		{"event_name", "not allowed: pull_request", "pull_request"},
		{"event_name", "not allowed: pull_request_target", "pull_request_target"},
		{"event_name", "not allowed: workflow_run", "workflow_run"},
		{"event_name", "not allowed: issue_comment", "issue_comment"},
		{"event_name", "not allowed: another event", "not-in-the-list"},
	} {
		refused(sign(jose.RS256, key, map[string]any{c.field: c.value}), c.reason)
	}
	for field := range claims {
		if field == "sub" { // Not needed and not interpreted.
			continue
		}
		refused(sign(jose.RS256, key, map[string]any{field: nil}), "")
	}
	for _, change := range []map[string]any{
		nil,
		{"sub": "customized-by-the-repository", "event_name": "workflow_dispatch", "aud": []string{rule.audience()}},
		{"sub": nil, "event_name": "schedule", "nbf": now.Add(30 * time.Second).Unix(), "iat": now.Add(30 * time.Second).Unix()},
	} {
		got, err := h.verifyGitHub(t.Context(), rule, sign(jose.RS256, key, change))
		if err != nil || got != (proof{Name: "run 99", RepositoryID: "123"}) {
			t.Errorf("valid claims: %+v, %v", got, err)
		}
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("known keys triggered %d requests, want 1", n)
	}
}

func TestGitHubKeyCache(t *testing.T) {
	key := githubTestKey(t)
	var requests atomic.Int32
	var reply atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if body, _ := reply.Load().(string); body != "" {
			_, _ = io.WriteString(w, body)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	now := time.Now()
	h := &Handler{githubJWKSURL: server.URL, githubNow: func() time.Time { return now }}
	get := func(kid string, want error) {
		t.Helper()
		k, err := h.githubKey(t.Context(), kid)
		if !errors.Is(err, want) || (k != nil) != (want == nil) {
			t.Errorf("key %q: got key %t and %v, want %v", kid, k != nil, err, want)
		}
	}
	get("old", errGitHubKeys)
	get("old", errGitHubKeys)
	if n := requests.Load(); n != 1 {
		t.Fatalf("startup failure triggered %d requests, want 1", n)
	}
	set := func(id string) {
		t.Helper()
		body, err := json.Marshal(githubTestJWKS(id, key))
		if err != nil {
			t.Fatal(err)
		}
		reply.Store(string(body))
	}
	set("old")
	now = now.Add(time.Minute)
	get("old", nil)
	for i := range 50 {
		get(fmt.Sprintf("missing-%d", i), errProofRefused{"GitHub does not publish this signing key."})
	}
	if requests.Load() != 2 {
		t.Fatal("unknown keys caused a refresh of a fresh list")
	}
	set("new")
	now = now.Add(time.Minute)
	get("new", nil)
	get("old", errProofRefused{"GitHub does not publish this signing key."})
	if requests.Load() != 3 {
		t.Fatal("rotation did not refresh once")
	}

	fetched := now
	reply.Store("")
	now = now.Add(time.Hour - time.Second)
	get("new", nil)
	if requests.Load() != 3 {
		t.Fatal("a known key younger than an hour caused a refresh")
	}
	now = now.Add(time.Second)
	get("new", nil)
	get("unknown", errGitHubKeys)
	if requests.Load() != 4 {
		t.Fatal("refresh failure did not preserve the retry limit")
	}
	now = fetched.Add(24*time.Hour - time.Second)
	get("new", nil)
	now = now.Add(time.Second)
	get("new", errGitHubKeys)
}

func TestGitHubKeyRefreshSurvivesCallerCancellation(t *testing.T) {
	key := githubTestKey(t)
	started, send := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-send:
			_ = json.NewEncoder(w).Encode(githubTestJWKS("key", key))
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	h := &Handler{githubJWKSURL: server.URL}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := h.githubKey(ctx, "key")
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("fetch did not start: %v", err)
	}
	cancel()
	close(send)
	if err := <-result; err != nil {
		t.Errorf("cancellation stopped shared refresh: %v", err)
	}
	if _, err := h.githubKey(t.Context(), "key"); err != nil {
		t.Errorf("next caller could not use cache: %v", err)
	}
}
