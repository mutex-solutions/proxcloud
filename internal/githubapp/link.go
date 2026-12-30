package githubapp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
)

var ErrState = errors.New("GitHub connection expired or changed; connect again")

// LinkScope is the current portal decision, not a set of claims supplied by a browser.
type LinkScope struct{ Project, Subject, Generation string }

type linkState struct {
	Project string  `json:"p"`
	Purpose Purpose `json:"purpose,omitempty"`
	Nonce   string  `json:"n"`
	Expires int64   `json:"e"`
}

// StateProject is an unverified routing hint ONLY. Call VerifyState with current
// project authority, subject and registration generation before taking any action.
func StateProject(token string) string { s, _, _, _ := parseState(token); return s.Project }

// StatePurpose is also only a routing hint. Each client verifies its own MAC.
func StatePurpose(token string) Purpose { s, _, _, _ := parseState(token); return s.Purpose }

func parseState(token string) (s linkState, payload string, sig []byte, ok bool) {
	if len(token) > 2048 {
		return
	}
	payload, signature, found := strings.Cut(token, ".")
	if !found {
		return
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || json.Unmarshal(b, &s) != nil || s.Project == "" || len(s.Project) > 256 || len(s.Nonce) != 43 {
		return linkState{}, "", nil, false
	}
	sig, err = base64.RawURLEncoding.DecodeString(signature)
	if err != nil || len(sig) != 32 || base64.RawURLEncoding.EncodeToString(sig) != signature {
		return linkState{}, "", nil, false
	}
	return s, payload, sig, true
}

func (c *Client) signState(scope LinkScope, payload string) []byte {
	b, _ := json.Marshal([]any{"proxcloud/github-link/v1", c.app.Purpose, c.app.AppID, c.app.ClientID, scope.Project, scope.Subject, scope.Generation, payload})
	m := hmac.New(sha256.New, []byte(c.app.ClientSecret))
	m.Write(b)
	return m.Sum(nil)
}

// BeginLink keeps the portal subject out of the GitHub URL, but authenticates it
// with the registration generation, purpose, App ID and a fresh random nonce.
func (c *Client) BeginLink(scope LinkScope, redirect string, installed bool) (state, location string, err error) {
	u, e := url.Parse(redirect)
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || scope.Subject == "" || scope.Project == "" || len(scope.Project) > 256 || scope.Generation == "" {
		return "", "", ErrConfig
	}
	n := make([]byte, 32)
	if _, e := rand.Read(n); e != nil {
		return "", "", ErrUnavailable
	}
	b, e := json.Marshal(linkState{Project: scope.Project, Purpose: c.app.Purpose, Nonce: base64.RawURLEncoding.EncodeToString(n), Expires: c.now().Add(30 * time.Minute).Unix()})
	if e != nil {
		return "", "", ErrConfig
	}
	payload := base64.RawURLEncoding.EncodeToString(b)
	state = payload + "." + base64.RawURLEncoding.EncodeToString(c.signState(scope, payload))
	q := url.Values{"state": {state}}
	path := "https://github.com/apps/" + c.app.Slug + "/installations/new"
	if installed {
		path = "https://github.com/login/oauth/authorize"
		q.Set("client_id", c.app.ClientID)
		q.Set("redirect_uri", redirect)
	}
	return state, path + "?" + q.Encode(), nil
}

func (c *Client) VerifyState(scope LinkScope, token string) error {
	s, payload, sig, ok := parseState(token)
	if !ok || scope.Subject == "" || scope.Generation == "" || s.Project != scope.Project || s.Expires <= c.now().Unix() || !hmac.Equal(sig, c.signState(scope, payload)) {
		return ErrState
	}
	return nil
}

// Pick accepts only an explicit subset of one complete, user-authorized
// discovery. An explicit empty list revokes all grants. Metadata is server-side.
func (s Selection) Pick(ids []int64) (Selection, error) {
	if ids == nil || len(ids) > maxList || s.UserID <= 0 {
		return Selection{}, ErrRepository
	}
	want := map[int64]bool{}
	for _, id := range ids {
		if id <= 0 || want[id] {
			return Selection{}, ErrRepository
		}
		want[id] = true
	}
	out := Selection{UserID: s.UserID, Installations: []Installation{}}
	for _, ins := range s.Installations {
		kept := Installation{ID: ins.ID, Account: ins.Account}
		for _, r := range ins.Repositories {
			if want[r.ID] {
				kept.Repositories = append(kept.Repositories, r)
				delete(want, r.ID)
			}
		}
		if len(kept.Repositories) > 0 {
			out.Installations = append(out.Installations, kept)
		}
	}
	if len(want) != 0 {
		return Selection{}, ErrRepository
	}
	return out, nil
}
