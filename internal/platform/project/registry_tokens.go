package project

// registry_tokens.go — tokens of the project's container registry, and the registry's token service:
//
//	GET    /api/v1/project/{id}/registry/tokens            list the project's tokens (no secrets)
//	POST   /api/v1/project/{id}/registry/tokens            make one {name, push, expiresAt?}; it is returned ONCE
//	DELETE /api/v1/project/{id}/registry/tokens/{tokenId}  revoke one, by its id
//	GET    /api/v1/internal/registry/token                 the pass for one pull or push; the login is in the Basic header
//
// A token is the password of `docker login` and good for nothing else: a personal access token there would hand a CI
// job everything its member may do. Only its SHA-256 is stored (registry_tokens, _id = hash). A member's token acts as
// that member, re-checked for every pass, so a pass (5 minutes, internal/cloud/registry) is all that is left of a
// revoked token or a lost right. A service account token checks that account instead of a member.

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/internal/sandboxproxy"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	registryTokenPrefix = "pcr_"
	// registryFunctionUser and the function's id are the user name of a function's pull login. Its password is
	// sandboxproxy.RegistryPassword(pull key, user name), stored nowhere.
	registryFunctionUser = "fn."
)

var (
	registryTokenRe       = regexp.MustCompile(`^` + registryTokenPrefix + `[0-9a-f]{40}$`)
	registrySandboxUserRe = regexp.MustCompile(`^sbx-([a-z0-9]{1,40})$`)
	registryPasswordLen   = len(sandboxproxy.RegistryPassword(nil, ""))
)

// SetTokenGuard wires the sign-in rules of the organizations (sso.Service.GuardToken) for tokens that act as a member: "" lets him in,
// else it is why not. nil: the site has no such rules.
func (h *Handler) SetTokenGuard(guard func(ctx context.Context, sub string) string) {
	h.tokenGuard = guard
}

// SetRegistryTokens wires the registry_tokens collection (nil = the token service refuses every token).
func (h *Handler) SetRegistryTokens(s *pgdoc.Store) { h.regTokens = s }

type registryToken struct {
	ID        string `json:"id"` // sha256(token), hex
	ProjectID string `json:"projectId"`
	Kind      string `json:"kind"` // registry login kind
	Name      string `json:"name"`
	Hint      string `json:"hint"` // pcr_1234…abcd
	Push      bool   `json:"push"`
	// RegistryID is the registry at issue, absent on older tokens and function builds.
	// Repository, Tag and RefID are a build's: one repository, one tag (none for a source) and the attempt.
	// ServiceID, RefID and Namespace are a cluster's: its provider, its external id there, and the namespace that has the
	// token (registry_cluster.go).
	RegistryID       string     `json:"registryId,omitempty"`
	Repository       string     `json:"repository,omitempty"`
	Tag              string     `json:"tag,omitempty"`
	ServiceID        string     `json:"serviceId,omitempty"`
	RefID            string     `json:"refId,omitempty"`
	Namespace        string     `json:"namespace,omitempty"`
	Sub              string     `json:"sub,omitempty"` // the member who made a KindUser token
	ServiceAccountID string     `json:"serviceAccountId,omitempty"`
	MadeBy           string     `json:"madeBy,omitempty"` // issuer of a service account token, not its owner
	CreatedAt        time.Time  `json:"createdAt"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"`
	LastUsedAt       *time.Time `json:"lastUsedAt,omitempty"`
}

func (t *registryToken) expired(now time.Time) bool {
	return t.ExpiresAt != nil && !now.Before(*t.ExpiresAt)
}

// Account logins use a separate lookup ID. Existing registry fronts accept only pcr_ tokens,
// but older API replicas look up only the plain digest and cannot find an account's row.
func serviceRegistryTokenID(secret string) string { return hashSandboxKey("service_account/" + secret) }

