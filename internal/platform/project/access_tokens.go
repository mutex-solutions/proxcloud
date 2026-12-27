package project

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// access_tokens is deliberately not client_api_keys. An older API must never read a project token as a full PAT.
type accessToken struct {
	ID        string `json:"id"` // SHA-256 of the whole bearer
	Principal struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	} `json:"principal"`
	ProjectID  string     `json:"projectId"`
	Level      string     `json:"level"`
	Name       string     `json:"name"`
	Hint       string     `json:"hint"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	MadeBy     string     `json:"madeBy"`
	Source     string     `json:"source"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

// Store the membership alongside the public fields. It is not the identity of the token or part of the API.
type storedAccessToken struct {
	accessToken
	MembershipID string `json:"membershipId"`
}

// SetProjectTokens wires access_tokens. A zero limit disables creation, not use or revocation.
func (h *Handler) SetProjectTokens(store *pgdoc.Store, maxDays int) {
	h.accessTokens, h.tokenMaxDays = store, maxDays
}

// LookupProjectToken is the resolver for pkg/auth. Use the primary and never cache a grant.
func (h *Handler) LookupProjectToken(ctx context.Context, digest string) (string, httpx.ProjectToken, func(), error) {
	if h.accessTokens == nil {
		return "", httpx.ProjectToken{}, nil, nil
	}
	var t storedAccessToken
	found, err := h.accessTokens.Get(ctx, digest, &t)
	if err != nil || !found || t.Principal.Type != "user" || t.Principal.ID == "" ||
		t.MadeBy != t.Principal.ID || t.Source != "session" || !time.Now().Before(t.ExpiresAt) {
		return "", httpx.ProjectToken{}, nil, err
	}
	// A bearer cannot recreate a customer who has been removed.
	if u, err := h.users.FindBySub(ctx, t.Principal.ID); err != nil || u == nil {
		return "", httpx.ProjectToken{}, nil, err
	}
	token := httpx.ProjectToken{ProjectID: t.ProjectID, Level: t.Level, MembershipID: t.MembershipID}
	return t.Principal.ID, token, func() { touchLastUsed(h.accessTokens, digest, t.LastUsedAt) }, nil
}

func (h *Handler) accessTokenOwner(w http.ResponseWriter, r *http.Request) (*Project, *user.User, bool) {
	if h.accessTokens == nil {
		h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Project tokens are not configured."))
		return nil, nil, false
	}
	if rc := httpx.FromRequest(r); rc == nil || rc.Sub == "" || rc.SigV4KeyID != "" || rc.PAT {
		h.fail(w, httpx.Forbidden("Project tokens require a signed-in session."))
		return nil, nil, false
	}
	u, ok := h.principal(w, r)
	if !ok {
		return nil, nil, false
	}
	p, err := h.svc.GetProject(r.Context(), u.Sub, chi.URLParam(r, "id"))
	if err != nil {
		h.fail(w, err)
		return nil, nil, false
	}
	return p, u, true
}

func ownTokens(projectID, sub string) pgdoc.M {
	return pgdoc.M{"projectId": projectID, "principal.type": "user", "principal.id": sub}
}

func (h *Handler) accessTokenList(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.accessTokenOwner(w, r)
	if !ok {
		return
	}
	tokens := []accessToken{}
	if err := h.accessTokens.Find(r.Context(), ownTokens(p.ID, u.Sub), &tokens, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime))); err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, tokens)
}

