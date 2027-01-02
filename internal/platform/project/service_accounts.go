package project

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// projectMoved is why an account is off after its project went to another organization.
const projectMoved = "project_moved"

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
	return sa.Level != "metrics" && len(keys) > 0 && rbac.Covers(rbac.TokenPermissions(sa.Level), keys)
}

func (sa storedServiceAccount) view(p *Project) serviceAccount {
	if sa.OrganizationID != p.OrganizationID {
		sa.Disabled, sa.DisabledReason = true, projectMoved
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
	// Before removing a member, list the accounts for which they have seen a credential that has
	// not expired, or added a workload, which goes on getting tokens.
	if sub := r.URL.Query().Get("tokenMadeBy"); sub != "" {
		now := time.Now().UTC()
		var ids []string
		for _, query := range []struct {
			store  *pgdoc.Store
			field  string
			filter pgdoc.M
		}{
			{h.accessTokens, "principal.id", pgdoc.M{"projectId": p.ID, "principal.type": serviceAccountKind, "expiresAt": pgdoc.M{"$gt": now}}},
			{h.regTokens, "serviceAccountId", pgdoc.M{"projectId": p.ID, "kind": registry.KindServiceAccount,
				"$or": []pgdoc.M{{"expiresAt": nil}, {"expiresAt": pgdoc.M{"$gt": now}}}}},
			{h.sbKeys, "serviceAccountId", pgdoc.M{serviceSandboxProjectField: p.ID, "kind": serviceAccountKind}},
			{h.accessTokens.DB().C(workloadRules), "serviceAccountId", pgdoc.M{"projectId": p.ID, "organizationId": p.OrganizationID}},
		} {
			if query.store == nil {
				continue
			}
			query.filter["madeBy"] = sub
			matches, err := query.store.Distinct(r.Context(), query.field, query.filter)
			if err != nil {
				h.fail(w, httpx.AccessUnchecked(err))
				return
			}
			ids = append(ids, matches...)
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
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 100 || len(keys) == 0 || req.Level == "metrics" {
		h.fail(w, httpx.BadRequest("Use a name of 1 to 100 characters and a level of read, manage or full."))
		return
	}
	sa := serviceAccount{ID: "sa_" + pgdoc.NewID(), ProjectID: p.ID, Name: req.Name, Level: req.Level, MadeBy: u.Sub, CreatedAt: time.Now().UTC()}
	err := h.writeAccess(r, u, p, audit.ActionCreate, "SERVICE_ACCOUNT", sa.ID, map[string]any{"name": sa.Name, "level": sa.Level}, func(ctx context.Context, f rbac.Facts) error {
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
	meta := map[string]any{"newDisabled": *req.Disabled}
	err := h.writeAccess(r, u, p, audit.ActionUpdate, "SERVICE_ACCOUNT", id, meta, func(ctx context.Context, f rbac.Facts) error {
		sa, err := h.getServiceAccount(ctx, p, id)
		if err != nil {
			return err
		}
		result = sa
		meta["name"], meta["oldDisabled"] = sa.Name, sa.Disabled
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
			if sa.DisabledReason == projectMoved {
				// The rules were made in another organization. An older portal moves a project without deleting them.
				if err := dropWorkloadRules(ctx, h.accessTokens.DB(), pgdoc.M{"projectId": p.ID, "serviceAccountId": id}); err != nil {
					return err
				}
			}
			set["organizationId"] = p.OrganizationID
			unset = []string{"disabledReason"}
			result.DisabledReason = ""
		}
		// A new organization must issue its own tokens. Never revive one on enable.
		if err := h.revokeAccountCredentials(ctx, p.ID, id); err != nil {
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
	err := h.writeAccess(r, u, p, audit.ActionDelete, "SERVICE_ACCOUNT", id, map[string]any{}, func(ctx context.Context, _ rbac.Facts) error {
		deleted, err := h.accessTokens.DB().C("service_accounts").DeleteOne(ctx, pgdoc.M{"_id": id, "projectId": p.ID})
		if err != nil {
			return err
		}
		if !deleted {
			return httpx.NotFound("Service account not found")
		}
		if err := dropWorkloadRules(ctx, h.accessTokens.DB(), pgdoc.M{"projectId": p.ID, "serviceAccountId": id}); err != nil {
			return err
		}
		return h.revokeAccountCredentials(ctx, p.ID, id)
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]any{})
}

// activeLoginAccount checks the same owner for every registry pass or sandbox call.
func (h *Handler) activeLoginAccount(ctx context.Context, p *Project, id string) (serviceAccount, error) {
	if h.accessTokens == nil || p.Deleting() || id == "" {
		return serviceAccount{}, nil
	}
	sa, err := h.getServiceAccount(ctx, p, id)
	var he *httpx.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound {
		return serviceAccount{}, nil
	}
	if err != nil || sa.ID != id || sa.Disabled || !sa.covers("read") {
		return serviceAccount{}, err
	}
	return sa, nil
}

func (h *Handler) serviceLoginOwner(w http.ResponseWriter, r *http.Request) (*Project, *user.User, bool) {
	p, u, ok := h.accessOwner(w, r, true)
	if ok {
		if _, err := h.getServiceAccount(r.Context(), p, chi.URLParam(r, "accountId")); err != nil {
			h.fail(w, err)
			return nil, nil, false
		}
	}
	return p, u, ok
}

func (h *Handler) issueServiceLogin(r *http.Request, u *user.User, p *Project, store *pgdoc.Store, level string, issue func(context.Context) error) error {
	if h.tokenMaxDays <= 0 {
		return httpx.Forbidden("The operator has disabled new service account credentials.")
	}
	if err := store.Ensure(r.Context()); err != nil {
		return err
	}
	return h.withAccessWrite(r, u, p, audit.ActionCreate, true, func(ctx context.Context, f rbac.Facts) error {
		sa, err := h.getServiceAccount(ctx, p, chi.URLParam(r, "accountId"))
		if err != nil {
			return err
		}
		// Sandbox keys inherit the account's level, but never give out project API credentials.
		if level == "" {
			level = "read"
			if sa.covers("manage") {
				level = "manage"
			}
		}
		if sa.Disabled || !sa.covers(level) {
			return httpx.Forbidden("The service account is disabled or does not hold this level.")
		}
		if err := canGrantLevel(f, p, rbac.TokenPermissions(level)); err != nil {
			return err
		}
		return issue(ctx)
	})
}

func (h *Handler) revokeAccountCredentials(ctx context.Context, projectID, accountID string) error {
	if _, err := h.accessTokens.DeleteMany(ctx, tokenPrincipal{serviceAccountKind, accountID}.tokens(projectID)); err != nil {
		return err
	}
	_, err := revokeServiceLogins(ctx, h.accessTokens.DB(), projectID, accountID, true)
	return err
}

// revokeServiceLogins joins the transaction that revokes access tokens. It never matches a member's credential.
func revokeServiceLogins(ctx context.Context, db *pgdoc.DB, projectID, accountID string, keepRegistryUse bool) (int64, error) {
	tx, err := db.Tx(ctx)
	if err != nil {
		return 0, err
	}
	var revoked int64
	for _, entry := range []struct{ table, kind, projectField string }{
		{"registry_tokens", registry.KindServiceAccount, "projectId"},
		{"sandbox_api_keys", serviceAccountKind, serviceSandboxProjectField},
	} {
		// The caller holds the project lock. If a table is not there yet, no login could have been issued.
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", entry.table).Scan(&exists); err != nil {
			return 0, err
		}
		if !exists {
			continue
		}
		filter := pgdoc.M{entry.projectField: projectID, "kind": entry.kind}
		if accountID != "" {
			filter["serviceAccountId"] = accountID
		}
		store := db.C(entry.table)
		var registries []string
		if keepRegistryUse && entry.table == "registry_tokens" {
			registries, err = store.Distinct(ctx, "registryId", filter)
			if err != nil {
				return 0, err
			}
		}
		n, err := store.DeleteMany(ctx, filter)
		if err != nil {
			return 0, err
		}
		// Lock token rows before markers, as in manual revocation.
		if n > 0 {
			for _, id := range registries {
				if err := rememberRegistryUse(ctx, store, projectID, id); err != nil {
					return 0, err
				}
			}
		}
		revoked += n
	}
	return revoked, nil
}

// DisableServiceAccounts joins the customer or operator move, after its project write took the row lock.
func DisableServiceAccounts(ctx context.Context, db *pgdoc.DB, projectID, sourceOrg string, ev audit.AuditEvent) error {
	accounts, tokens := db.C("service_accounts"), db.C("access_tokens")
	grants := access.NewStore(db)
	for _, store := range []*pgdoc.Store{accounts, tokens, grants.Grants, db.C(workloadRules)} {
		if err := store.Ensure(ctx); err != nil {
			return err
		}
	}
	if err := grants.DropProject(ctx, projectID); err != nil {
		return err
	}
	disabled, err := accounts.SetFields(ctx, pgdoc.M{"projectId": projectID}, pgdoc.M{"disabled": true, "disabledReason": projectMoved}, nil)
	if err != nil {
		return err
	}
	revoked, err := tokens.DeleteMany(ctx, pgdoc.M{"projectId": projectID, "principal.type": serviceAccountKind})
	if err != nil {
		return err
	}
	if err := dropWorkloadRules(ctx, db, pgdoc.M{"projectId": projectID}); err != nil {
		return err
	}
	logins, err := revokeServiceLogins(ctx, db, projectID, "", true)
	if err != nil {
		return err
	}
	ev.Action = audit.ActionUpdate
	return auditProjectCredentials(ctx, db, ev, projectID, sourceOrg, projectMoved, disabled, revoked+logins)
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
