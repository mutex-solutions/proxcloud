package project

// e2b_keys.go — sandbox API keys, the E2B_API_KEY of the E2B-compatible API (e2b.go):
//
//	GET    /api/v1/project/{id}/sandbox-api-keys        list the project's keys (no secrets)
//	POST   /api/v1/project/{id}/sandbox-api-keys        mint a key {name?}; the key is returned ONCE. With several
//	                                                    sandbox providers x-service-id or ?serviceId= names the key's
//	DELETE /api/v1/project/{id}/sandbox-api-keys/{keyId} revoke a key
//
// A key is bound to ONE project (E2B's keys are team-scoped and carry no project) and to one sandbox provider of it, and
// acts as its member or service account owner, re-checked on every call. Only its SHA-256 is stored (sandbox_api_keys,
// _id = hash), so a database read never yields a usable key. The `e2b_` prefix keeps older SDK
// releases, which validated the prefix, working.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	sandboxKeyPrefix = "e2b_"
	// Older replicas only read e2b_ followed by exactly 40 characters. Keep the SDK's e2b_ prefix.
	serviceSandboxKeyPrefix = "e2b_sa_"
	// Older replicas list and revoke any row whose projectId matches, without looking at its kind.
	serviceSandboxProjectField = "serviceProjectId"
)

// SetSandboxKeys wires the sandbox_api_keys collection (nil = the E2B API rejects every key).
func (h *Handler) SetSandboxKeys(s *pgdoc.Store) { h.sbKeys = s }

type sandboxKey struct {
	ID               string     `json:"id"` // sha256(key), hex
	ProjectID        string     `json:"projectId"`
	ServiceID        string     `json:"serviceId,omitempty"` // the sandbox provider its sandboxes and templates are on
	Sub              string     `json:"sub,omitempty"`
	Kind             string     `json:"kind,omitempty"`
	ServiceAccountID string     `json:"serviceAccountId,omitempty"`
	MadeBy           string     `json:"madeBy,omitempty"`
	Name             string     `json:"name"`
	Hint             string     `json:"hint"` // e2b_1234…abcd
	CreatedAt        *time.Time `json:"createdAt"`
	LastUsedAt       *time.Time `json:"lastUsedAt,omitempty"`
}

func hashSandboxKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (h *Handler) lookupSandboxKey(ctx context.Context, key string) (*sandboxKey, error) {
	serviceKey := strings.HasPrefix(key, serviceSandboxKeyPrefix) && len(key) == len(serviceSandboxKeyPrefix)+40
	if h.sbKeys == nil || !serviceKey && (!strings.HasPrefix(key, sandboxKeyPrefix) || len(key) != len(sandboxKeyPrefix)+40) {
		return nil, nil
	}
	var row struct {
		sandboxKey
		ServiceProjectID string `json:"serviceProjectId"`
	}
	id := hashSandboxKey(key)
	found, err := h.sbKeys.Get(ctx, id, &row)
	if err != nil || !found {
		return nil, err
	}
	if serviceKey {
		if row.Kind != serviceAccountKind || row.ServiceAccountID == "" || row.Sub != "" || row.ServiceProjectID == "" {
			return nil, nil
		}
		row.ProjectID = row.ServiceProjectID
	} else if row.Kind != "" || row.ServiceAccountID != "" {
		return nil, nil
	}
	row.ID = id
	return &row.sandboxKey, nil
}

// touchLastUsed records the last use of a key or token, at most once a minute (best-effort, async). The row was just
// read, so a use within the minute costs neither a goroutine nor a write.
func touchLastUsed(rows *pgdoc.Store, id string, last *time.Time) {
	touch(rows, id, "lastUsedAt", last, pgdoc.M{})
}

// touch writes the time in field, and set with it, at most once a minute and without holding up the request.
func touch(rows *pgdoc.Store, id, field string, last *time.Time, set pgdoc.M) {
	if !touchDue(last, time.Now()) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		now := time.Now().UTC()
		set[field] = now
		_, _ = rows.SetFields(ctx,
			pgdoc.M{"_id": id, "$or": []pgdoc.M{{field: pgdoc.M{"$exists": false}}, {field: pgdoc.M{"$lt": now.Add(-time.Minute)}}}},
			set, nil)
	}()
}

func touchDue(last *time.Time, now time.Time) bool {
	return last == nil || last.Before(now.Add(-time.Minute))
}

func (h *Handler) sandboxKeyProject(w http.ResponseWriter, r *http.Request) (*Project, *user.User, bool) {
	if h.sbKeys == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "sandbox API keys are not configured")
		return nil, nil, false
	}
	if chi.URLParam(r, "accountId") != "" {
		return h.serviceLoginOwner(w, r)
	}
	u, ok := h.principal(w, r)
	if !ok {
		return nil, nil, false
	}
	p, ok := h.ownProject(w, r, u, rbac.ProjectCloudResourceManage)
	return p, u, ok
}