// newRegistryToken stores t under a new secret and returns the secret. The project is read again under its row lock: one
// suspended or deleted since the caller's read gets no token, and a deletion that starts later finds the row. So is the
// cluster of a cluster's token.
func (h *Handler) newRegistryToken(ctx context.Context, t *registryToken) (string, error) {
	random, err := randomHex(20)
	if err != nil {
		return "", err
	}
	secret := registryTokenPrefix + random
	t.ID, t.Hint, t.CreatedAt = hashSandboxKey(secret), secret[:8]+"…"+secret[len(secret)-4:], time.Now().UTC()
	if t.Kind == registry.KindServiceAccount {
		t.ID = serviceRegistryTokenID(secret)
	}
	if err := h.regTokens.Ensure(ctx); err != nil { // a transaction makes no table on the way
		return "", err
	}
	err = h.regTokens.DB().WithTx(ctx, func(ctx context.Context) error {
		var p Project
		found, err := h.regTokens.DB().C("project").GetForUpdate(ctx, t.ProjectID, &p)
		if err != nil {
			return err
		}
		if !found {
			return httpx.NotFound(fmt.Sprintf("The project with id %s was not found. ", t.ProjectID))
		}
		if err := refuseNewUsage(&p); err != nil {
			return err
		}
		es, err := h.registryTakesTokens(ctx, &p, t.RegistryID)
		// A registry selected before the lock may no longer be attached.
		if t.Kind != registry.KindBuild && (errors.Is(err, errNoRegistry) || err == nil && t.RegistryID != es.ID) {
			return conflict("The project's registry changed. Try again")
		}
		if err != nil {
			return err
		}
		if t.templateAttempt() {
			if err := h.registryTemplates(ctx, &p, es); err != nil {
				return err
			}
		}
		if t.Kind == registry.KindBuild && strings.HasPrefix(t.Repository, t.ProjectID+"/"+registry.FunctionsPath) {
			// Serialize issuance with saveAttempt's closure and revocation.
			var b buildRecord
			_, found, err := h.buildStore().FindOneForUpdate(ctx, pgdoc.M{"projectId": t.ProjectID, "openAttempt": t.RefID}, &b)
			if err != nil {
				return err
			}
			if !found || b.activeAttempt() == nil || b.State != functionBuildBuilding || b.RegistryID != t.RegistryID ||
				b.repository() != t.Repository || t.Tag != functionBuildTag(t.RefID) {
				return errBuildDeferred
			}
		}
		if t.Kind == registry.KindCluster {
			_, found, err := h.regTokens.DB().C("cloudResource").FindOneForUpdate(ctx, registryTokenCluster(t), &cloud.CloudResource{})
			if err != nil {
				return err
			}
			if !found {
				return errNoSuchCluster
			}
		}
		var ownerField, ownerID string
		switch t.Kind {
		case registry.KindUser:
			ownerField, ownerID = "sub", t.Sub
		case registry.KindServiceAccount:
			ownerField, ownerID = "serviceAccountId", t.ServiceAccountID
		}
		if ownerField != "" { // Only customer-owned tokens count, across all of the project's registries.
			live := pgdoc.M{"projectId": t.ProjectID, "kind": t.Kind, ownerField: ownerID,
				"$or": []pgdoc.M{{"expiresAt": nil}, {"expiresAt": pgdoc.M{"$gt": time.Now().UTC()}}}}
			if n, err := h.regTokens.Count(ctx, live); err != nil {
				return err
			} else if n >= maxLiveTokens {
				return conflict(fmt.Sprintf("This owner already has %d or more live registry tokens in the project. Revoke one that is no longer used.", maxLiveTokens))
			}
		}
		_, err = h.regTokens.InsertOne(ctx, t)
		return err
	})
	if err != nil {
		return "", err
	}
	return secret, nil
}

// IssueRegistryToken makes the login of one build attempt: it pulls and pushes one repository, writes a manifest there
// under one tag only (the pass names the tag; what stands in front of the registry has to hold it), and ends at expiresAt.
// RevokeRegistryTokens ends it sooner.
func (h *Handler) IssueRegistryToken(ctx context.Context, projectID, repository, tag string, expiresAt time.Time, attemptID string) (string, error) {
	// An empty repository or tag would mean every one.
	if !registry.InProject(projectID, repository) || !registry.ValidTag(tag) || attemptID == "" || !expiresAt.After(time.Now()) {
		return "", fmt.Errorf("registry token of attempt %q: repository %q, tag %q, end %s", attemptID, repository, tag, expiresAt)
	}
	return h.newRegistryToken(ctx, &registryToken{ProjectID: projectID, Kind: registry.KindBuild, Name: attemptID, Push: true,
		Repository: repository, Tag: tag, RefID: attemptID, ExpiresAt: &expiresAt})
}

