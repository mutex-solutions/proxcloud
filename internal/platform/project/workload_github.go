package project

import (
	"cmp"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	githubActionsIssuer = "https://token.actions.githubusercontent.com"
	githubKeyLifetime   = time.Hour
	githubKeyRetry      = time.Minute
	githubKeyMaxAge     = 24 * time.Hour
	githubKeyTimeout    = 10 * time.Second
	githubKeyBytes      = 1 << 20
)

var errGitHubKeys = errors.New("cannot read the GitHub Actions verification keys")

// Every GitHub rule on this API replica shares one cache; no request is made at startup.
type githubKeyCache struct {
	mu                   sync.Mutex
	keys                 jose.JSONWebKeySet
	fetchedAt, attempted time.Time
}

func (h *Handler) githubTime() time.Time {
	if h.githubNow != nil {
		return h.githubNow()
	}
	return time.Now()
}

func (c *githubKeyCache) key(kid string) *rsa.PublicKey {
	for _, jwk := range c.keys.Key(kid) {
		if key, ok := jwk.Key.(*rsa.PublicKey); ok && (jwk.Algorithm == "" || jwk.Algorithm == string(jose.RS256)) && (jwk.Use == "" || jwk.Use == "sig") {
			return key
		}
	}
	return nil
}

func (h *Handler) githubKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	c := &h.githubKeys
	c.mu.Lock()
	defer c.mu.Unlock()
	now := h.githubTime()
	if key := c.key(kid); key != nil && now.Sub(c.fetchedAt) < githubKeyLifetime {
		return key, nil
	}
	if c.attempted.IsZero() || now.Sub(c.attempted) >= githubKeyRetry {
		keys, err := h.fetchGitHubKeys(ctx)
		now = h.githubTime()
		c.attempted = now
		if err == nil {
			c.keys, c.fetchedAt = keys, now
		}
	}
	if key := c.key(kid); key != nil && now.Sub(c.fetchedAt) < githubKeyMaxAge {
		return key, nil
	}
	if now.Sub(c.fetchedAt) < githubKeyRetry {
		return nil, errProofRefused{"GitHub does not publish this signing key."}
	}
	return nil, errGitHubKeys
}

func (h *Handler) fetchGitHubKeys(ctx context.Context) (jose.JSONWebKeySet, error) {
	// Disconnecting a caller must not turn a shared refresh into an outage.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), githubKeyTimeout)
	defer cancel()
	var keys jose.JSONWebKeySet
	address := cmp.Or(h.githubJWKSURL, githubActionsIssuer+"/.well-known/jwks")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return keys, errGitHubKeys
	}
	// Default transport honors the process proxy. Only the fixed key endpoint may answer.
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return keys, errGitHubKeys
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return keys, errGitHubKeys
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, githubKeyBytes+1))
	if err != nil || len(body) > githubKeyBytes || json.Unmarshal(body, &keys) != nil || keys.Keys == nil {
		return keys, errGitHubKeys
	}
	return keys, nil
}

var githubTokenIDRe = regexp.MustCompile(`^[0-9]{1,20}$`)

// GitHub's subject is customizable. Match the individual claims instead.
type githubWorkloadClaims struct {
	Issuer       string           `json:"iss"`
	Audience     jwt.Audience     `json:"aud"`
	Expiry       *jwt.NumericDate `json:"exp"`
	NotBefore    *jwt.NumericDate `json:"nbf"`
	IssuedAt     *jwt.NumericDate `json:"iat"`
	Repository   string           `json:"repository"`
	RepositoryID string           `json:"repository_id"`
	RefType      string           `json:"ref_type"`
	Ref          string           `json:"ref"`
	Event        string           `json:"event_name"`
	RunID        string           `json:"run_id"`
}

func (h *Handler) verifyGitHub(ctx context.Context, rule workloadRule, token string) (proof, error) {
	refuse := func(reason string) (proof, error) { return proof{}, errProofRefused{reason} }
	var claims githubWorkloadClaims
	signed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil || len(signed.Headers) != 1 || signed.Headers[0].KeyID == "" || signed.UnsafeClaimsWithoutVerification(&claims) != nil {
		return refuse("The token is not a signed GitHub Actions token.")
	}
	// Reject unrelated tokens before a key request. The signature then authenticates these same claims.
	switch {
	case !slices.Equal(claims.Audience, jwt.Audience{rule.audience()}):
		return refuse("The token is for another audience, or for more than one.")
	case claims.Issuer != cmp.Or(h.githubIssuer, githubActionsIssuer):
		return refuse("The token is not from the GitHub Actions issuer.")
	case !workloadRepositoryRe.MatchString(claims.Repository) || !strings.EqualFold(claims.Repository, rule.Repository):
		return refuse("The workflow runs in another repository.")
	case claims.Expiry == nil || !claims.Expiry.Time().After(h.githubTime()):
		return refuse("The token has expired or has no expiry.")
	}
	key, err := h.githubKey(ctx, signed.Headers[0].KeyID)
	if err != nil {
		return proof{}, err
	}
	if signed.Claims(key, &claims) != nil {
		return refuse("The GitHub Actions token signature is not valid.")
	}
	now := h.githubTime()
	switch {
	case !claims.Expiry.Time().After(now):
		return refuse("The token has expired.")
	case claims.NotBefore == nil || claims.NotBefore.Time().After(now.Add(registryClockLead)):
		return refuse("The token is not yet valid or has no not-before time.")
	case claims.IssuedAt == nil || claims.IssuedAt.Time().After(now.Add(registryClockLead)):
		return refuse("The token has no valid issue time.")
	case !githubTokenIDRe.MatchString(claims.RepositoryID):
		return refuse("The token has no valid GitHub repository ID.")
	case claims.RefType != "branch":
		return refuse("The workflow does not run on a branch.")
	case claims.Ref != "refs/heads/"+rule.Branch:
		return refuse("The workflow runs on another branch.")
	case !githubTokenIDRe.MatchString(claims.RunID):
		return refuse("The token has no valid GitHub run ID.")
	}
	switch claims.Event {
	case "push", "workflow_dispatch", "schedule":
		return proof{Name: "run " + claims.RunID, RepositoryID: claims.RepositoryID}, nil
	case "pull_request", "pull_request_target", "workflow_run", "issue_comment":
		return refuse("This event is not allowed: " + claims.Event)
	default:
		return refuse("This event is not allowed: another event")
	}
}
