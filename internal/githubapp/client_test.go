package githubapp

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Serve the actual outbound requests, including their production host names,
// in memory. No network or credential configuration is needed by these tests.
type fakeGitHub struct{ http.Handler }

func (f fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	return w.Result(), nil
}

func fixture(t *testing.T) (*Client, Config, *http.ServeMux) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	cfg := Config{Builds, 7, "client-id", "build-test", "test-secret", string(keyPEM)}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return time.Unix(1700000000, 0) }
	mux := http.NewServeMux()
	c.http.Transport = fakeGitHub{mux}
	return c, cfg, mux
}

func TestAppIdentityAndConversion(t *testing.T) {
	c, cfg, mux := fixture(t)
	permissions := map[string]string{"contents": "read", "metadata": "read"}
	mux.HandleFunc("GET api.github.com/app", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
		if len(parts) != 3 {
			t.Fatal("missing JWT")
		}
		digest := sha256.Sum256([]byte(strings.Join(parts[:2], ".")))
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		if err := rsa.VerifyPKCS1v15(&c.key.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
			t.Fatal(err)
		}
		data, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims struct {
			Iss      string
			Iat, Exp int64
		}
		if json.Unmarshal(data, &claims) != nil || claims.Iss != cfg.ClientID || claims.Iat != c.now().Unix()-60 || claims.Exp != c.now().Unix()+540 {
			t.Fatal("wrong App identity or lifetime")
		}
		json.NewEncoder(w).Encode(map[string]any{"id": 7, "slug": cfg.Slug, "permissions": permissions})
	})
	mux.HandleFunc("POST api.github.com/app-manifests/one-use/conversions", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"id": 7, "slug": cfg.Slug, "client_id": cfg.ClientID, "client_secret": cfg.ClientSecret, "pem": cfg.PrivateKey, "permissions": permissions})
	})
	if err := c.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	converted, err := c.convert(t.Context(), Builds, "one-use")
	if err != nil || converted != cfg {
		t.Fatal("conversion failed", err)
	}
	data, _ := json.Marshal(converted)
	if strings.Contains(string(data), cfg.ClientSecret) || strings.Contains(string(data), "PRIVATE KEY") {
		t.Fatal("config serialized secrets")
	}
	permissions = map[string]string{"contents": "write", "pull_requests": "write"}
	if err := c.Check(t.Context()); !errors.Is(err, ErrConfig) {
		t.Fatal("write App accepted for builds")
	}
	c.app.Purpose = Agents
	if err := c.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	permissions["workflows"] = "write"
	if err := c.Check(t.Context()); !errors.Is(err, ErrConfig) {
		t.Fatal("unexpected permissions accepted")
	}
	if _, err := c.convert(t.Context(), Agents, "one-use"); !errors.Is(err, ErrConfig) {
		t.Fatal(err)
	}
}

