package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// signInRealm is an authenticator with one realm, and a maker of requests that carry a token of it with these claims
// next to the issuer and the client.
func signInRealm(t *testing.T) (a *Authenticator, request func(claims string) *http.Request) {
	t.Helper()
	const issuer = "https://id.example.test/realms/main"
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a = New(slog.New(slog.DiscardHandler))
	a.SetRealms([]Realm{{Name: "main", ClientID: "console", IssuerURI: issuer, Verifier: oidc.NewVerifier(issuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}},
		&oidc.Config{SkipClientIDCheck: true, SupportedSigningAlgs: []string{oidc.ES256}})}})
	return a, func(claims string) *http.Request {
		t.Helper()
		jws, err := signer.Sign(fmt.Appendf(nil, `{"iss":%q,"azp":"console",%s}`, issuer, claims))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := jws.CompactSerialize()
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", "/api/v1/project", nil)
		r.Header.Set("Authorization", "Bearer "+raw)
		return r
	}
}

// A credential that is issued from a sign-in must not outlive it, so the request context has the verified expiry.
func TestSignInExpiry(t *testing.T) {
	a, request := signInRealm(t)
	end := time.Now().Add(12 * time.Minute).Truncate(time.Second)
	issued := time.Now().Truncate(time.Second)
	var r *http.Request
	for _, tc := range []struct {
		name, claim string
		want        time.Time
		groupsAlias string
	}{
		{"present", fmt.Sprintf(`,"auth_time":%d,"idp_groups_alias":"org-1"`, issued.Add(-time.Hour).Unix()), issued.Add(-time.Hour), "org-1"},
		{"absent", "", time.Time{}, ""},
		{"malformed", `,"auth_time":"123","idp_groups_alias":["org-1"]`, time.Time{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r = request(fmt.Sprintf(`"sub":"user","iat":%d,"exp":%d%s`, issued.Unix(), end.Unix(), tc.claim))
			rc, ok := a.authenticate(r)
			if !ok || !rc.SignInExpiry.Equal(end) || !rc.SignInIssuedAt.Equal(issued) || !rc.AuthTime.Equal(tc.want) {
				t.Fatalf("unexpected token times: accepted=%v, context=%+v", ok, rc)
			}
			if rc.IdPGroupsAlias != tc.groupsAlias {
				t.Fatalf("groups alias = %q, want %q", rc.IdPGroupsAlias, tc.groupsAlias)
			}
		})
	}
	// An open stream asks with the same request: the token is good until the guard refuses the session.
	if !a.Accepts(r) {
		t.Fatal("a good token is not accepted")
	}
	a.SetGuard(func(context.Context, *httpx.RequestContext) string { return "refused" })
	if a.Accepts(r) {
		t.Fatal("a refused session is accepted")
	}
}
