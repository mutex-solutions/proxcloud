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

const serviceAccountKind = "service_account"

// Where a project token came from: a signed-in person made it, or a workload exchanged its identity for it.
const (
	sessionSource  = "session"
	workloadSource = "workload"
)

type tokenPrincipal struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// access_tokens is deliberately not client_api_keys. An older API must never read a project token as a full PAT.
type accessToken struct {
	ID         string         `json:"id"` // SHA-256 of the whole bearer
	Principal  tokenPrincipal `json:"principal"`
	ProjectID  string         `json:"projectId"`
	Level      string         `json:"level"`
	Name       string         `json:"name"`
	Hint       string         `json:"hint"`
	CreatedAt  time.Time      `json:"createdAt"`
	ExpiresAt  time.Time      `json:"expiresAt"`
	MadeBy     string         `json:"madeBy"`
	Source     string         `json:"source"`
	LastUsedAt *time.Time     `json:"lastUsedAt,omitempty"`
}

// Store the membership alongside the public fields. It is not the identity of the token or part of the API.
type storedAccessToken struct {
	accessToken
	MembershipID string `json:"membershipId"`
}

// sourceAllowed: a person or the console made the token, or a workload got it for its service account (workload_exchange.go).
func (t accessToken) sourceAllowed() bool {
	return t.Source == sessionSource || t.Source == workloadSource && t.Principal.Type == serviceAccountKind
}

// newAccessToken fills in what every project token has, and returns its secret, which is not stored.
func newAccessToken(t accessToken) (accessToken, string, error) {
	random, err := randomHex(20)
	if err != nil {
		return accessToken{}, "", err
	}
	secret := "pct_" + random
	t.ID, t.Hint = hashSandboxKey(secret), secret[:8]+"…"+secret[len(secret)-4:]
	return t, secret, nil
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
	if err != nil || !found || t.Principal.ID == "" || t.MadeBy == "" || !t.sourceAllowed() || !time.Now().Before(t.ExpiresAt) {
		return "", httpx.ProjectToken{}, nil, err
	}
	token := httpx.ProjectToken{ProjectID: t.ProjectID, Level: t.Level, MembershipID: t.MembershipID, Credential: digest}
	switch t.Principal.Type {
	case "user":
		// A bearer cannot recreate a customer who has been removed.
		if t.MadeBy != t.Principal.ID {
			return "", httpx.ProjectToken{}, nil, nil
		}
		if u, err := h.users.Live(ctx, t.Principal.ID); err != nil || u == nil {
			return "", httpx.ProjectToken{}, nil, err
		}
	case serviceAccountKind:
		var sa storedServiceAccount
		found, err := h.accessTokens.DB().C("service_accounts").Get(ctx, t.Principal.ID, &sa)
		if err != nil || !found || sa.ID != t.Principal.ID || sa.Disabled || sa.ProjectID != t.ProjectID || t.MembershipID != "" || !sa.covers(t.Level) {
			return "", httpx.ProjectToken{}, nil, err
		}
		token.ServiceAccount = &httpx.ServiceAccount{ID: sa.ID, Name: sa.Name, Level: sa.Level, OrganizationID: sa.OrganizationID}
	default:
		return "", httpx.ProjectToken{}, nil, nil
	}
	return t.Principal.ID, token, func() { touchLastUsed(h.accessTokens, digest, t.LastUsedAt) }, nil
}

func (h *Handler) accessOwner(w http.ResponseWriter, r *http.Request, manageAccounts bool) (*Project, *user.User, bool) {
	if h.accessTokens == nil {
		h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Project tokens are not configured."))
		return nil, nil, false
	}
	if rc := httpx.FromRequest(r); rc == nil || rc.Sub == "" || rc.SigV4KeyID != "" || rc.PAT || rc.ProjectToken != nil {
		h.fail(w, httpx.Forbidden("Project tokens require a signed-in session."))
		return nil, nil, false
	}
	u, ok := h.principal(w, r)
	if !ok {
		return nil, nil, false
	}
	// Closed to access grants, for project tokens and service accounts alike: a grant gives no right to give rights.
	p, err := h.svc.GetProject(r.Context(), u.Sub, chi.URLParam(r, "id"))
	if err == nil && manageAccounts {
		err = h.policy.RequireProjectPermission(r.Context(), u.Sub, p, rbac.IAMManage)
	}
	if err != nil {
		h.fail(w, err)
		return nil, nil, false
	}
	return p, u, true
}

