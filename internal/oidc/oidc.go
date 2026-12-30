// Package oidc builds per-realm OIDC verifiers from the auth.* config
// (Keycloak is the issuer). It only performs issuer discovery and logs the
// outcome; token validation with these verifiers happens in pkg/auth.
package oidc

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/mutex-solutions/proxcloud/internal/config"
)

// Realm pairs a verifier with its config.
type Realm struct {
	Name      string
	IssuerURI string
	ClientID  string
	Verifier  *oidc.IDTokenVerifier
}

// The wait between two tries doubles from retryFirst. While the identity
// provider may still be starting (quickWindow, counted from the start and again
// from every realm found) it stops at retryQuick: a realm is then found a few
// seconds after it answers. After that it goes on to retryMax, the flat interval
// this loop had before, so a realm that is not there costs one request per 30 s.
const (
	retryFirst  = time.Second
	retryQuick  = 4 * time.Second
	quickWindow = 2 * time.Minute
	retryMax    = 30 * time.Second
)

// DiscoverUntilFound attempts JWKS/issuer discovery for each configured realm
// and hands the realms to publish after every try, until each one has a
// verifier or ctx ends. Missing issuer URIs (LOCAL_IDP realms) are skipped.
// Errors are logged, not fatal: discovery may be unreachable before the IdP is
// up, and on a fresh install the realms are often created after this binary
// boots. A realm that was found keeps its verifier and is not asked again.
func DiscoverUntilFound(ctx context.Context, cfg *config.Config, log *slog.Logger, publish func([]Realm)) {
	discoverUntilFound(ctx, cfg, log, publish, time.Now, sleep)
}

func discoverUntilFound(ctx context.Context, cfg *config.Config, log *slog.Logger, publish func([]Realm),
	now func() time.Time, sleep func(context.Context, time.Duration) bool) {
	discoverUntilFoundWithJitter(ctx, cfg, log, publish, now, sleep, replicaJitter)
}

// replicaJitter shortens a wait by up to a fifth, so that replicas started together do not ask together.
func replicaJitter(d time.Duration) time.Duration { return d - rand.N(d/5) }

// discoverUntilFoundWithJitter is discoverUntilFound with the replica-jitter step injected, so tests can hold the
// exact backoff schedule.
func discoverUntilFoundWithJitter(ctx context.Context, cfg *config.Config, log *slog.Logger, publish func([]Realm),
	now func() time.Time, sleep func(context.Context, time.Duration) bool, jitter func(time.Duration) time.Duration) {
	var specs []config.OAuth2Realm
	var realms []Realm
	for _, s := range []struct {
		name  string
		realm config.OAuth2Realm
	}{
		{"main", cfg.Auth.Main},
		{"admin", cfg.Auth.Admin},
		{"admin-api", cfg.Auth.AdminAPI},
	} {
		if s.realm.IssuerURI != "" {
			specs = append(specs, s.realm)
			realms = append(realms, Realm{Name: s.name, IssuerURI: s.realm.IssuerURI, ClientID: s.realm.ClientID})
		}
	}
	lastErr := make([]string, len(realms)) // per realm, the failure already logged
	delay, since := retryFirst, now()
	for {
		missing := false
		// The missing realms are tried in parallel within one pass, bounded by the configured realms (three). Each
		// has its own 10-second request timeout derived from ctx and at most one attempt per pass; a pass waits for
		// every result before it sleeps or publishes, so cancellation stops all of them and no later pass overlaps
		// an earlier attempt of the same realm.
		var wg sync.WaitGroup
		results := make([]struct {
			verifier *oidc.IDTokenVerifier
			err      error
		}, len(realms))
		for i := range realms {
			if realms[i].Verifier != nil {
				continue
			}
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				results[i].verifier, results[i].err = discover(ctx, specs[i])
			}(i)
		}
		wg.Wait()
		for i := range realms {
			if realms[i].Verifier != nil {
				continue
			}
			if err := results[i].err; err != nil {
				missing = true
				// One line per realm each time its error text changes, not one per try.
				if msg := err.Error(); msg != lastErr[i] {
					lastErr[i] = msg
					log.Warn("oidc issuer discovery failed (non-fatal)", "realm", realms[i].Name, "issuer", realms[i].IssuerURI, "err", err)
				}
				continue
			}
			realms[i].Verifier = results[i].verifier
			log.Info("oidc realm discovered", "realm", realms[i].Name, "issuer", realms[i].IssuerURI)
			delay, since = retryFirst, now()
		}
		publish(slices.Clone(realms))
		if !missing {
			return
		}
		if !sleep(ctx, jitter(delay)) {
			return
		}
		ceiling := retryMax
		if now().Sub(since) < quickWindow {
			ceiling = retryQuick
		}
		delay = min(delay*2, ceiling)
	}
}

func discover(ctx context.Context, realm config.OAuth2Realm) (*oidc.IDTokenVerifier, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Fetch metadata from DiscoveryURI when the IdP is reachable under a different
	// URL than the issuer the browser sees (reverse proxy / container network).
	// The token's `iss` is still checked against IssuerURI — go-oidc keeps
	// enforcing it, we only relax WHERE the document is fetched from.
	fetchFrom := realm.IssuerURI
	if realm.DiscoveryURI != "" {
		fetchFrom = realm.DiscoveryURI
		ctx = oidc.InsecureIssuerURLContext(ctx, realm.IssuerURI)
	}
	provider, err := oidc.NewProvider(ctx, fetchFrom)
	if err != nil {
		return nil, err
	}
	// SkipClientIDCheck: Keycloak public-client tokens carry aud=account,
	// not the client id. Issuer+signature+expiry are still enforced. The
	// authorized-party binding (azp == client-id) is enforced in pkg/auth.verifyJWT
	// (azpAllowed) so aud=account tokens keep passing the verifier.
	return provider.Verifier(&oidc.Config{ClientID: realm.ClientID, SkipClientIDCheck: true}), nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