func TestUserSelection(t *testing.T) {
	c, cfg, mux := fixture(t)
	mux.HandleFunc("POST github.com/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		var form map[string]string
		if json.NewDecoder(r.Body).Decode(&form) != nil || form["client_secret"] != cfg.ClientSecret || form["code"] != "code" || r.Header.Get("Accept") != "application/json" {
			t.Fatal("bad exchange")
		}
		io.WriteString(w, `{"access_token":"user-token","token_type":"bearer"}`)
	})
	mux.HandleFunc("GET api.github.com/user", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer user-token" {
			t.Fatal("missing user token")
		}
		io.WriteString(w, `{"id":55}`)
	})
	mux.HandleFunc("GET api.github.com/user/installations", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"total_count":2,"installations":[{"id":17,"app_id":7,"account":{"login":"org"}},{"id":18,"app_id":7,"account":{"login":"other"},"suspended_at":"2023-11-14T22:30:00Z"}]}`)
	})
	count := 2
	mux.HandleFunc("GET api.github.com/user/installations/17/repositories", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer user-token" || r.URL.Query().Get("per_page") != "100" {
			t.Fatal("missing user token or page size")
		}
		fmt.Fprintf(w, `{"total_count":%d,"repositories":[{"id":77,"full_name":"org/example","permissions":{"push":true}},{"id":78,"full_name":"org/read-only","permissions":{"push":false}}]}`, count)
	})
	for _, purpose := range []Purpose{Builds, Agents} {
		c.app.Purpose = purpose
		selection, err := c.Exchange(t.Context(), "code", "https://console.example/github/callback")
		if err != nil || selection.UserID != 55 || len(selection.Installations) != 1 {
			t.Fatal(selection, err)
		}
		repos := selection.Installations[0].Repositories
		if len(repos) != 2 || repos[0].MayPublish != (purpose == Agents) || repos[1].MayPublish {
			t.Fatal(repos)
		}
	}
	for _, count = range []int{3, 1001} {
		selection, err := c.Exchange(t.Context(), "code", "https://console.example/github/callback")
		if !errors.Is(err, ErrIncomplete) || selection.UserID != 0 {
			t.Fatal("partial selection returned")
		}
	}
}

func TestRepoAccess(t *testing.T) {
	c, _, mux := fixture(t)
	repo := Repository{ID: 77, FullName: "org/example"}
	name := repo.FullName
	status := 201
	mux.HandleFunc("POST api.github.com/app/installations/17/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"permissions":{"contents":"read"},"repository_ids":[77]}` {
			t.Fatalf("unexpected scope: %s", body)
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"expires_at":"2023-11-14T22:30:00Z","token":"repo-token","permissions":{"metadata":"read","contents":"read"},"repositories":[{"id":77,"full_name":%q}]}`, name)
	})
	mux.HandleFunc("GET api.github.com/app/installations/17", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"app_id":7,"id":17,"suspended_at":"2023-11-14T22:30:00Z"}`)
	})
	sha := strings.Repeat("a", 40)
	mux.HandleFunc("GET api.github.com/repos/org/example/commits/{ref}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("ref") != "feature/branch" || r.Header.Get("Accept") != "application/vnd.github.sha" || r.Header.Get("Authorization") != "Bearer repo-token" {
			t.Fatal("wrong commit request")
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		io.WriteString(w, sha)
	})
	location := "https://codeload.github.com/org/example/legacy.tar.gz/" + sha + "?token=temporary"
	mux.HandleFunc("GET api.github.com/repos/org/example/tarball/"+sha, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(302)
	})
	mux.HandleFunc("GET api.github.com/repos/org/example/branches", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `[{"name":"main"}]`) })
	mux.HandleFunc("GET api.github.com/repos/org/example/collaborators/member/permission", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"permission":"write"}`) })
	ctx := t.Context()
	a, err := c.Open(ctx, 17, repo)
	if err != nil {
		t.Fatal(err)
	}
	if branches, err := a.Branches(ctx); err != nil || len(branches) != 1 || branches[0] != "main" {
		t.Fatal(branches, err)
	}
	if allowed, err := a.CanPush(ctx, "member"); err != nil || !allowed {
		t.Fatal(err)
	}
	if got, tag, err := a.Head(ctx, "feature/branch", ""); err != nil || got != sha || tag != `"v1"` {
		t.Fatal(got, tag, err)
	}
	if got, tag, err := a.Head(ctx, "feature/branch", `"v1"`); err != nil || got != "" || tag != `"v1"` {
		t.Fatal(got, tag, err)
	}
	if link, err := a.Archive(ctx, sha); err != nil || link != location {
		t.Fatal(err)
	}
	for _, location = range []string{"https://example.org/anything", "http://codeload.github.com/x", "https://user@codeload.github.com/x", "https://codeload.github.com:443/x"} {
		if _, err := a.Archive(ctx, sha); !errors.Is(err, ErrResponse) {
			t.Fatal(err)
		}
	}
	name = "other/example"
	if _, err := c.Open(ctx, 17, repo); !errors.Is(err, ErrRepository) {
		t.Fatal(err)
	}
	status = 403
	if _, err := c.Open(ctx, 17, repo); !errors.Is(err, ErrInstallation) {
		t.Fatal(err)
	}
	status = 422 // the repository was taken out of the installation
	if _, err := c.Open(ctx, 17, repo); !errors.Is(err, ErrRepository) {
		t.Fatal(err)
	}
	c.now = func() time.Time { return a.expires }
	if _, _, err := a.Head(ctx, "main", ""); !errors.Is(err, ErrExpired) {
		t.Fatal(err)
	}
}

func TestBoundedErrors(t *testing.T) {
	c, _, mux := fixture(t)
	mux.HandleFunc("GET api.github.com/app", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, strings.Repeat(" ", maxResponse)+"{}")
	})
	if err := c.Check(t.Context()); !errors.Is(err, ErrResponse) {
		t.Fatal(err)
	}
	mux.HandleFunc("POST api.github.com/app-manifests/hidden/conversions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "17")
		http.Error(w, "hidden", 429)
	})
	_, err := c.convert(t.Context(), Builds, "hidden")
	var status *StatusError
	if !errors.As(err, &status) || status.RetryAfter != 17*time.Second || strings.Contains(err.Error(), "hidden") {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.convert(ctx, Builds, "hidden"); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation ignored")
	}
}

// GitHub answers a secondary rate limit with 403 as well, without a time and with quota left. Only the text tells.
func TestSecondaryRateLimitWaitsAMinute(t *testing.T) {
	c, _, mux := fixture(t)
	var body string
	mux.HandleFunc("GET api.github.com/app", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4000")
		w.WriteHeader(403)
		io.WriteString(w, body)
	})
	for text, want := range map[string]time.Duration{
		`{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`: time.Minute,
		`{"message":"Resource not accessible by integration"}`:                                                    0,
	} {
		body = text
		var status *StatusError
		if err := c.Check(t.Context()); !errors.As(err, &status) || status.Status != 403 || status.RetryAfter != want || strings.Contains(err.Error(), "limit") {
			t.Errorf("%s: %v, wait %v", text, err, status)
		}
	}
}
