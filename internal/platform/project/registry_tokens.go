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
// revoked token or a lost right.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

var registryTokenRe = regexp.MustCompile(`^` + registryTokenPrefix + `[0-9a-f]{40}$`)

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
	Kind      string `json:"kind"` // registry.KindUser, KindCluster, KindBuild
	Name      string `json:"name"`
	Hint      string `json:"hint"` // pcr_1234…abcd
	Push      bool   `json:"push"`
	// RegistryID is the registry at issue, absent on older tokens and build logins.
	// Repository, Tag and RefID are a build's: the one repository it may use, the one tag, and the attempt it belongs to.
	// ServiceID, RefID and Namespace are a cluster's: its provider, its external id there, and the namespace that has the
	// token (registry_cluster.go).
	RegistryID string     `json:"registryId,omitempty"`
	Repository string     `json:"repository,omitempty"`
	Tag        string     `json:"tag,omitempty"`
	ServiceID  string     `json:"serviceId,omitempty"`
	RefID      string     `json:"refId,omitempty"`
	Namespace  string     `json:"namespace,omitempty"`
	Sub        string     `json:"sub,omitempty"` // the member who made a KindUser token
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

func (t *registryToken) expired(now time.Time) bool {
	return t.ExpiresAt != nil && !now.Before(*t.ExpiresAt)
}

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
		if t.Kind == registry.KindCluster {
			_, found, err := h.regTokens.DB().C("cloudResource").FindOneForUpdate(ctx, registryTokenCluster(t), &cloud.CloudResource{})
			if err != nil {
				return err
			}
			if !found {
				return errNoSuchCluster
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

// RevokeRegistryTokens deletes the logins issued for a build attempt.
func (h *Handler) RevokeRegistryTokens(ctx context.Context, projectID, attemptID string) error {
	_, err := h.regTokens.DeleteMany(ctx, pgdoc.M{"projectId": projectID, "kind": registry.KindBuild, "refId": attemptID})
	return err
}

// ---- the project's routes ----------------------------------------------------------------------

func (h *Handler) registryTokenProject(w http.ResponseWriter, r *http.Request) (*Project, *user.User, bool) {
	if h.regTokens == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "registry tokens are not configured")
		return nil, nil, false
	}
	u, ok := h.principal(w, r)
	if !ok {
		return nil, nil, false
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceAPIAcc)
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
func (h *Handler) customerRegistry(ctx context.Context, p *Project, named string) (*externalservice.ExternalService, error) {
	es, err := h.registryTakesTokens(ctx, p, named)
	if err == nil && named == "" {
		// Even a disabled second registry counts: disabling one must not redirect a write to another.
		other, err := h.registryOf(ctx, p, "", []string{es.ID})
		if err != nil {
			return nil, err
		}
		if other != nil {
			return nil, httpx.BadRequest("This project has several registries. Choose one with x-service-id or ?serviceId=")
		}
	}
	if err != nil || es.Offered("registry") {
		return es, err
	}
	// Refuse only when both reads show no use. Older tokens did not name a registry.
	used, err := h.regTokens.Exists(ctx, pgdoc.M{
		"projectId": p.ID, "kind": pgdoc.M{"$in": []string{registry.KindUser, registry.KindCluster, "revoked"}},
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
	ev := audit.ClientUserEvent(u.Sub, u.FullName())
	ev.EventContext = audit.ContextProject
	ev.Action = action
	ev.ResourceType = audit.ResourceProject
	ev.ResourceID = p.ID
	ev.ResourceDisplayName = p.Name
	ev.OrganizationID = p.OrganizationID
	ev.ProjectID = p.ID
	ev.Outcome = audit.OutcomeSuccess
	return ev
}

// registryTokenAudit records who made or revoked a token (never the token itself).
func (h *Handler) registryTokenAudit(u *user.User, p *Project, action string, t *registryToken) {
	ev := registryAudit(u, p, action)
	ev.ResourceMetadata = map[string]any{"field": "registryToken", "tokenId": t.ID[:12], "name": t.Name, "push": t.Push}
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
	named, err := namedService(r, p)
	if err != nil {
		h.fail(w, err)
		return
	}
	t := &registryToken{ProjectID: p.ID, Kind: registry.KindUser, Name: req.Name, Push: req.Push, Sub: u.Sub, ExpiresAt: req.ExpiresAt}
	if t.expired(time.Now()) {
		h.fail(w, httpx.BadRequest("expiresAt must be in the future"))
		return
	}
	es, err := h.customerRegistry(r.Context(), p, named)
	if err != nil {
		h.fail(w, err)
		return
	}
	t.RegistryID = es.ID
	secret, err := h.newRegistryToken(r.Context(), t)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.registryTokenAudit(u, p, audit.ActionCreate, t)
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
	filter := customerRegistryTokens(p.ID)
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
		for id := range registries {
			row := pgdoc.M{"projectId": p.ID, "kind": "revoked"}
			if id != "" {
				row["registryId"] = id
			}
			if err := h.regTokens.Upsert(ctx, "revoked/"+p.ID+"/"+id, row); err != nil {
				return err
			}
		}
		return nil
	})
	return tokens, err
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

// registryPassFor proves the login and signs what it has of the scopes. A login of the wrong shape is refused before
// anything is read, a wrong one of the right shape after one read, so nobody needs to count attempts: the logins hold
// 160 bits or more, and a limit per address would lock out the neighbours behind it.
func (h *Handler) registryPassFor(r *http.Request, scopes []string) (string, time.Time, error) {
	ctx, none := r.Context(), time.Time{}
	// The pass counts from here: a login revoked right after it was read is out PassLifetime later, however long the rest takes.
	begun := time.Now()
	name, secret, _ := r.BasicAuth()
	fnID, isFn := strings.CutPrefix(name, registryFunctionUser)
	isFn = isFn && function.ValidID(fnID)
	host := r.URL.Query().Get("service")

	var tok registryToken
	switch {
	case registryTokenRe.MatchString(secret) && h.regTokens != nil:
		isFn = false // any user name goes with a token
		found, err := h.regTokens.Get(ctx, hashSandboxKey(secret), &tok)
		if err != nil {
			return "", none, err
		}
		if !found || tok.expired(time.Now()) {
			return "", none, errRegistryLogin
		}
	case isFn && len(secret) == len(sandboxproxy.RegistryPassword(nil, name)) && h.fns != nil:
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
	if isFn {
		if subtle.ConstantTimeCompare([]byte(secret), []byte(sandboxproxy.RegistryPassword(cfg.PullKey, name))) != 1 {
			return "", none, errRegistryLogin
		}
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
	login := registry.Login{Project: proj.ID, Repository: tok.Repository}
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
	subject := name
	if !isFn {
		subject = tok.Kind + "." + tok.ID[:12]
	}
	pass, expires, err := registry.Sign(cfg.SigningKey, registry.Claims{Subject: subject, Audience: cfg.Host, Access: access,
		Portal: registry.PortalClaim{Project: proj.ID, Kind: tok.Kind, QuotaBytes: cfg.QuotaBytes, Tag: tok.Tag}}, begun, tok.ExpiresAt)
	if err == nil && !isFn {
		touchLastUsed(h.regTokens, tok.ID, tok.LastUsedAt)
	}
	return pass, expires, err
}

// registryLoginProject is the login's project. A member's token needs its member's right to API credentials there, the
// right it was made with, and ends like his API tokens where his organization requires single sign-on; a cluster's, a
// build's and a function's login hang on no member. A cluster's token needs its cluster, however that went away. While the
// project waits for its deletion its images are still pulled, as the deletion can be cancelled; once that has begun they
// are not.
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
	if tok.Kind != registry.KindUser {
		return proj, nil
	}
	_, err = h.users.Require(ctx, tok.Sub)
	may := false
	if err == nil {
		may, err = h.svc.CanAccess(ctx, tok.Sub, proj)
	}
	if may {
		may, err = h.policy.HasProjectPermission(ctx, tok.Sub, proj, rbac.ProjectCloudResourceAPIAcc)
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