func tokenOwner(accountID, sub string) tokenPrincipal {
	if accountID != "" {
		return tokenPrincipal{serviceAccountKind, accountID}
	}
	return tokenPrincipal{"user", sub}
}

func (owner tokenPrincipal) tokens(projectID string) pgdoc.M {
	return pgdoc.M{"projectId": projectID, "principal.type": owner.Type, "principal.id": owner.ID}
}

func (h *Handler) accessTokenList(w http.ResponseWriter, r *http.Request) {
	accountID := chi.URLParam(r, "accountId")
	p, u, ok := h.accessOwner(w, r, accountID != "")
	if !ok {
		return
	}
	if accountID != "" {
		if _, err := h.getServiceAccount(r.Context(), p, accountID); err != nil {
			h.fail(w, err)
			return
		}
	}
	tokens := []accessToken{}
	filter := tokenOwner(accountID, u.Sub).tokens(p.ID)
	filter["source"] = sessionSource // a workload's come and go by themselves
	if err := h.accessTokens.Find(r.Context(), filter, &tokens, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime))); err != nil {
		h.fail(w, httpx.AccessUnchecked(err))
		return
	}
	httpx.OK(w, tokens)
}

// maxLiveTokens is how many tokens that have not expired one owner, a person or a service account, has in a project.
const maxLiveTokens = 50