// IssueTemplateRegistryToken is for one source (empty tag, pull only) or the destination of one template attempt.
// Unlike a function build, both logins must name the registry. No worker requests them yet.
func (h *Handler) IssueTemplateRegistryToken(ctx context.Context, projectID, registryID, repository, tag string, expiresAt time.Time, attemptID string) (string, error) {
	t := &registryToken{ProjectID: projectID, RegistryID: registryID, Kind: registry.KindBuild, Name: attemptID, Push: tag != "",
		Repository: repository, Tag: tag, RefID: attemptID, ExpiresAt: &expiresAt}
	if !t.validTemplateAttempt() || t.expired(time.Now()) {
		return "", fmt.Errorf("invalid registry login for template attempt %q", attemptID)
	}
	return h.newRegistryToken(ctx, t)
}

func (t *registryToken) templateAttempt() bool {
	return t.Kind == registry.KindBuild && (!t.Push || strings.HasPrefix(t.Repository, "t/"))
}

func (t *registryToken) validTemplateAttempt() bool {
	if t.RegistryID == "" || t.RefID == "" || t.ExpiresAt == nil {
		return false
	}
	template := registry.TemplateRepo(t.ProjectID, t.Repository)
	if t.Push {
		return template && registry.ValidTag(t.Tag)
	}
	return t.Tag == "" && (template || registry.InProject(t.ProjectID, t.Repository))
}

// registryTemplates checks the pair at issue and again for each pass. The registry names the sandbox provider
// only once its front and meter support templates. A host name or another sandbox at the site is not enough.
func (h *Handler) registryTemplates(ctx context.Context, p *Project, es *externalservice.ExternalService) error {
	cfg, _ := es.Config["registry"].(map[string]any)
	sandboxID, _ := cfg["templateSandboxId"].(string)
	installation := es.OwningInstallation()
	denied := registryDenied("this project has no template registry here")
	if installation == "" || !p.HasService(sandboxID) {
		return denied
	}
	db := h.regTokens.DB()
	ok, err := db.C("platformInstallation").Exists(ctx, pgdoc.M{
		"_id": installation, "status.providers.registry": es.ID, "status.providers.sandbox": sandboxID,
	})
	if err == nil && ok {
		ok, err = db.C("externalService").Exists(ctx, pgdoc.M{
			"_id": sandboxID, "config.provider": "sandbox", "config.platformInstallationId": installation, "config.platformReplaced": nil,
		})
	}
	if err == nil && !ok {
		return denied
	}
	return err
}

// RevokeRegistryTokens deletes the logins issued for a build attempt.
func (h *Handler) RevokeRegistryTokens(ctx context.Context, projectID, attemptID string) error {
	if err := h.regTokens.Ensure(ctx); err != nil { // no login was ever issued here: the delete would fail the caller's transaction
		return err
	}
	_, err := h.regTokens.DeleteMany(ctx, pgdoc.M{"projectId": projectID, "kind": registry.KindBuild, "refId": attemptID})
	return err
}

// ---- the project's routes ----------------------------------------------------------------------

func (h *Handler) registryTokenProject(w http.ResponseWriter, r *http.Request) (*Project, *user.User, bool) {
	if h.regTokens == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "registry tokens are not configured")
		return nil, nil, false
	}
	if chi.URLParam(r, "accountId") != "" {
		return h.serviceLoginOwner(w, r)
	}
	u, ok := h.principal(w, r)
	if !ok {
		return nil, nil, false
	}
	p, ok := h.ownProject(w, r, u, rbac.ProjectCloudResourceAPIAcc)
	return p, u, ok
}

const registryDisabled = "the registry takes no images at the moment: it was disabled by the platform operator"