// sandboxKeyAudit emits a PROJECT event for a key create/revoke (never the key itself). sub is the member it acts for.
func (h *Handler) sandboxKeyAudit(u *user.User, p *Project, action, keyID, name, sub, accountID string) {
	ev := projectEvent(u)
	ev.EventContext = audit.ContextProject
	ev.Action = action
	ev.ResourceType = audit.ResourceProject
	ev.ResourceID = p.ID
	ev.ResourceDisplayName = p.Name
	ev.OrganizationID = p.OrganizationID
	ev.ProjectID = p.ID
	ev.ResourceMetadata = map[string]any{"field": "sandboxApiKey", "keyId": keyID[:min(12, len(keyID))], "name": name}
	if accountID != "" {
		ev.ResourceMetadata["serviceAccountId"] = accountID
	} else {
		ev.ResourceMetadata["member.sub"] = sub
	}
	ev.Outcome = audit.OutcomeSuccess
	h.audit.LogAsync(ev)
}

func sandboxKeyOwner(filter pgdoc.M, projectID, accountID string) {
	if accountID == "" {
		filter["projectId"], filter["kind"] = projectID, nil // Unmarked keys are owned by a member.
	} else {
		delete(filter, "projectId")
		filter[serviceSandboxProjectField], filter["kind"], filter["serviceAccountId"] = projectID, serviceAccountKind, accountID
	}
}

func (h *Handler) sandboxKeyList(w http.ResponseWriter, r *http.Request) {
	p, _, ok := h.sandboxKeyProject(w, r)
	if !ok {
		return
	}
	of, _, err := h.listLocation(r, p)
	if err != nil {
		h.fail(w, err)
		return
	}
	accountID := chi.URLParam(r, "accountId")
	sandboxKeyOwner(of, p.ID, accountID)
	var keys []sandboxKey
	if err := h.sbKeys.Find(r.Context(), of, &keys, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime))); err != nil {
		h.fail(w, err)
		return
	}
	if keys == nil {
		keys = []sandboxKey{}
	}
	if accountID != "" {
		for i := range keys {
			keys[i].ProjectID = p.ID
		}
	}
	httpx.OK(w, keys)
}

func (h *Handler) sandboxKeyCreate(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.sandboxKeyProject(w, r)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	accountID := chi.URLParam(r, "accountId")
	if accountID == "" {
		if !httpx.DecodeOptional(w, r, &req) {
			return
		}
	} else {
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != io.EOF && (err != nil || dec.Decode(new(any)) != io.EOF) {
			h.fail(w, httpx.BadRequest("Expected {name?}."))
			return
		}
	}
	req.Name = strings.TrimSpace(req.Name)
	if len(req.Name) > 100 {
		h.fail(w, httpx.BadRequest("name must be at most 100 characters"))
		return
	}
	prefix := sandboxKeyPrefix
	if accountID != "" {
		prefix = serviceSandboxKeyPrefix
	}
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		h.fail(w, err)
		return
	}
	key := prefix + hex.EncodeToString(b)
	now := time.Now().UTC()
	id := hashSandboxKey(key)
	hint := key[:len(prefix)+4] + "…" + key[len(key)-4:]
	out := map[string]any{"id": id, "key": key, "name": req.Name, "hint": hint, "createdAt": now}
	issue := func(ctx context.Context) error {
		svcID, err := h.sandboxPlace(r.WithContext(ctx), p, "sandboxes", nil)
		if err != nil {
			return err
		}
		doc := pgdoc.M{"_id": id, "name": req.Name, "hint": hint, "createdAt": now}
		if accountID == "" {
			doc["projectId"], doc["sub"] = p.ID, u.Sub
		} else {
			// Legacy provider stamping only sees member keys. Bind an account key to a provider at issue.
			if svcID == "" {
				return httpx.BadRequest("Attach a sandbox provider before issuing a service account key.")
			}
			sandboxKeyOwner(doc, p.ID, accountID)
			doc["madeBy"], out["madeBy"] = u.Sub, u.Sub
			out["kind"], out["serviceAccountId"], out["projectId"] = serviceAccountKind, accountID, p.ID
		}
		if svcID != "" { // none yet: the key is the first provider's that the project gets
			doc["serviceId"], out["serviceId"] = svcID, svcID
		}
		_, err = h.sbKeys.InsertOne(ctx, doc)
		return err
	}
	var err error
	if accountID == "" {
		if err = h.sbKeys.Ensure(r.Context()); err == nil {
			err = h.withAccessWrite(r, u, p, audit.ActionCreate, false, func(ctx context.Context, _ rbac.Facts) error { return issue(ctx) })
		}
	} else {
		err = h.issueServiceLogin(r, u, p, h.sbKeys, "", issue)
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	h.sandboxKeyAudit(u, p, audit.ActionCreate, id, req.Name, u.Sub, accountID)
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, out)
}

func (h *Handler) sandboxKeyDelete(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.sandboxKeyProject(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "keyId")
	accountID := chi.URLParam(r, "accountId")
	filter := pgdoc.M{"_id": id}
	sandboxKeyOwner(filter, p.ID, accountID)
	var key sandboxKey // whose it was, for the audit event
	if _, err := h.sbKeys.FindOne(r.Context(), filter, &key); err != nil {
		h.fail(w, err)
		return
	}
	deleted, err := h.sbKeys.DeleteOne(r.Context(), filter)
	if err != nil {
		h.fail(w, err)
		return
	}
	if deleted {
		h.sandboxKeyAudit(u, p, audit.ActionDelete, id, key.Name, key.Sub, accountID)
	}
	httpx.OK(w, map[string]any{})
}
