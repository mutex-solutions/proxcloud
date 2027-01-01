package sso

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/sse"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Another request refreshes the rules, or the Keycloak token, and gets no answer. A caller whose time is up is refused then
// and does not wait for that request.
func TestGuardWaitEndsWithTheCaller(t *testing.T) {
	const issuer = "https://id.example.com/realms/customers"
	for name, hold := range map[string]func(*Service) *ctxLock{
		"rules": func(s *Service) *ctxLock { return &s.snap.mu },
		"token": func(s *Service) *ctxLock {
			s.snap.cur, s.snap.load = &snapshot{}, time.Now()
			return &s.kc.mu
		},
	} {
		t.Run(name, func(t *testing.T) {
			kc, err := NewKCAdmin(issuer, "", "proxcloud-idp-admin", "s")
			if err != nil {
				t.Fatal(err)
			}
			s := NewService(nil, kc, nil, nil, nil, nil, nil, nil, nil, nil, Options{MainIssuer: issuer})
			s.unmarked = known("person")
			held := hold(s)
			if err := held.lock(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer held.unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			got := make(chan string, 1)
			go func() {
				got <- s.GuardVault(ctx, &httpx.RequestContext{Sub: "person", Issuer: issuer, Azp: "ui", IdP: "google", SSOScope: true}, "ui")
			}()
			select {
			case code := <-got:
				if code != RefusedUnavailable {
					t.Fatalf("Guard = %q, want %q", code, RefusedUnavailable)
				}
			case <-time.After(2 * time.Second): // less than realmProvider's own limit
				t.Fatal("the guard still waits after its caller's time is up")
			}
		})
	}
}

// An open event stream asks the guard again while another request refreshes the rules. It ends when its API token does.
func TestStreamEndsWhileTheRulesAreRefreshed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const issuer = "https://id.example.com/realms/customers"
		log := slog.New(slog.DiscardHandler)
		s := NewService(nil, nil, nil, nil, nil, nil, nil, nil, nil, log, Options{MainIssuer: issuer})
		s.snap.cur, s.snap.load = &snapshot{}, time.Now()
		s.unmarked = known("person")
		end := time.Now().Add(8 * time.Second) // the check starts at 6 s and may take 5
		pk, sk := "pk"+strings.Repeat("a", 32), "sk"+strings.Repeat("b", 40)
		authn := auth.New(log)
		authn.SetRealms([]auth.Realm{{Name: "main", IssuerURI: issuer}})
		authn.SetClientKeyLookup(func(*http.Request, string) (auth.ClientKey, bool) {
			return auth.ClientKey{SecretHash: auth.HashClientKeySecret(sk), Sub: "person", ExpiresAt: end}, true
		})
		authn.SetGuard(s.Guard)
		pool := sse.NewPool()
		h := sse.NewHandler(pool)
		h.SetAccepted(authn.Accepts)
		r := chi.NewRouter()
		r.Use(authn.Enforce)
		r.Route("/api/v1", h.Routes)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/events/proj1", nil)
		req.Header.Set("Authorization", "Bearer "+pk+"."+sk)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.ServeHTTP(rec, req)
		}()
		time.Sleep(6 * time.Second) // the answer of the opening is no longer fresh
		if pool.Count() != 1 {
			t.Fatalf("no open stream: %d %s", rec.Code, rec.Body)
		}
		if err := s.snap.mu.lock(context.Background()); err != nil { // the refresh of the other request
			t.Fatal(err)
		}
		defer s.snap.mu.unlock()
		pool.Notify(sse.SseData{Type: "cloud_resource", ProjectID: "proj1"})
		<-done
		if late := time.Since(end); late != 0 {
			t.Errorf("the stream ended %s after its token", late)
		}
		if strings.Contains(rec.Body.String(), "cloud_resource") || pool.Count() != 0 {
			t.Errorf("%d subscribers left, sent %q", pool.Count(), rec.Body)
		}
	})
}
