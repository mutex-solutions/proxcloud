package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
)

// The two OIDC roles of a project namespace. Each has the policy of the CLI
// token with the same rights.
const (
	SignInReader = "reader"
	SignInWriter = "writer"
	// SignInClient is the confidential client of the customer realm.
	SignInClient = "proxcloud-vault"

	signInMount    = "auth/oidc/"
	signInCallback = signInMount + "oidc/callback?"
	signInCLI      = "http://localhost:8250/oidc/callback"
)

var signInPolicies = map[string]string{SignInReader: cliRead, SignInWriter: cliWrite}

// SignIn is the operator's one client for all project namespaces. No request,
// project or provider document supplies any of it. CA is empty for an issuer
// with a publicly trusted certificate.
type SignIn struct{ Issuer, ClientSecret, CA string }

func (SignIn) String() string     { return "[private Vault sign-in client]" }
func (s SignIn) GoString() string { return s.String() }

// signInRole is what OpenBao checks before it gives out a token, and what the
// token is. OpenBao itself checks issuer, audience and authorized party.
// proxcloud_sso proves the scope that maps idp: without it, a login with no idp
// would look like a local one. Only strings can be mapped, so the verified
// email address is a condition.
type signInRole struct {
	Type       string            `json:"role_type"`
	UserClaim  string            `json:"user_claim"`
	Audiences  []string          `json:"bound_audiences"`
	ClaimsType string            `json:"bound_claims_type"`
	Claims     map[string]any    `json:"bound_claims"`
	Mappings   map[string]string `json:"claim_mappings"`
	Redirects  []string          `json:"allowed_redirect_uris"`
	Policies   []string          `json:"token_policies"`
	NoDefault  bool              `json:"token_no_default_policy"`
	TokenType  string            `json:"token_type"`
	TTL        int               `json:"token_ttl"`
	Max        int               `json:"token_max_ttl"`
	HardMax    int               `json:"token_explicit_max_ttl"`
	Period     int               `json:"token_period"`
	Verbose    bool              `json:"verbose_oidc_logging"`
}

// browserCallback uses the name of the installation: its public edge has it too.
func (n Namespace) browserCallback() string {
	u, err := url.Parse(n.client.origin)
	if err != nil {
		return ""
	}
	return "https://" + u.Hostname() + "/ui/vault/auth/oidc/oidc/callback"
}

// PrepareSignIn makes the role hold exactly these subjects, and reads back all
// it wrote. It runs for every sign-in, under the project lock, so there is no
// membership to reconcile later. OpenBao fetches the issuer's discovery
// document when it gets the configuration, and never returns the client secret:
// writing it each time is how a rotated one arrives. Without subjects the role
// is removed: it is never left with an empty claim.
// ponytail: OpenBao takes at most 1000 strings in a request, so a namespace with
// more than about 950 readers has no sign-in; raise the listener's limit then.
func (n Namespace) PrepareSignIn(ctx context.Context, provisioner string, s SignIn, role string, subjects []string) error {
	policy := signInPolicies[role]
	if n.client == nil || n.path == "" || policy == "" || s.Issuer == "" || s.ClientSecret == "" || slices.Contains(subjects, "") {
		return ErrInvalid
	}
	path := signInMount + "role/" + role
	if len(subjects) == 0 {
		if err := n.client.call(ctx, http.MethodDelete, path, n.path, provisioner, nil, nil); err != nil && err != ErrNotFound {
			return err
		}
		if n.client.call(ctx, http.MethodGet, path, n.path, provisioner, nil, nil) != ErrNotFound {
			return ErrUnavailable
		}
		return ErrDenied
	}
	if err := n.checkAuthMount(ctx, provisioner, "oidc", true); err != nil {
		return err
	}
	if err := n.VerifyProjectPolicy(ctx, provisioner, policy); err != nil {
		return err
	}
	config := map[string]any{"oidc_discovery_url": s.Issuer, "oidc_client_id": SignInClient, "oidc_discovery_ca_pem": s.CA, "namespace_in_state": true, "default_role": SignInReader}
	if err := n.writeSignIn(ctx, provisioner, signInMount+"config", config, map[string]any{"oidc_client_secret": s.ClientSecret}); err != nil {
		return err
	}
	return n.writeSignIn(ctx, provisioner, path, signInRole{Type: "oidc", UserClaim: "sub", Audiences: []string{SignInClient}, ClaimsType: "string",
		Claims:    map[string]any{"sub": subjects, "azp": SignInClient, "email_verified": true, "proxcloud_sso": "true"},
		Mappings:  map[string]string{"sub": "sub", "email": "email", "idp": "idp", "proxcloud_sso": "proxcloud_sso"},
		Redirects: []string{n.browserCallback(), signInCLI}, Policies: []string{policy}, NoDefault: true, TokenType: "service",
		TTL: cliMaxSeconds, Max: cliMaxSeconds, HardMax: cliMaxSeconds}, nil)
}

// writeSignIn writes want and hidden, and checks every field of want in the
// answer of a read. hidden is what OpenBao does not return.
func (n Namespace) writeSignIn(ctx context.Context, provisioner, path string, want any, hidden map[string]any) error {
	raw, err := json.Marshal(want)
	var body map[string]any
	if err != nil || json.Unmarshal(raw, &body) != nil {
		return ErrInvalid
	}
	sent := map[string]any{}
	for _, fields := range []map[string]any{body, hidden} {
		for k, v := range fields {
			sent[k] = v
		}
	}
	if err := n.client.call(ctx, http.MethodPost, path, n.path, provisioner, sent, nil); err != nil {
		return err
	}
	var got struct{ Data map[string]any }
	if err := n.client.call(ctx, http.MethodGet, path, n.path, provisioner, nil, &got); err != nil {
		return err
	}
	for k, v := range body {
		a, errA := json.Marshal(v)
		b, errB := json.Marshal(got.Data[k])
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			return ErrConfiguration
		}
	}
	return nil
}

var signInNonce = regexp.MustCompile(`^[A-Za-z0-9_-]{0,128}$`)

// SignInURL starts a sign-in with a role that PrepareSignIn has just made. The
// browser names its namespace in the callback address; OpenBao moves it into
// the state, so that the address stays the one that the realm knows.
func (n Namespace) SignInURL(ctx context.Context, s SignIn, role, redirect, nonce string) (string, error) {
	if n.client == nil || n.path == "" || role != SignInReader && role != SignInWriter || !signInNonce.MatchString(nonce) ||
		redirect != signInCLI && redirect != n.browserCallback() && redirect != n.browserCallback()+"?namespace="+n.path {
		return "", ErrInvalid
	}
	var out struct {
		Data struct {
			URL string `json:"auth_url"`
		}
	}
	if err := n.client.call(ctx, http.MethodPost, signInMount+"oidc/auth_url", n.path, "", map[string]string{"role": role, "redirect_uri": redirect, "client_nonce": nonce}, &out); err != nil {
		return "", err
	}
	// The discovery document names this address. Never send a person to another site.
	issuer, err := url.Parse(s.Issuer)
	got, gotErr := url.Parse(out.Data.URL)
	if err != nil || gotErr != nil || got.Scheme != "https" || got.Host == "" || got.Host != issuer.Host || got.User != nil {
		return "", ErrIdentity
	}
	return out.Data.URL, nil
}
