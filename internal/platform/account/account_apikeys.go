package account

// account_apikeys.go serves the self-service Personal Access Token (PAT) surface:
//
//	GET    /api/v1/user/api-keys        list the caller's tokens (secret stripped)
//	POST   /api/v1/user/api-keys        mint a token — the secret is returned ONCE
//	DELETE /api/v1/user/api-keys/{id}   revoke one of the caller's tokens
//
// A PAT is a `pk<md5>.sk<sha1>` pair (same shape as the admin hmac key) stored in the
// client_api_keys collection as a hash of the secret, with the owning user's `sub`. Presented as `Authorization: Bearer
// pk.sk`, the auth layer (pkg/auth/clientkey.go) resolves it to that user's principal, so it
// authenticates BOTH the client REST API and the client MCP toolset — e.g. from a Terraform module.
// Tokens are USER-scoped (act across the user's projects/orgs, exactly like their SSO session) and
// never carry admin rights. Every mutation is scoped to `sub == caller` so a user only ever sees or
// revokes their own tokens.

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// maxPATDescription caps the free-text label. The collection (client_api_keys) is bound at wiring
// time via pg.C(...) — see cmd/api/main.go and account.NewHandler.
const (
	maxPATDescription = 200
	maxPATDays        = 3650
	maxLivePATs       = 50
)

// apiKeyView is the safe projection returned by list/create — the secret half is NEVER included
// (it exists only in the create response's one-time `token`).
type apiKeyView struct {
	ID          string     `json:"id"`
	Description string     `json:"description"`
	CreatedAt   *time.Time `json:"createdAt"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
	// Scope is "full" (default, also what tokens from before scopes mean) or "read".
	Scope     string     `json:"scope,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// listAPIKeys returns the caller's tokens, newest first, secret stripped.
func (h *Handler) listAPIKeys(w http.ResponseWriter, r *http.Request) {
	u, ok := h.requireUser(w, r)
	if !ok {
		return
	}
	var keys []apiKeyView
	if err := h.pat.Find(r.Context(), pgdoc.M{"sub": u.Sub}, &keys,
		pgdoc.Sort(pgdoc.Desc("createdAt"))); err != nil {
		httpx.Err(w, http.StatusInternalServerError, 500, "internal.error")
		return
	}
	if keys == nil {
		keys = []apiKeyView{}
	}
	httpx.OK(w, keys)
}

// createAPIKey mints a `pk.sk` pair for the caller and returns the full token ONCE. Body:
// {description?}. The stored doc keeps a hash of the secret half + the owning sub; the plaintext token
// is never recoverable. Only a signed-in session mints: a token that could mint would outlive its own
// expiry, and a leaked one could never be fully revoked.
func (h *Handler) createAPIKey(w http.ResponseWriter, r *http.Request) {
	if rc := httpx.FromRequest(r); rc != nil && rc.PAT {
		httpx.Err(w, http.StatusForbidden, 403, "API tokens are created from a signed-in session, not with another token")
		return
	}
	u, ok := h.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Description   string `json:"description"`
		Scope         string `json:"scope"`
		ExpiresInDays int    `json:"expiresInDays"`
	}
	if !httpx.DecodeOptional(w, r, &req) {
		return
	}
	if len(req.Description) > maxPATDescription {
		httpx.Err(w, http.StatusBadRequest, 400, "validation.size")
		return
	}
	if req.Scope == "" {
		req.Scope = auth.PATScopeFull
	}
	if req.Scope != auth.PATScopeFull && req.Scope != auth.PATScopeRead {
		httpx.Err(w, http.StatusBadRequest, 400, "scope must be full or read")
		return
	}
	if req.ExpiresInDays < 0 || req.ExpiresInDays > maxPATDays {
		httpx.Err(w, http.StatusBadRequest, 400, "expiresInDays is out of range")
		return
	}
	m := md5.Sum([]byte(uuid.NewString()))
	s := sha1.Sum([]byte(uuid.NewString()))
	pk := "pk" + hex.EncodeToString(m[:])
	sk := "sk" + hex.EncodeToString(s[:])
	now := time.Now().UTC()
	doc := pgdoc.M{
		"_id":         pk,
		"secretHash":  auth.HashClientKeySecret(sk),
		"sub":         u.Sub,
		"description": req.Description,
		"createdAt":   now,
		"scope":       req.Scope,
	}
	var expiresAt *time.Time
	if req.ExpiresInDays > 0 {
		e := now.AddDate(0, 0, req.ExpiresInDays)
		expiresAt = &e
		doc["expiresAt"] = e
	}
	if err := h.pat.Ensure(r.Context()); httpx.WriteError(w, err) { // a transaction cannot make a missing table
		return
	}
	insert := func(ctx context.Context) error {
		if err := h.pat.DB().LockXact(ctx, "client-api-keys:"+u.Sub); err != nil {
			return err
		}
		n, err := h.pat.Count(ctx, pgdoc.M{"sub": u.Sub, "$or": []pgdoc.M{{"expiresAt": pgdoc.M{"$exists": false}}, {"expiresAt": pgdoc.M{"$gt": now}}}})
		if err != nil {
			return err
		}
		if n >= maxLivePATs {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("You already have %d valid API tokens. Revoke one that is no longer used.", maxLivePATs))
		}
		_, err = h.pat.InsertOne(ctx, doc)
		return err
	}
	err := h.users.GrantToGuest(r.Context(), u, func(ctx context.Context) error { return h.pat.DB().WithTx(ctx, insert) })
	if httpx.WriteError(w, err) {
		return
	}
	h.apiKeyAudit(u, audit.ActionCreate, pk)
	// token = the Bearer value the user pastes into a client / TF provider — shown exactly once.
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, map[string]any{
		"id":          pk,
		"token":       pk + "." + sk,
		"description": req.Description,
		"createdAt":   now,
		"scope":       req.Scope,
		"expiresAt":   expiresAt,
	})
}