// registryTakesTokens is the container registry a new token of the project is for. It refuses one when the project is
// attached to none, or to a disabled one.
func (h *Handler) registryTakesTokens(ctx context.Context, p *Project, named string) (*externalservice.ExternalService, error) {
	es, err := h.registryOf(ctx, p, named, nil)
	switch {
	case err != nil:
		return nil, err
	case es == nil:
		return nil, errNoRegistry
	case es.IsDisabled():
		return nil, conflict(registryDisabled)
	}
	return es, nil
}

// customerRegistry checks the destination and offer before locking the project or contacting a cluster.
func (h *Handler) customerRegistry(ctx context.Context, p *Project, es *externalservice.ExternalService) (*externalservice.ExternalService, error) {
	if es == nil {
		return nil, errNoRegistry
	}
	if es.IsDisabled() {
		return nil, conflict(registryDisabled)
	}
	if es.Offered("registry") {
		return es, nil
	}
	// Refuse only when both reads show no use. Older tokens did not name a registry.
	used, err := h.regTokens.Exists(ctx, pgdoc.M{
		"projectId": p.ID, "kind": pgdoc.M{"$in": []string{registry.KindUser, registry.KindServiceAccount, registry.KindCluster, "revoked"}},
		"$or": []pgdoc.M{{"registryId": es.ID}, {"registryId": nil}},
	})
	if err != nil || used {
		return es, nil
	}
	ctx, cancel := context.WithTimeout(ctx, registryPingTimeout)
	defer cancel()
	repos, err := h.projectRepositories(ctx, es, p.ID)
	if err == nil && len(repos) == 0 {
		return nil, requireOffer(es, "registry")
	}
	return es, nil
}

// registryAudit is the event of a change in the project's registry; the caller says what changed.
func registryAudit(u *user.User, p *Project, action string) audit.AuditEvent {
	return newProjectEvent(u, p, action)
}

// registryTokenAudit records who made or revoked a token (never the token itself).
func (h *Handler) registryTokenAudit(u *user.User, p *Project, action string, t *registryToken) {
	ev := registryAudit(u, p, action)
	ev.ResourceMetadata = map[string]any{"field": "registryToken", "tokenId": t.ID[:12], "name": t.Name, "push": t.Push}
	if t.Sub != "" { // whom it acts for: another member may revoke it
		ev.ResourceMetadata["member.sub"] = t.Sub
	}
	if t.ServiceAccountID != "" {
		ev.ResourceMetadata["serviceAccountId"] = t.ServiceAccountID
	}
	h.audit.LogAsync(ev)
}

// customerRegistryTokens leaves out the logins of builds, which are the platform's.
func customerRegistryTokens(projectID string, elsewhere ...string) pgdoc.M {
	filter := pgdoc.M{"projectId": projectID, "kind": pgdoc.M{"$in": []string{registry.KindUser, registry.KindCluster}}}
	if len(elsewhere) > 0 {
		// serviceId on a cluster's token is the cluster provider, not its registry.
		filter["registryId"] = pgdoc.M{"$nin": elsewhere}
	}
	return filter
}

func (h *Handler) registryTokenList(w http.ResponseWriter, r *http.Request) {
	p, _, ok := h.registryTokenProject(w, r)
	if !ok {
		return
	}
	_, elsewhere, err := h.listLocation(r, p)
	if err != nil {
		h.fail(w, err)
		return
	}
	// The console has no page for a registry that is switched off: its tokens show in every location, to be revoked.
	elsewhere = slices.DeleteFunc(elsewhere, func(id string) bool {
		es, err := h.esSvc.Get(r.Context(), id)
		return err == nil && es.IsRegistry() && !es.RegistryEnabled()
	})
	named, err := namedService(r, p)
	if err != nil {
		h.fail(w, err)
		return
	}
	if named != "" {
		for _, id := range p.ServiceIDs() {
			if id != named {
				elsewhere = append(elsewhere, id)
			}
		}
	}
	filter := customerRegistryTokens(p.ID, elsewhere...)
	if id := chi.URLParam(r, "accountId"); id != "" {
		filter["kind"], filter["serviceAccountId"] = registry.KindServiceAccount, id
	}
	tokens := []registryToken{}
	if err := h.regTokens.Find(r.Context(), filter, &tokens, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime))); err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, tokens)
}

