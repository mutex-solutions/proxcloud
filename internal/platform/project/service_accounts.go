package project

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type serviceAccount struct {
	ID             string    `json:"id"`
	ProjectID      string    `json:"projectId"`
	Name           string    `json:"name"`
	Level          string    `json:"level"`
	Disabled       bool      `json:"disabled"`
	DisabledReason string    `json:"disabledReason,omitempty"`
	MadeBy         string    `json:"madeBy"`
	CreatedAt      time.Time `json:"createdAt"`
}

// Bind to the original organization as well: an older portal can move a project without knowing this table.
type storedServiceAccount struct {
	serviceAccount
	OrganizationID string `json:"organizationId"`
}

func (sa serviceAccount) covers(level string) bool {
	keys := rbac.TokenPermissions(level)
	return len(keys) > 0 && rbac.Covers(rbac.TokenPermissions(sa.Level), keys)
}

func (sa storedServiceAccount) view(p *Project) serviceAccount {
	if sa.OrganizationID != p.OrganizationID {
		sa.Disabled, sa.DisabledReason = true, "project_moved"
	}
	return sa.serviceAccount
}

func (h *Handler) getServiceAccount(ctx context.Context, p *Project, id string) (serviceAccount, error) {
	var sa storedServiceAccount
	found, err := h.accessTokens.DB().C("service_accounts").Get(ctx, id, &sa)
	if err != nil {
		return serviceAccount{}, httpx.AccessUnchecked(err)
	}
	if !found || sa.ProjectID != p.ID {
		return serviceAccount{}, httpx.NotFound("Service account not found")
	}
	return sa.view(p), nil
}

func (h *Handler) serviceAccountList(w http.ResponseWriter, r *http.Request) {
	p, _, ok := h.accessOwner(w, r, true)
	if !ok {
		return
	}
	filter := pgdoc.M{"projectId": p.ID}
	// Before removing a member, list the accounts for which they have seen a still-live token.
	if sub := r.URL.Query().Get("tokenMadeBy"); sub != "" {
		ids, err := h.accessTokens.Distinct(r.Context(), "principal.id", pgdoc.M{"projectId": p.ID,
			"principal.type": serviceAccountKind, "madeBy": sub, "expiresAt": pgdoc.M{"$gt": time.Now().UTC()}})
		if err != nil {
			h.fail(w, httpx.AccessUnchecked(err))
			return
		}
		filter["_id"] = pgdoc.M{"$in": ids}
	}
	var rows []storedServiceAccount
	if err := h.accessTokens.DB().C("service_accounts").Find(r.Context(), filter, &rows, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime))); err != nil {
		h.fail(w, httpx.AccessUnchecked(err))
		return
	}
	accounts := make([]serviceAccount, len(rows))
	for i, row := range rows {
		accounts[i] = row.view(p)
	}
	httpx.OK(w, accounts)
}

