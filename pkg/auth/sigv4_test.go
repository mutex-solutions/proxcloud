package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// signV4 is an independent-of-the-verifier test signer following the AWS SigV4 spec steps.
// The live cross-check is `curl --aws-sigv4` (a third implementation); this keeps the
// verifier's parsing/canonicalization honest in-unit.
func signV4(method, path, query, host, amzDate, keyID, secret, region, service string, body []byte) string {
	return signV4Scoped(method, path, query, host, amzDate, amzDate[:8], "host;x-amz-date", keyID, secret, region, service, body)
}

// signV4Scoped signs with the given scope date and signed headers (any of host, x-amz-date, in order).
func signV4Scoped(method, path, query, host, amzDate, scopeDate, signedHeaders, keyID, secret, region, service string, body []byte) string {
	payload := sha256.Sum256(body)
	values := map[string]string{"host": host, "x-amz-date": amzDate}
	var hdrs strings.Builder
	for _, n := range strings.Split(signedHeaders, ";") {
		hdrs.WriteString(n + ":" + values[n] + "\n")
	}
	canonical := strings.Join([]string{
		method, path, query,
		hdrs.String(),
		signedHeaders,
		hex.EncodeToString(payload[:]),
	}, "\n")
	scope := strings.Join([]string{scopeDate, region, service, "aws4_request"}, "/")
	ch := sha256.Sum256([]byte(canonical))
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, hex.EncodeToString(ch[:])}, "\n")
	mac := func(key []byte, s string) []byte {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(s))
		return m.Sum(nil)
	}
	k := mac([]byte("AWS4"+secret), scopeDate)
	k = mac(k, region)
	k = mac(k, service)
	k = mac(k, "aws4_request")
	sig := hex.EncodeToString(mac(k, sts))
	return fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s/%s/%s/aws4_request, SignedHeaders=%s, Signature=%s",
		keyID, scopeDate, region, service, signedHeaders, sig)
}

func TestVerifySigV4(t *testing.T) {
	a := New(slog.Default())
	a.SetHmacLookup(func(_ context.Context, id string) (string, bool) {
		if id == "pkTEST" {
			return "skSECRET", true
		}
		return "", false
	})
	amzDate := time.Now().UTC().Format("20060102T150405Z")
	newReq := func(authz string) (rc bool, keyID string) {
		r := httptest.NewRequest("GET", "http://api.test/admin-api/v1/users?limit=2&email=a%40b.com", nil)
		r.Host = "api.test"
		r.Header.Set("X-Amz-Date", amzDate)
		r.Header.Set("Authorization", authz)
		got, ok := a.verifySigV4(r, authz)
		if !ok {
			return false, ""
		}
		return true, got.SigV4KeyID
	}

	authz := signV4("GET", "/admin-api/v1/users", "email=a%40b.com&limit=2", "api.test", amzDate, "pkTEST", "skSECRET", "us-east-1", "execute-api", nil)
	if ok, key := newReq(authz); !ok || key != "pkTEST" {
		t.Fatalf("valid signature rejected (key=%q)", key)
	}
	// Wrong secret → reject.
	bad := signV4("GET", "/admin-api/v1/users", "email=a%40b.com&limit=2", "api.test", amzDate, "pkTEST", "WRONG", "us-east-1", "execute-api", nil)
	if ok, _ := newReq(bad); ok {
		t.Fatal("tampered signature accepted")
	}
	// Unknown key id → reject.
	unknown := signV4("GET", "/admin-api/v1/users", "email=a%40b.com&limit=2", "api.test", amzDate, "pkNOPE", "skSECRET", "us-east-1", "execute-api", nil)
	if ok, _ := newReq(unknown); ok {
		t.Fatal("unknown key accepted")
	}
	// Stale X-Amz-Date → reject (±5m skew).
	old := time.Now().UTC().Add(-time.Hour).Format("20060102T150405Z")
	staleAuthz := signV4("GET", "/admin-api/v1/users", "email=a%40b.com&limit=2", "api.test", old, "pkTEST", "skSECRET", "us-east-1", "execute-api", nil)
	r := httptest.NewRequest("GET", "http://api.test/admin-api/v1/users?limit=2&email=a%40b.com", nil)
	r.Host = "api.test"
	r.Header.Set("X-Amz-Date", old)
	if _, ok := a.verifySigV4(r, staleAuthz); ok {
		t.Fatal("stale request accepted")
	}
	// Body must be part of the signature.
	bodyAuthz := signV4("POST", "/admin-api/v1/users", "", "api.test", amzDate, "pkTEST", "skSECRET", "us-east-1", "execute-api", []byte(`{"email":"x@y.z"}`))
	pr := httptest.NewRequest("POST", "http://api.test/admin-api/v1/users", strings.NewReader(`{"email":"x@y.z"}`))
	pr.Host = "api.test"
	pr.Header.Set("X-Amz-Date", amzDate)
	if rc, ok := a.verifySigV4(pr, bodyAuthz); !ok || rc.SigV4KeyID != "pkTEST" {
		t.Fatal("valid signed body rejected")
	}
	pr2 := httptest.NewRequest("POST", "http://api.test/admin-api/v1/users", strings.NewReader(`{"email":"TAMPERED"}`))
	pr2.Host = "api.test"
	pr2.Header.Set("X-Amz-Date", amzDate)
	if _, ok := a.verifySigV4(pr2, bodyAuthz); ok {
		t.Fatal("tampered body accepted")
	}
}

// The SigV4 rules the authentication page states: the scope date is the day of X-Amz-Date, and the
// signature covers host and x-amz-date. A request signed with the right secret that breaks one is refused.
func TestVerifySigV4ScopeDateAndSignedHeaders(t *testing.T) {
	a := New(slog.Default())
	a.SetHmacLookup(func(_ context.Context, id string) (string, bool) { return "skSECRET", id == "pkTEST" })
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	otherDay := now.AddDate(0, 0, -1).Format("20060102")
	verify := func(authz string) bool {
		r := httptest.NewRequest("GET", "http://api.test/admin-api/v1/users?limit=2", nil)
		r.Host = "api.test"
		r.Header.Set("X-Amz-Date", amzDate)
		r.Header.Set("Authorization", authz)
		_, ok := a.verifySigV4(r, authz)
		return ok
	}
	for _, c := range []struct {
		name, scopeDate, signedHeaders string
		want                           bool
	}{
		{"scope date of the request's day", amzDate[:8], "host;x-amz-date", true},
		{"scope date of another day", otherDay, "host;x-amz-date", false},
		{"host not signed", amzDate[:8], "x-amz-date", false},
		{"x-amz-date not signed", amzDate[:8], "host", false},
		{"x-forwarded-host signed, host not", amzDate[:8], "x-amz-date;x-forwarded-host", false},
		{"x-amz-date-x signed, x-amz-date not", amzDate[:8], "host;x-amz-date-x", false},
	} {
		authz := signV4Scoped("GET", "/admin-api/v1/users", "limit=2", "api.test", amzDate, c.scopeDate, c.signedHeaders,
			"pkTEST", "skSECRET", "us-east-1", "execute-api", nil)
		if got := verify(authz); got != c.want {
			t.Errorf("%s: accepted=%v, want %v", c.name, got, c.want)
		}
	}
}