func (h *Handler) accessTokenCreate(w http.ResponseWriter, r *http.Request) {
	accountID := chi.URLParam(r, "accountId")
	p, u, ok := h.accessOwner(w, r, accountID != "")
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
	if req.Level == "metrics" && h.metrics == nil {
		h.fail(w, httpx.Forbidden("The operator has not enabled project metrics."))
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	keys := rbac.TokenPermissions(req.Level)
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 100 || len(keys) == 0 {
		levels := "read, manage or full"
		if h.metrics != nil {
			levels = "metrics, " + levels
		}
		h.fail(w, httpx.BadRequest("Use a name of 1 to 100 characters and a level of "+levels+"."))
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
	t, secret, err := newAccessToken(accessToken{Principal: tokenOwner(accountID, u.Sub), ProjectID: p.ID, Level: req.Level, Name: req.Name,
		CreatedAt: now, ExpiresAt: end, MadeBy: u.Sub, Source: sessionSource})
	if err != nil {
		h.fail(w, err)
		return
	}
	err = h.writeAccess(r, u, p, audit.ActionCreate, "ACCESS_TOKEN", t.ID, map[string]any{"name": t.Name, "level": t.Level, "expiresAt": t.ExpiresAt}, func(ctx context.Context, f rbac.Facts) error {
		membership := f.MembershipID
		if accountID != "" {
			sa, err := h.getServiceAccount(ctx, p, accountID)
			if err != nil {
				return err
			}
			if sa.Disabled || !sa.covers(t.Level) {
				return httpx.Forbidden("The service account is disabled or does not hold this level.")
			}
			membership = "" // The account does not leave with its maker.
		}
		if err := canGrantLevel(f, p, keys); err != nil {
			return err
		}
		// The project row is locked here: two creates cannot both take the last place.
		live := t.Principal.tokens(p.ID)
		live["source"], live["expiresAt"] = sessionSource, pgdoc.M{"$gt": now}
		if n, err := h.accessTokens.Count(ctx, live); err != nil {
			return err
		} else if n >= maxLiveTokens {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("There are already %d valid project tokens of this owner in the project. Revoke one that is no longer used.", maxLiveTokens))
		}
		_, err := h.accessTokens.InsertOne(ctx, storedAccessToken{t, membership})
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
	accountID := chi.URLParam(r, "accountId")
	p, u, ok := h.accessOwner(w, r, accountID != "")
	if !ok {
		return
	}
	id := chi.URLParam(r, "tokenId")
	err := h.writeAccess(r, u, p, audit.ActionDelete, "ACCESS_TOKEN", id, map[string]any{}, func(ctx context.Context, _ rbac.Facts) error {
		filter := tokenOwner(accountID, u.Sub).tokens(p.ID)
		filter["_id"] = id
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

func canGrantLevel(f rbac.Facts, p *Project, keys []string) error {
	if len(keys) == 0 {
		return httpx.Forbidden("Unknown permission level.")
	}
	for _, key := range keys {
		if d := rbac.Decide(f, key); !d.Allowed {
			return httpx.Forbidden("You cannot give a project token a permission you do not hold.").WithDetails(d.Refusal(key, &rbac.Place{ID: p.ID, Name: p.Name}, nil))
		}
	}
	return nil
}

// Serialize credential changes with moves and deletion. Recheck the actor under the project lock;
// the audit event and the change commit together. No bearer ever goes into an event. write may add to meta, the event's details.
func (h *Handler) writeAccess(r *http.Request, u *user.User, p *Project, action, resource, id string, meta map[string]any, write func(context.Context, rbac.Facts) error) error {
	ctx := r.Context()
	db := h.accessTokens.DB()
	accountID := chi.URLParam(r, "accountId")
	manageAccounts := resource == "SERVICE_ACCOUNT" || accountID != ""
	stores := []*pgdoc.Store{h.accessTokens, db.C("auditEvent")}
	if manageAccounts {
		stores = append(stores, db.C("service_accounts"), db.C(workloadRules))
	}
	for _, store := range stores {
		if err := store.Ensure(ctx); err != nil {
			return err
		}
	}
	return h.withAccessWrite(r, u, p, action, manageAccounts, func(ctx context.Context, f rbac.Facts) error {
		if err := write(ctx, f); err != nil {
			return err
		}
		ev := projectEvent(u)
		ev.EventContext, ev.Action, ev.ResourceType = audit.ContextProject, action, resource
		if resource == "ACCESS_TOKEN" && accountID != "" {
			meta["serviceAccountId"] = accountID
		}
		ev.ResourceMetadata = meta
		ev.OrganizationID, ev.ProjectID, ev.ResourceID, ev.Outcome = p.OrganizationID, p.ID, id, audit.OutcomeSuccess
		return h.audit.Log(ctx, ev)
	})
}

// withAccessWrite holds the project (and, for an account, its organization) while rechecking the actor.
func (h *Handler) withAccessWrite(r *http.Request, u *user.User, p *Project, action string, manageAccounts bool, write func(context.Context, rbac.Facts) error) error {
	ctx := r.Context()
	apply := func(ctx context.Context) error {
		var f rbac.Facts
		// Revoking one's own token needs no role lookup, just the owner filter.
		if manageAccounts || action == audit.ActionCreate {
			var fresh Project
			found, err := h.svc.repo.col.GetForUpdate(ctx, p.ID, &fresh)
			if err != nil {
				return httpx.AccessUnchecked(err)
			}
			if !found || fresh.OrganizationID != p.OrganizationID {
				return httpx.NotFound("Project not found")
			}
			if action == audit.ActionCreate {
				if err := refuseNewUsage(&fresh); err != nil {
					return err
				}
			}
			*p = fresh
			f, err = h.policy.facts(ctx, u.Sub, p)
			if err != nil {
				return err
			}
			if !rbac.Decide(f, "").Visible {
				return httpx.NotFound("Project not found")
			}
			if manageAccounts && !rbac.Decide(f, rbac.IAMManage).Allowed {
				return httpx.Forbidden("Managing service accounts requires iam:manage.")
			}
		}
		return write(ctx, f)
	}
	return h.users.GrantToGuest(ctx, u, func(ctx context.Context) error {
		if manageAccounts && p.OrganizationID != "" {
			return h.svc.orgRepo.InOrganization(ctx, p.OrganizationID, apply)
		}
		return h.svc.repo.col.DB().WithTx(ctx, apply)
	})
}