func (h *Handler) registryTokenCreate(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.registryTokenProject(w, r)
	if !ok {
		return
	}
	var req struct {
		Name      string     `json:"name"`
		Push      bool       `json:"push"`
		ExpiresAt *time.Time `json:"expiresAt"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields() // a misspelt expiresAt would make a token without an end
	if err := dec.Decode(&req); err != nil {
		h.fail(w, httpx.BadRequest("the body must be {name, push, expiresAt?}, with expiresAt as an RFC 3339 time"))
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 100 {
		h.fail(w, httpx.BadRequest("name must be 1 to 100 characters"))
		return
	}
	t := &registryToken{ProjectID: p.ID, Kind: registry.KindUser, Name: req.Name, Push: req.Push, Sub: u.Sub, ExpiresAt: req.ExpiresAt}
	if t.expired(time.Now()) {
		h.fail(w, httpx.BadRequest("expiresAt must be in the future"))
		return
	}
	es, err := h.registryTarget(r, p)
	if err == nil {
		es, err = h.customerRegistry(r.Context(), p, es)
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	t.RegistryID = es.ID
	var secret string
	issue := func(ctx context.Context) error {
		var err error
		secret, err = h.newRegistryToken(ctx, t)
		return err
	}
	if id := chi.URLParam(r, "accountId"); id != "" {
		t.Kind, t.Sub, t.ServiceAccountID, t.MadeBy = registry.KindServiceAccount, "", id, u.Sub
		level := "read"
		if t.Push {
			level = "manage"
		}
		err = h.issueServiceLogin(r, u, p, h.regTokens, level, issue)
	} else {
		err = h.users.GrantToGuest(r.Context(), u, issue)
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	h.registryTokenAudit(u, p, audit.ActionCreate, t)
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, struct {
		registryToken
		Token string `json:"token"`
	}{*t, secret})
}

func (h *Handler) registryTokenDelete(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.registryTokenProject(w, r)
	if !ok {
		return
	}
	_, several, err := h.registryChoices(r.Context(), p, nil)
	if err != nil {
		h.fail(w, err)
		return
	}
	filter := customerRegistryTokens(p.ID)
	if several {
		q := r.URL.Query()
		if q.Has("serviceId") && q.Get("serviceId") == "" {
			h.fail(w, httpx.BadRequest("serviceId must not be empty"))
			return
		}
		named := cmp.Or(r.Header.Get("x-service-id"), q.Get("serviceId"))
		if named == "" && !q.Has("location") {
			h.fail(w, errSeveralRegistries)
			return
		}
		elsewhere, err := h.registryWriteLocation(r, p, named)
		if err != nil {
			h.fail(w, err)
			return
		}
		// A token ID selects the login. An unlocated or detached registry must be named rather than inferred from location.
		ids := []string{named}
		if q.Has("location") {
			ids = p.ServiceIDs()
			ids = slices.DeleteFunc(ids, func(id string) bool {
				return (named != "" && id != named) || slices.Contains(elsewhere, id)
			})
		}
		filter["$or"] = []pgdoc.M{{"registryId": pgdoc.M{"$in": ids}}, {"registryId": nil}}
	}
	if id := chi.URLParam(r, "accountId"); id != "" {
		filter["kind"], filter["serviceAccountId"] = registry.KindServiceAccount, id
	}
	filter["_id"] = chi.URLParam(r, "tokenId")
	tokens, err := h.revokeCustomerRegistryTokens(r.Context(), p, filter)
	if err != nil {
		h.fail(w, err)
		return
	}
	if len(tokens) == 0 {
		httpx.Err(w, http.StatusNotFound, http.StatusNotFound, "registry token not found")
		return
	}
	h.registryTokenAudit(u, p, audit.ActionDelete, &tokens[0])
	httpx.OK(w, map[string]any{})
}

// A member can revoke one login, or a cluster deletion can revoke several.
// Remove the hashes even for older replicas and keep one non-login row per registry.
func (h *Handler) revokeCustomerRegistryTokens(ctx context.Context, p *Project, filter pgdoc.M) ([]registryToken, error) {
	var tokens []registryToken
	if err := h.regTokens.Find(ctx, filter, &tokens); err != nil || len(tokens) == 0 {
		return nil, err
	}
	registries := map[string]bool{}
	for _, t := range tokens {
		registries[t.RegistryID] = true
	}
	// A detached or unreadable provider must not prevent revoking older tokens.
	if registries[""] {
		if es, _ := h.registryOf(ctx, p, "", nil); es != nil {
			delete(registries, "")
			registries[es.ID] = true
		}
	}
	err := h.regTokens.DB().WithTx(ctx, func(ctx context.Context) error {
		n, err := h.regTokens.DeleteMany(ctx, filter)
		if err != nil || n == 0 {
			tokens = nil
			return err
		}
		for _, id := range slices.Sorted(maps.Keys(registries)) {
			if err := rememberRegistryUse(ctx, h.regTokens, p.ID, id); err != nil {
				return err
			}
		}
		return nil
	})
	return tokens, err
}

func rememberRegistryUse(ctx context.Context, tokens *pgdoc.Store, projectID, registryID string) error {
	return org.RememberRegistryUse(ctx, tokens, projectID, registryID)
}

// ---- the token service -------------------------------------------------------------------------

// registryRefusal is an answer of the token service that docker prints: 401 asks for another login, 403 says why not.
type registryRefusal struct {
	status int
	msg    string
}

func (e registryRefusal) Error() string { return e.msg }

var errRegistryLogin = registryRefusal{http.StatusUnauthorized, "unknown, revoked or expired registry token"}

func registryDenied(msg string) error { return registryRefusal{http.StatusForbidden, msg} }

// registryPass: GET /internal/registry/token?service=<registry host>&scope=repository:<name>:pull,push (scope repeats,
// or holds several with a space between), the token authentication of the distribution project. pkg/auth lets the path
// through: the login in the Basic header is the only proof, whoever carries it. A client that asks with a POST first gets
// the router's 405 and falls back to GET.
func (h *Handler) registryPass(w http.ResponseWriter, r *http.Request) {
	var scopes []string
	for _, s := range r.URL.Query()["scope"] {
		scopes = append(scopes, strings.Fields(s)...)
	}
	pass, expires, err := h.registryPassFor(r, scopes)
	now := time.Now().UTC()
	left := int(expires.Sub(now).Seconds())
	if err == nil && left < 1 {
		err = errRegistryLogin // it ended while its project and member were read
	}
	if err != nil {
		var no registryRefusal
		if !errors.As(err, &no) {
			if he := (*httpx.HTTPError)(nil); errors.As(err, &he) && he.Cause != nil {
				err = he.Cause
			}
			slog.Error("registry token service", "err", err)
			no = registryRefusal{http.StatusServiceUnavailable, "the registry's token service is not available, try again"}
		}
		code := map[int]string{http.StatusUnauthorized: "UNAUTHORIZED", http.StatusForbidden: "DENIED"}[no.status]
		if no.status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
		}
		if code == "" {
			code = "UNKNOWN"
		}
		registryJSON(w, no.status, map[string]any{"errors": []any{map[string]any{"code": code, "message": no.msg}}})
		return
	}
	registryJSON(w, http.StatusOK, map[string]any{"token": pass, "access_token": pass, // the second name is OAuth's
		"expires_in": left, "issued_at": now.Format(time.RFC3339)})
}

func registryJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// registryPassFor proves the login and signs what it has of the scopes. Reject unknown shapes before reading
// anything. A limit per address would lock out the neighbours behind it.
func (h *Handler) registryPassFor(r *http.Request, scopes []string) (string, time.Time, error) {
	ctx, none := r.Context(), time.Time{}
	// The pass counts from here: a login revoked right after it was read is out PassLifetime later, however long the rest takes.
	begun := time.Now()
	name, secret, _ := r.BasicAuth()
	fnID, isFn := strings.CutPrefix(name, registryFunctionUser)
	host := r.URL.Query().Get("service")

	var tok registryToken
	var used *pgdoc.Store
	stored := registryTokenRe.MatchString(secret) // any user name goes with a token
	serviceID, clusterID, identity := registry.ClusterLogin(name, secret)
	switch {
	case stored && h.regTokens != nil:
		used = h.regTokens
		memberID, accountID := hashSandboxKey(secret), serviceRegistryTokenID(secret)
		found, err := h.regTokens.FindOne(ctx, pgdoc.M{"_id": pgdoc.M{"$in": []string{memberID, accountID}}}, &tok)
		if err != nil {
			return "", none, err
		}
		if !found || tok.expired(time.Now()) || tok.templateAttempt() && !tok.validTemplateAttempt() {
			return "", none, errRegistryLogin
		}
		switch tok.Kind {
		case registry.KindServiceAccount:
			if tok.ID != accountID {
				return "", none, errRegistryLogin
			}
		case registry.KindUser, registry.KindCluster, registry.KindBuild:
			if tok.ID != memberID {
				return "", none, errRegistryLogin
			}
		default:
			return "", none, errRegistryLogin
		}
	case identity && h.regTokens != nil && h.cloud != nil:
		var err error
		tok, err = h.registryClusterLogin(ctx, serviceID, clusterID, secret)
		if err != nil {
			return "", none, err
		}
	case len(secret) == registryPasswordLen:
		if isFn && function.ValidID(fnID) && h.fns != nil {
			tok.Kind = registry.KindFunction
		} else if sb := registrySandboxUserRe.FindStringSubmatch(name); sb != nil && h.regTokens != nil {
			tok = registryToken{Kind: registry.KindSandbox, ProjectID: sb[1]}
		} else {
			return "", none, errRegistryLogin
		}
	default:
		return "", none, errRegistryLogin
	}
	es, err := h.esSvc.RegistryByHost(ctx, host)
	if err != nil {
		return "", none, err
	}
	if es == nil {
		return "", none, registryRefusal{http.StatusBadRequest, "service names no registry of this platform"}
	}
	cfg, err := es.RegistryConfig()
	if err != nil {
		return "", none, fmt.Errorf("provider %s: %w", es.ID, err)
	}
	if !stored && !identity && subtle.ConstantTimeCompare([]byte(secret), []byte(sandboxproxy.RegistryPassword(cfg.PullKey, name))) != 1 {
		return "", none, errRegistryLogin
	}
	if tok.Kind == registry.KindFunction {
		// The password outlives the function; the record is what says that it is still there.
		var fn functionDoc
		found, err := h.fns.Get(ctx, fnID, &fn)
		if err != nil {
			return "", none, err
		}
		if !found {
			return "", none, errRegistryLogin
		}
		tok = registryToken{ProjectID: fn.ProjectID, Kind: registry.KindFunction}
	}

	proj, err := h.registryLoginProject(ctx, &tok)
	if err != nil {
		return "", none, err
	}
	if !proj.HasService(es.ID) || (tok.RegistryID != "" && tok.RegistryID != es.ID) {
		return "", none, registryDenied("this project has no container registry")
	}
	if identity {
		if proj.Deleting() {
			return "", none, registryDenied("this project is being deleted")
		}
		used = h.regTokens.DB().C(registryAttachmentsCollection)
		if err := checkRegistryAttachment(ctx, used, &tok, es.ID); err != nil {
			return "", none, err
		}
	}
	if tok.Kind == registry.KindSandbox || tok.templateAttempt() {
		if err := h.registryTemplates(ctx, proj, es); err != nil {
			return "", none, err
		}
	}
	login := registry.Login{Kind: tok.Kind, Project: proj.ID, Repository: tok.Repository}
	// Keep existing caches read-only even if the operator disables fetching.
	if h.regTokens != nil && slices.ContainsFunc(scopes, func(s string) bool { return strings.HasPrefix(s, "repository:"+proj.ID+"/mirror/") }) {
		rows, err := projectMirrors(ctx, h.regTokens.DB(), es.ID, proj.ID)
		if err != nil {
			return "", none, err
		}
		for _, m := range rows {
			login.Mirrors = append(login.Mirrors, m.Host)
		}
	}
	switch {
	case !tok.Push:
		login.NoPush = registry.RefusedPush
	case !proj.IsEnabled():
		login.NoPush = "this project is suspended or being deleted: images can be pulled, not pushed"
	case es.IsDisabled():
		login.NoPush = registryDisabled
	}
	access, refused := login.Grant(scopes)
	if refused != "" {
		return "", none, registryDenied(refused)
	}
	if identity && len(access) != len(scopes) { // a cluster pull never needs a cross-project layer mount
		return "", none, registryDenied("this cluster may only pull from its own project")
	}
	if slices.ContainsFunc(access, func(a registry.Access) bool { return slices.Contains(a.Actions, "push") }) {
		if err := h.notePushRight(ctx, proj); errors.Is(err, ErrProjectDeleting) {
			return "", none, registryDenied("this project is being deleted")
		} else if err != nil {
			return "", none, err
		}
	}
	subject := name
	if stored {
		subject = tok.Kind + "." + tok.ID[:12]
	}
	pass, expires, err := registry.Sign(cfg.SigningKey, registry.Claims{Subject: subject, Audience: cfg.Host, Access: access,
		Portal: registry.PortalClaim{Project: proj.ID, Kind: tok.Kind, QuotaBytes: cfg.QuotaBytes, Tag: tok.Tag, Mirrors: login.Mirrors}}, begun, tok.ExpiresAt)
	if err == nil && used != nil {
		touchLastUsed(used, tok.ID, tok.LastUsedAt)
	}
	return pass, expires, err
}

// registryLoginProject is the login's project. A member's token needs its member's right to API credentials there, the
// right it was made with and never one from an access grant, and ends like their API tokens where their organization
// requires single sign-on; a cluster's, a build's and a function's login hang on no member. A cluster's token needs its
// cluster, however that went away. Other logins can still pull during the deletion grace period, but an account login is
// refused as soon as deletion is scheduled.
func (h *Handler) registryLoginProject(ctx context.Context, tok *registryToken) (*Project, error) {
	proj, err := h.svc.GetProjectByID(ctx, tok.ProjectID)
	var he *httpx.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound {
		return nil, errRegistryLogin
	}
	if err != nil {
		return nil, err
	}
	if proj.Status == StatusDeleteInProgress || proj.Status == StatusDeleted {
		return nil, registryDenied("this project is being deleted")
	}
	if tok.Kind == registry.KindCluster {
		there, err := h.cloud.DB().C("cloudResource").Exists(ctx, registryTokenCluster(tok))
		if err == nil && !there {
			err = errRegistryLogin
		}
		if err != nil {
			return nil, err
		}
	}
	if tok.Kind == registry.KindServiceAccount {
		sa, err := h.activeLoginAccount(ctx, proj, tok.ServiceAccountID)
		if err != nil {
			return nil, err
		}
		if sa.ID == "" || tok.Sub != "" {
			return nil, errRegistryLogin
		}
		// A token issued for push can only pull while its account has read access.
		tok.Push = tok.Push && sa.covers("manage")
		return proj, nil
	}
	if tok.Kind != registry.KindUser {
		return proj, nil
	}
	if _, err := h.users.Require(ctx, tok.Sub); httpx.IsAccessUnchecked(err) {
		return nil, err
	} else if err != nil {
		return nil, errRegistryLogin // the member was deleted
	}
	may, err := h.svc.CanAccess(ctx, tok.Sub, proj)
	if may {
		may, err = h.policy.HasOwnPermission(ctx, tok.Sub, proj, rbac.ProjectCloudResourceAPIAcc)
	}
	if httpx.IsAccessUnchecked(err) {
		return nil, err // the token service's 503: a 403 would say that the token is dead
	}
	if err != nil || !may {
		return nil, registryDenied("the member who made this token may no longer use the project's registry: make a new token")
	}
	if h.tokenGuard == nil {
		return proj, nil
	}
	switch code := h.tokenGuard(ctx, tok.Sub); code {
	case "":
		return proj, nil
	case sso.RefusedUnavailable:
		return nil, errors.New("the sign-in rules of the organizations could not be read")
	default:
		return nil, registryDenied(code + ": the member who made this token has to sign in through the identity provider of the organization, so tokens of this member do not work")
	}
}