// ClientKeyLookup resolves a token for pkg/auth. One whose person was deleted is no token.
func ClientKeyLookup(pat *pgdoc.Store, users *user.Repo) auth.ClientKeyLookup {
	return func(r *http.Request, keyID string) (auth.ClientKey, bool) {
		var doc struct {
			SecretHash string     `json:"secretHash"`
			Sub        string     `json:"sub"`
			Scope      string     `json:"scope"`
			ExpiresAt  *time.Time `json:"expiresAt"`
		}
		found, err := pat.Get(r.Context(), keyID, &doc)
		if err != nil || !found {
			return auth.ClientKey{}, false
		}
		if u, err := users.Live(r.Context(), doc.Sub); err != nil || u == nil {
			return auth.ClientKey{}, false
		}
		k := auth.ClientKey{SecretHash: doc.SecretHash, Sub: doc.Sub, Scope: doc.Scope}
		if doc.ExpiresAt != nil {
			k.ExpiresAt = *doc.ExpiresAt
		}
		return k, true
	}
}

// HashStoredPATs replaces the plain secret of tokens minted before hashing, once, at boot. A row it
// could not convert stops authenticating rather than staying in the clear, until the next boot.
func HashStoredPATs(ctx context.Context, pat *pgdoc.Store) (int, error) {
	var rows []struct {
		ID        string `json:"id"`
		SecretKey string `json:"secretKey"`
	}
	if err := pat.Find(ctx, pgdoc.M{"secretKey": pgdoc.M{"$exists": true}}, &rows); err != nil {
		return 0, err
	}
	for i, row := range rows {
		if _, err := pat.SetByID(ctx, row.ID, pgdoc.M{"secretHash": auth.HashClientKeySecret(row.SecretKey)}, []string{"secretKey"}); err != nil {
			return i, err
		}
	}
	return len(rows), nil
}

// deleteAPIKey revokes one of the caller's tokens. Scoped to sub == caller so a user can only
// revoke their own; an unknown / not-owned id is a silent no-op (200).
func (h *Handler) deleteAPIKey(w http.ResponseWriter, r *http.Request) {
	u, ok := h.requireUser(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	deleted, err := h.pat.DeleteOne(r.Context(), pgdoc.M{"_id": id, "sub": u.Sub})
	if httpx.WriteError(w, err) {
		return
	}
	// Only audit a real revoke — an unknown / not-owned id is a silent no-op, so it must not emit
	// (and can't be used to spam the security log).
	if deleted {
		h.apiKeyAudit(u, audit.ActionDelete, id)
	}
	httpx.OK(w, map[string]any{})
}

// apiKeyAudit emits a USER_ACCOUNT event for a token create/revoke (best-effort, async).
func (h *Handler) apiKeyAudit(u *user.User, action, keyID string) {
	ev := audit.UserEvent(u.Sub, u.FullName())
	ev.Action = action
	ev.ResourceType = audit.ResourceAPIKey
	ev.ResourceID = keyID
	ev.ResourceDisplayName = u.Email
	ev.ResourceMetadata = map[string]any{"field": "apiKey", "keyId": keyID}
	ev.Outcome = audit.OutcomeSuccess
	h.audit.LogAsync(ev)
}
