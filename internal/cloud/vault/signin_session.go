package vault

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// SignInGrant is the token of a person who signed in at the issuer, with the
// claims that the role copied from the ID token. An empty IdP is a local account.
type SignInGrant struct {
	AppSession
	Subject, Email, IdP string
	Write               bool
}

var (
	signInCode  = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,512}$`)
	signInState = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// FinishSignIn exchanges the code that the issuer gave to the browser. OpenBao
// made the state for one sign-in in the mount of this namespace: it finds it in
// no other one, takes it once and for ten minutes, and compares the nonce. It
// checks signature, issuer, audience and the conditions of the role. The portal
// must record the session and its audit before it gives out the token.
func (n Namespace) FinishSignIn(ctx context.Context, provisioner string, s SignIn, state, code, nonce string) (SignInGrant, error) {
	if n.client == nil || n.path == "" || s.Issuer == "" || !signInState.MatchString(state) || !signInCode.MatchString(code) || !signInNonce.MatchString(nonce) {
		return SignInGrant{}, ErrInvalid
	}
	// The issuer can have changed since the start of this sign-in.
	var config struct {
		Data struct {
			Issuer string `json:"oidc_discovery_url"`
			Client string `json:"oidc_client_id"`
		}
	}
	if err := n.client.call(ctx, http.MethodGet, signInMount+"config", n.path, provisioner, nil, &config); err != nil {
		return SignInGrant{}, err
	}
	if config.Data.Issuer != s.Issuer || config.Data.Client != SignInClient {
		return SignInGrant{}, ErrConfiguration
	}
	query := url.Values{"state": {state}, "code": {code}}
	if nonce != "" {
		query.Set("client_nonce", nonce)
	}
	var grant issuedToken
	if err := n.client.call(ctx, http.MethodGet, signInCallback+query.Encode(), n.path, "", nil, &grant); err != nil {
		return SignInGrant{}, err
	}
	a := grant.Auth
	if !n.client.validToken(a.Token) || a.Token == provisioner {
		return SignInGrant{}, ErrIdentity
	}
	claims := a.Metadata
	policy := signInPolicies[claims["role"]]
	if policy == "" || !grant.matches(n.client, policy, cliMaxSeconds, false) || a.Accessor == provisioner ||
		claims["sub"] == "" || !strings.Contains(claims["email"], "@") || claims["proxcloud_sso"] != "true" {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = n.RevokeAppToken(cleanup, a.Token)
		return SignInGrant{}, ErrIdentity
	}
	return SignInGrant{AppSession{a.Token, a.Accessor, a.TTL}, claims["sub"], claims["email"], claims["idp"], policy == cliWrite}, nil
}