func (h *Handler) accessTokenCreate(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.accessTokenOwner(w, r)
	if !ok {
		return
	}
	if h.tokenMaxDays <= 0 {
		h.fail(w, httpx.Forbidden("The operator has disabled new project tokens."))
		return
	}
	var req struct {
		Name      string          `json:"name"`
		Level     string          `json:"level"`
		ExpiresAt json.RawMessage `json:"expiresAt"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
		h.fail(w, httpx.BadRequest("Expected {name, level, expiresAt?} with an RFC 3339 expiry."))
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	keys := rbac.TokenPermissions(req.Level)
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 100 || len(keys) == 0 {
		h.fail(w, httpx.BadRequest("Use a name of 1 to 100 characters and a level of read, manage or full."))
		return
	}
	now := time.Now().UTC()
	end := now.AddDate(0, 0, min(90, h.tokenMaxDays))
	if req.ExpiresAt != nil {
		// An explicit null is not an omitted expiry. Never turn a bad date into a 90-day credential.
		var expiry time.Time
		if err := json.Unmarshal(req.ExpiresAt, &expiry); err != nil || expiry.IsZero() {
			h.fail(w, httpx.BadRequest("expiresAt must be an RFC 3339 time."))
			return
		}
		end = expiry.UTC()
	}
	if !end.After(now) || end.After(now.AddDate(0, 0, h.tokenMaxDays)) {
		h.fail(w, httpx.BadRequest(fmt.Sprintf("expiresAt must be in the future and within %d days.", h.tokenMaxDays)))
		return
	}
	random, err := randomHex(20)
	if err != nil {
		h.fail(w, err)
		return
	}
	secret := "pct_" + random
	t := accessToken{ID: hashSandboxKey(secret), ProjectID: p.ID, Level: req.Level, Name: req.Name, Hint: secret[:8] + "…" + secret[len(secret)-4:],
		CreatedAt: now, ExpiresAt: end, MadeBy: u.Sub, Source: "session"}
	t.Principal.Type, t.Principal.ID = "user", u.Sub
	err = h.writeAccessToken(r.Context(), u, p, audit.ActionCreate, &t, func(ctx context.Context) error {
		// Check the current membership and each key again under the project's lock.
		var fresh Project
		found, err := h.svc.repo.col.GetForUpdate(ctx, p.ID, &fresh)
		if err != nil {
			return httpx.AccessUnchecked(err)
		}
		if !found || fresh.OrganizationID != p.OrganizationID {
			return httpx.NotFound("Project not found")
		}
		if err := refuseNewUsage(&fresh); err != nil {
			return err
		}
		f, err := h.policy.facts(ctx, u.Sub, &fresh)
		if err != nil {
			return err
		}
		for _, key := range keys {
			d := rbac.Decide(f, key)
			if !d.Visible {
				return httpx.NotFound("Project not found")
			}
			if !d.Allowed {
				return httpx.Forbidden("You cannot give a project token a permission you do not hold.").WithDetails(d.Refusal(key, &rbac.Place{ID: p.ID, Name: p.Name}, nil))
			}
		}
		_, err = h.accessTokens.InsertOne(ctx, storedAccessToken{t, f.MembershipID})
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, struct {
		accessToken
		Token string `json:"token"`
	}{t, secret})
}

func (h *Handler) accessTokenDelete(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.accessTokenOwner(w, r)
	if !ok {
		return
	}
	t := accessToken{ID: chi.URLParam(r, "tokenId")}
	err := h.writeAccessToken(r.Context(), u, p, audit.ActionDelete, &t, func(ctx context.Context) error {
		filter := ownTokens(p.ID, u.Sub)
		filter["_id"] = t.ID
		deleted, err := h.accessTokens.DeleteOne(ctx, filter)
		if err == nil && !deleted {
			return httpx.NotFound("Project token not found")
		}
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]any{})
}

// The audit entry and the credential change commit together. No bearer ever goes into an event.
func (h *Handler) writeAccessToken(ctx context.Context, u *user.User, p *Project, action string, t *accessToken, write func(context.Context) error) error {
	db := h.accessTokens.DB()
	for _, store := range []*pgdoc.Store{h.accessTokens, db.C("auditEvent")} {
		if err := store.Ensure(ctx); err != nil {
			return err
		}
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := write(ctx); err != nil {
			return err
		}
		ev := audit.ClientUserEvent(u.Sub, u.FullName())
		ev.EventContext, ev.Action, ev.ResourceType = audit.ContextProject, action, "ACCESS_TOKEN"
		ev.OrganizationID, ev.ProjectID, ev.ResourceID, ev.Outcome = p.OrganizationID, p.ID, t.ID, audit.OutcomeSuccess
		return h.audit.Log(ctx, ev)
	})
}