func (h *Handler) serviceAccountCreate(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.accessOwner(w, r, true)
	if !ok {
		return
	}
	if h.tokenMaxDays <= 0 {
		h.fail(w, httpx.Forbidden("The operator has disabled new service accounts."))
		return
	}
	var req struct {
		Name  string `json:"name"`
		Level string `json:"level"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
		h.fail(w, httpx.BadRequest("Expected {name, level}."))
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	keys := rbac.TokenPermissions(req.Level)
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 100 || len(keys) == 0 {
		h.fail(w, httpx.BadRequest("Use a name of 1 to 100 characters and a level of read, manage or full."))
		return
	}
	sa := serviceAccount{ID: "sa_" + pgdoc.NewID(), ProjectID: p.ID, Name: req.Name, Level: req.Level, MadeBy: u.Sub, CreatedAt: time.Now().UTC()}
	err := h.writeAccess(r, u, p, audit.ActionCreate, "SERVICE_ACCOUNT", sa.ID, func(ctx context.Context, f rbac.Facts) error {
		if err := canGrantLevel(f, p, keys); err != nil {
			return err
		}
		_, err := h.accessTokens.DB().C("service_accounts").InsertOne(ctx, storedServiceAccount{sa, p.OrganizationID})
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, sa)
}

func (h *Handler) serviceAccountUpdate(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.accessOwner(w, r, true)
	if !ok {
		return
	}
	var req struct {
		Disabled *bool `json:"disabled"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.Disabled == nil {
		h.fail(w, httpx.BadRequest("Expected a boolean disabled field."))
		return
	}
	id := chi.URLParam(r, "accountId")
	var result serviceAccount
	err := h.writeAccess(r, u, p, audit.ActionUpdate, "SERVICE_ACCOUNT", id, func(ctx context.Context, f rbac.Facts) error {
		sa, err := h.getServiceAccount(ctx, p, id)
		if err != nil {
			return err
		}
		result = sa
		// A move by an older portal can make the account look disabled without revoking its tokens.
		set := pgdoc.M{"disabled": *req.Disabled}
		var unset []string
		if !*req.Disabled {
			if !sa.Disabled {
				return nil
			}
			if err := refuseNewUsage(p); err != nil {
				return err
			}
			if err := canGrantLevel(f, p, rbac.TokenPermissions(sa.Level)); err != nil {
				return err
			}
			set["organizationId"] = p.OrganizationID
			unset = []string{"disabledReason"}
			result.DisabledReason = ""
		}
		// A new organization must issue its own tokens. Never revive one on enable.
		if _, err := h.accessTokens.DeleteMany(ctx, tokenPrincipal{serviceAccountKind, id}.tokens(p.ID)); err != nil {
			return err
		}
		result.Disabled = *req.Disabled
		_, err = h.accessTokens.DB().C("service_accounts").SetByID(ctx, id, set, unset)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, result)
}

func (h *Handler) serviceAccountDelete(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.accessOwner(w, r, true)
	if !ok {
		return
	}
	id := chi.URLParam(r, "accountId")
	err := h.writeAccess(r, u, p, audit.ActionDelete, "SERVICE_ACCOUNT", id, func(ctx context.Context, _ rbac.Facts) error {
		deleted, err := h.accessTokens.DB().C("service_accounts").DeleteOne(ctx, pgdoc.M{"_id": id, "projectId": p.ID})
		if err != nil {
			return err
		}
		if !deleted {
			return httpx.NotFound("Service account not found")
		}
		_, err = h.accessTokens.DeleteMany(ctx, tokenPrincipal{serviceAccountKind, id}.tokens(p.ID))
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]any{})
}

// DisableServiceAccounts joins the customer or operator move, after its project write took the row lock.
func DisableServiceAccounts(ctx context.Context, db *pgdoc.DB, projectID, sourceOrg string, ev audit.AuditEvent) error {
	accounts, tokens := db.C("service_accounts"), db.C("access_tokens")
	for _, store := range []*pgdoc.Store{accounts, tokens} {
		if err := store.Ensure(ctx); err != nil {
			return err
		}
	}
	disabled, err := accounts.SetFields(ctx, pgdoc.M{"projectId": projectID}, pgdoc.M{"disabled": true, "disabledReason": "project_moved"}, nil)
	if err != nil {
		return err
	}
	revoked, err := tokens.DeleteMany(ctx, pgdoc.M{"projectId": projectID, "principal.type": serviceAccountKind})
	if err != nil {
		return err
	}
	ev.Action = audit.ActionUpdate
	return auditProjectCredentials(ctx, db, ev, projectID, sourceOrg, "project_moved", disabled, revoked)
}

// Keep the revocation in the organization that owned the credentials, in the same transaction.
func auditProjectCredentials(ctx context.Context, db *pgdoc.DB, ev audit.AuditEvent, projectID, orgID, reason string, accounts, tokens int64) error {
	if accounts == 0 && tokens == 0 {
		return nil
	}
	if err := db.C("auditEvent").Ensure(ctx); err != nil {
		return err
	}
	ev.EventContext, ev.OrganizationID, ev.ProjectID = audit.ContextProject, orgID, projectID
	ev.ResourceType, ev.ResourceID, ev.Outcome = "PROJECT_CREDENTIALS", projectID, audit.OutcomeSuccess
	ev.ResourceMetadata = map[string]any{"reason": reason, "serviceAccounts": accounts, "revokedTokens": tokens}
	return audit.NewRepo(db).Insert(ctx, ev)
}
