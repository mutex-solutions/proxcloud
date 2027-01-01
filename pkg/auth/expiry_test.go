package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A credential that is issued from a sign-in must not outlive it, so the request context has the verified expiry.
func TestSignInExpiry(t *testing.T) {
	const issuer = "https://id.example.test/realms/main"
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(12 * time.Minute).Truncate(time.Second)
	issued := time.Now().Truncate(time.Second)
	jws, err := signer.Sign(fmt.Appendf(nil, `{"iss":%q,"sub":"user","azp":"console","iat":%d,"exp":%d}`, issuer, issued.Unix(), end.Unix()))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jws.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	a := New(slog.New(slog.DiscardHandler))
	a.SetRealms([]Realm{{Name: "main", ClientID: "console", IssuerURI: issuer, Verifier: oidc.NewVerifier(issuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}},
		&oidc.Config{SkipClientIDCheck: true, SupportedSigningAlgs: []string{oidc.ES256}})}})
	r := httptest.NewRequest("GET", "/api/v1/project", nil)
	r.Header.Set("Authorization", "Bearer "+raw)
	if rc, ok := a.authenticate(r); !ok || !rc.SignInExpiry.Equal(end) || !rc.SignInIssuedAt.Equal(issued) {
		t.Fatalf("signed in %v, %+v", ok, rc)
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
