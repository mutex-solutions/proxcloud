package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Exactly one outstanding flow and one saved grant per project for the builds
// purpose. A newer connect invalidates even an exchange currently in flight.
const (
	ghFlows  = "github_builds_flows"
	ghGrants = "github_builds_links"
	ghApps   = "thirdPartyIntegration"
)

var ghOff = httpx.NotFound("GitHub builds connections are not offered here")
var ghStale = httpx.BadRequest("GitHub connection expired or changed; connect again")
var ghUnavailable = httpx.NewError(503, 503, "GitHub builds connection unavailable")

type gitHubLinks struct {
	db       *pgdoc.DB
	projects map[string]bool
	all      bool
	enc      *textcrypt.Encryptor
	keys     *textcrypt.BlobKeys
	redirect string
	flows    string
	grants   string
	prefix   string
}

func (g *gitHubLinks) offers(project string) bool {
	return g != nil && (g.all || g.projects[project])
}

// ConfigureGitHubLinks is intentionally independent of the admin registration.
// An empty allowlist is a no-op, including database initialization.
func (h *Handler) ConfigureGitHubLinks(ctx context.Context, db *pgdoc.DB, enc *textcrypt.Encryptor, keys *textcrypt.BlobKeys, console, allow string) error {
	return configureLinks(ctx, &h.github, db, enc, keys, console, allow, ghFlows, ghGrants, githubapp.Builds)
}

// linkProjects reads a list of exact project IDs. With wildcard a single * stands for every project.
func linkProjects(allow string, wildcard bool) (projects map[string]bool, all bool) {
	projects = map[string]bool{}
	for _, id := range strings.Split(allow, ",") {
		if id = strings.TrimSpace(id); id != "" && (!wildcard || id != "*") {
			projects[id] = true
		}
	}
	return projects, wildcard && strings.TrimSpace(allow) == "*"
}

func configureLinks(ctx context.Context, dest **gitHubLinks, db *pgdoc.DB, enc *textcrypt.Encryptor, keys *textcrypt.BlobKeys, console, allow, flows, grants string, purpose githubapp.Purpose) error {
	projects, all := linkProjects(allow, purpose == githubapp.Agents)
	if !all && len(projects) == 0 {
		*dest = nil
		return nil
	}
	if keys == nil || enc == nil || !enc.HasKey() {
		return ghUnavailable
	}
	// linkStep checks project permissions inside withApp's transaction.
	for _, table := range append(access.NewStore(db).Tables(), db.C(ghApps), db.C(flows), db.C(grants)) {
		if err := table.Ensure(ctx); err != nil {
			return err
		}
	}
	*dest = &gitHubLinks{db: db, projects: projects, all: all, enc: enc, keys: keys,
		redirect: strings.TrimRight(console, "/") + "/github/callback",
		flows:    flows, grants: grants, prefix: "github/" + string(purpose) + "/v1"}
	return nil
}

type ghRegistration struct {
	ThirdParty string           `json:"thirdParty"`
	Generation string           `json:"generation"`
	Config     githubapp.Config `json:"config"`
	Secret     struct {
		ClientSecret string `json:"clientSecret"`
		PrivateKey   string `json:"privateKey"`
	} `json:"secret"`
}

type ghEnvelope struct {
	Key  string `json:"key"`
	Blob []byte `json:"blob"`
}

func (g *gitHubLinks) seal(s githubapp.Selection, aad []byte) (ghEnvelope, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return ghEnvelope{}, ghUnavailable
	}
	k, c, e := g.keys.Seal(b, aad)
	return ghEnvelope{k, c}, e
}
func (g *gitHubLinks) open(v ghEnvelope, aad []byte) (s githubapp.Selection, err error) {
	b, e := g.keys.Open(v.Key, v.Blob, aad)
	if e != nil || json.Unmarshal(b, &s) != nil {
		return s, ghUnavailable
	}
	return s, nil
}
func (g *gitHubLinks) aad(kind string, scope githubapp.LinkScope, stamp string) []byte {
	b, _ := json.Marshal([]any{g.prefix, kind, scope, stamp})
	return b
}

type ghFlow struct {
	Digest  string     `json:"digest"`
	Phase   string     `json:"phase"`
	Expires int64      `json:"expires"`
	Choices ghEnvelope `json:"choices,omitempty"`
}
type ghGrant struct {
	Revision   string     `json:"revision,omitempty"` // changes on connect; narrowing a revoked installation preserves it
	Generation string     `json:"generation"`
	LinkedBy   string     `json:"linkedBy"`
	GrantedAt  time.Time  `json:"grantedAt"`
	Choices    ghEnvelope `json:"choices"`
}
type ghStep struct {
	g          *gitHubLinks
	scope      githubapp.LinkScope
	client     *githubapp.Client
	project    *Project
	grantStamp string // identifies the connection read before a GitHub call, not the selected branch head
}

func (s *ghStep) grant(ctx context.Context, policy *Policy) (githubapp.Selection, error) {
	s.grantStamp = ""
	var row ghGrant
	ok, err := s.g.db.C(s.g.grants).Get(ctx, s.scope.Project, &row)
	if err != nil {
		return githubapp.Selection{}, err
	}
	if !ok || row.Generation != s.scope.Generation {
		return githubapp.Selection{Installations: []githubapp.Installation{}}, nil
	}
	allowed, err := policy.HasProjectPermission(ctx, row.LinkedBy, s.project, rbac.ProjectCloudResourceManage)
	if err != nil {
		return githubapp.Selection{}, err
	}
	if !allowed { // Do not revive the grant if the linker later regains the right.
		_, err := s.g.db.C(s.g.grants).DeleteOne(ctx, pgdoc.M{"_id": s.scope.Project})
		return githubapp.Selection{Installations: []githubapp.Installation{}}, err
	}
	scope := s.scope
	scope.Subject = row.LinkedBy
	sel, err := s.g.open(row.Choices, s.g.aad("grant", scope, ""))
	if err == nil {
		s.grantStamp = row.stamp()
	}
	return sel, err
}

// A pre-revision grant uses its sealed blob as its first connection stamp.
// Narrowing preserves that stamp; reconnecting always gives it a new revision.
func (r *ghGrant) stamp() string {
	if r.Revision != "" {
		return r.Revision
	}
	return ghDigest(string(r.Choices.Blob))
}

// Lock the current project and registration for each local transition. No
// transaction or lock spans a GitHub request. Rotation competes on the same
// registration row; once it commits old grants cannot be read or selected.
func (h *Handler) ghStep(ctx context.Context, project, perm string, fn func(context.Context, ghStep) error) error {
	return h.linkStep(ctx, h.github, githubapp.Builds, project, perm, fn)
}

func (h *Handler) linkStep(ctx context.Context, g *gitHubLinks, purpose githubapp.Purpose, project, perm string, fn func(context.Context, ghStep) error) error {
	if !g.offers(project) {
		return ghOff
	}
	rc := httpx.RC(ctx)
	if rc == nil || rc.Sub == "" || rc.ProjectToken != nil || rc.PAT || rc.SigV4KeyID != "" {
		return httpx.Forbidden("Use your customer sign-in to connect GitHub")
	}
	return g.withApp(ctx, purpose, project, rc.Sub, func(ctx context.Context, s ghStep) error {
		visible, err := h.svc.canAccess(ctx, rc.Sub, s.project, perm)
		if err != nil {
			return err
		}
		if !visible {
			return ghOff
		}
		if err := h.policy.RequireProjectPermission(ctx, rc.Sub, s.project, perm); err != nil {
			return err
		}
		return fn(ctx, s)
	})
}

// Background work has no user session. Its authority comes only from the
// saved selection and its linker's current project membership and right, checked by grant.
func (h *Handler) withBuildApp(ctx context.Context, project, subject string, fn func(context.Context, ghStep) error) error {
	return h.github.withApp(ctx, githubapp.Builds, project, subject, fn)
}

func (g *gitHubLinks) withApp(ctx context.Context, purpose githubapp.Purpose, project, subject string, fn func(context.Context, ghStep) error) error {
	if !g.offers(project) {
		return ghOff
	}
	return g.db.WithTx(ctx, func(ctx context.Context) error {
		var p Project
		ok, err := g.db.C("project").GetForUpdate(ctx, project, &p)
		if err != nil {
			return err
		}
		if !ok || p.Deleting() {
			return ghOff
		}
		client, generation, err := g.app(ctx, purpose)
		if err != nil {
			return err
		}
		return fn(ctx, ghStep{g: g, scope: githubapp.LinkScope{Project: project, Subject: subject, Generation: generation}, client: client, project: &p})
	})
}

// app only reads the registration, which every project of the site shares: the lock keeps a rotation out until the
// caller commits, but not the other projects. A caller can hold it for as long as a cluster takes to answer.
func (g *gitHubLinks) app(ctx context.Context, purpose githubapp.Purpose) (*githubapp.Client, string, error) {
	var row ghRegistration
	ok, err := g.db.C(ghApps).GetForShare(ctx, "github-app-"+string(purpose), &row)
	if err != nil {
		return nil, "", err
	}
	if !ok || row.Generation == "" || row.ThirdParty != "GitHubApp" || row.Config.Purpose != purpose {
		return nil, "", ghOff
	}
	cfg := row.Config
	cfg.ClientSecret = g.enc.Decrypt(row.Secret.ClientSecret)
	cfg.PrivateKey = g.enc.Decrypt(row.Secret.PrivateKey)
	if cfg.ClientSecret == row.Secret.ClientSecret || cfg.PrivateKey == row.Secret.PrivateKey {
		return nil, "", ghUnavailable
	}
	client, e := githubapp.New(cfg)
	if e != nil {
		return nil, "", ghUnavailable
	}
	return client, row.Generation, nil
}

func ghDecode(w http.ResponseWriter, r *http.Request, out any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	d.DisallowUnknownFields()
	if d.Decode(out) != nil || d.Decode(new(any)) != io.EOF {
		return httpx.BadRequest("Invalid GitHub connection request")
	}
	return nil
}
func ghDigest(state string) string {
	d := sha256.Sum256([]byte(state))
	return hex.EncodeToString(d[:])
}
func (h *Handler) repositoryLinks(purpose githubapp.Purpose) *gitHubLinks {
	switch purpose {
	case githubapp.Agents:
		return h.codingLinks
	case githubapp.Builds:
		return h.github
	default:
		return nil
	}
}

// ghVisible answers somebody who cannot see a project with a GitHub connection as a project without one is answered.
func (h *Handler) ghVisible(w http.ResponseWriter, r *http.Request, id, perm string) bool {
	u, ok := h.principal(w, r)
	if !ok {
		return false
	}
	_, err := h.svc.getProject(r.Context(), u.Sub, id, perm)
	if he := (*httpx.HTTPError)(nil); errors.As(err, &he) && he.Status == http.StatusNotFound {
		err = ghOff
	}
	if err != nil {
		h.fail(w, err)
	}
	return err == nil
}

func (h *Handler) githubConnect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := chi.URLParam(r, "id")
	if h.runnerLinks == nil && !h.github.offers(id) && !h.codingLinks.offers(id) {
		httpx.WriteError(w, ghOff)
		return
	}
	var req struct {
		Purpose      githubapp.Purpose `json:"purpose"`
		Installed    bool              `json:"installed"`
		Organization string            `json:"organization"`
	}
	if err := ghDecode(w, r, &req); err != nil {
		// Without runners only a project with builds or coding tasks gets this far.
		if h.runnerLinks != nil || h.ghVisible(w, r, id, rbac.ProjectCloudResourceManage) {
			httpx.WriteError(w, err)
		}
		return
	}
	if req.Purpose == githubapp.Runners {
		h.runnerConnect(w, r, id, req.Organization, req.Installed)
		return
	}
	if req.Organization != "" {
		httpx.WriteError(w, ghOff)
		return
	}
	var location string
	err := h.linkStep(r.Context(), h.repositoryLinks(req.Purpose), req.Purpose, id, rbac.ProjectCloudResourceManage, func(ctx context.Context, s ghStep) error {
		state, u, e := s.client.BeginLink(s.scope, s.g.redirect, req.Installed)
		if e != nil {
			return ghUnavailable
		}
		location = u
		return s.g.db.C(s.g.flows).Upsert(ctx, id, ghFlow{Digest: ghDigest(state), Phase: "exchange", Expires: time.Now().Add(30 * time.Minute).Unix()})
	})
	if !httpx.WriteError(w, err) {
		httpx.OK(w, map[string]string{"url": location})
	}
}

// sourceAvailable is a projection of the current grant, not permission to
// dispatch a worker. bindSource rechecks management rights and the selection.
func (h *Handler) sourceAvailable(id string, grant githubapp.Selection) bool {
	if !h.buildProjects[id] {
		return false
	}
	for _, inst := range grant.Installations {
		if inst.ID <= 0 {
			continue
		}
		for _, repo := range inst.Repositories {
			if repo.ID > 0 && repo.FullName != "" {
				return true
			}
		}
	}
	return false
}

func (h *Handler) githubGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := chi.URLParam(r, "id")
	purpose := githubapp.Purpose(r.URL.Query().Get("purpose"))
	if purpose == githubapp.Runners {
		h.runnerLinkStatus(w, r, id)
		return
	}
	perm := rbac.ProjectCloudResourceRead
	if purpose == githubapp.Agents {
		perm = rbac.ProjectCloudResourceManage
	}
	var grant githubapp.Selection
	err := h.linkStep(r.Context(), h.repositoryLinks(purpose), purpose, id, perm, func(ctx context.Context, s ghStep) error {
		var err error
		grant, err = s.grant(ctx, h.policy)
		return err
	})
	if !httpx.WriteError(w, err) {
		answer := map[string]any{"purpose": purpose, "installations": grant.Installations}
		if purpose == githubapp.Builds {
			answer["buildsEnabled"] = h.sourceAvailable(id, grant)
		}
		httpx.OK(w, answer)
	}
}

// githubBranches lists branches a manager can choose for builds or coding tasks. The
// saved grant decides the repository before any GitHub call; the read runs
// outside the grant's transaction with a token for that repository alone.
func (h *Handler) githubBranches(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := chi.URLParam(r, "id")
	q := r.URL.Query()
	purpose := githubapp.Builds // Existing build callers do not send a purpose.
	if q.Get("purpose") == string(githubapp.Agents) {
		purpose = githubapp.Agents
	} else if !h.buildProjects[id] {
		httpx.WriteError(w, ghOff)
		return
	}
	want := buildSource{sourceView: sourceView{sourceChoice: sourceChoice{LinkID: q.Get("linkId")}}}
	want.RepositoryID, _ = strconv.ParseInt(q.Get("repositoryId"), 10, 64)
	var client *githubapp.Client
	var inst int64
	var repo githubapp.Repository
	err := h.linkStep(r.Context(), h.repositoryLinks(purpose), purpose, id, rbac.ProjectCloudResourceManage, func(ctx context.Context, s ghStep) error {
		sel, err := s.grant(ctx, h.policy)
		if err != nil {
			return err
		}
		var ok bool
		if inst, repo, ok = want.selection(sel); !ok {
			return httpx.BadRequest("source: repository not connected")
		}
		client = s.client
		return nil
	})
	if httpx.WriteError(w, err) {
		return
	}
	network, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var names []string
	access, err := client.Open(network, inst, repo)
	if err == nil {
		names, err = access.Branches(network)
	}
	switch {
	case errors.Is(err, githubapp.ErrInstallation), errors.Is(err, githubapp.ErrRepository):
		err = httpx.NewError(502, 502, "GitHub no longer gives access to this repository; reconnect GitHub")
	case errors.Is(err, githubapp.ErrIncomplete):
		err = httpx.NewError(502, 502, "The repository has too many branches to list")
	case err != nil:
		err = httpx.NewError(502, 502, "Could not list the branches on GitHub")
	}
	if httpx.WriteError(w, err) {
		return
	}
	// Offer only names that a source accepts.
	names = slices.DeleteFunc(names, func(name string) bool { return !validSourceBranch(name) })
	httpx.OK(w, map[string]any{"branches": append([]string{}, names...)})
}

func (s ghStep) flow(ctx context.Context, state, phase string) (ghFlow, error) {
	var f ghFlow
	if s.client.VerifyState(s.scope, state) != nil {
		return f, ghStale
	}
	ok, err := s.g.db.C(s.g.flows).GetForUpdate(ctx, s.scope.Project, &f)
	if err != nil {
		return f, err
	}
	if !ok || !f.matches(state, phase, time.Now()) {
		return f, ghStale
	}
	return f, nil
}

func (f ghFlow) matches(state, phase string, now time.Time) bool {
	return f.Digest == ghDigest(state) && f.Phase == phase && f.Expires > now.Unix()
}
func (h *Handler) githubCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.runnerLinks == nil && h.github == nil && h.codingLinks == nil {
		httpx.WriteError(w, ghOff)
		return
	}
	var req struct {
		State         string  `json:"state"`
		Code          string  `json:"code"`
		RepositoryIDs []int64 `json:"repositoryIds"`
	}
	if httpx.WriteError(w, ghDecode(w, r, &req)) {
		return
	}
	id := githubapp.StateProject(req.State)
	purpose := githubapp.StatePurpose(req.State)
	if purpose == githubapp.Runners {
		if req.Code == "" || req.RepositoryIDs != nil {
			httpx.WriteError(w, ghStale)
			return
		}
		h.runnerCallback(w, r, id, req.Code, req.State)
		return
	}
	if id == "" || (req.Code != "") == (req.RepositoryIDs != nil) {
		httpx.WriteError(w, ghStale)
		return
	}
	if purpose == "" {
		purpose = githubapp.Builds // States issued before purpose was in the payload.
	}
	g := h.repositoryLinks(purpose)
	ctx := r.Context()
	const manage = rbac.ProjectCloudResourceManage
	answer := map[string]any{"projectId": id}
	if purpose == githubapp.Agents {
		answer["purpose"] = purpose
	}
	var choices githubapp.Selection
	if req.Code != "" {
		var client *githubapp.Client
		err := h.linkStep(ctx, g, purpose, id, manage, func(ctx context.Context, s ghStep) error {
			f, e := s.flow(ctx, req.State, "exchange")
			if e != nil {
				return e
			}
			f.Phase = "claimed"
			client = s.client
			return s.g.db.C(s.g.flows).Upsert(ctx, id, f)
		})
		if httpx.WriteError(w, err) {
			return
		}
		network, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		choices, err = client.Exchange(network, req.Code, g.redirect)
		if err != nil {
			httpx.WriteError(w, httpx.NewError(502, 502, "Could not verify the complete GitHub repository list; connect again"))
			return
		}
		if purpose == githubapp.Agents {
			if choices.Installations == nil {
				choices.Installations = []githubapp.Installation{}
			}
			for i := range choices.Installations {
				if choices.Installations[i].Repositories == nil {
					choices.Installations[i].Repositories = []githubapp.Repository{}
				}
			}
		}
		err = h.linkStep(ctx, g, purpose, id, manage, func(ctx context.Context, s ghStep) error {
			f, e := s.flow(ctx, req.State, "claimed")
			if e != nil {
				return e
			}
			f.Choices, e = s.g.seal(choices, s.g.aad("choices", s.scope, f.Digest))
			if e != nil {
				return e
			}
			f.Phase = "select"
			f.Expires = min(f.Expires, time.Now().Add(10*time.Minute).Unix())
			return s.g.db.C(s.g.flows).Upsert(ctx, id, f)
		})
		if !httpx.WriteError(w, err) {
			answer["installations"] = choices.Installations
			httpx.OK(w, answer)
		}
		return
	}
	err := h.linkStep(ctx, g, purpose, id, manage, func(ctx context.Context, s ghStep) error {
		f, e := s.flow(ctx, req.State, "select")
		if e != nil {
			return e
		}
		choices, e = s.g.open(f.Choices, s.g.aad("choices", s.scope, f.Digest))
		if e != nil {
			return e
		}
		selected, e := choices.Pick(req.RepositoryIDs)
		if e != nil {
			return ghStale
		}
		sealed, e := s.g.seal(selected, s.g.aad("grant", s.scope, ""))
		if e != nil {
			return e
		}
		if e := s.g.db.C(s.g.grants).Upsert(ctx, id, ghGrant{Revision: pgdoc.NewID(), Generation: s.scope.Generation, LinkedBy: s.scope.Subject, GrantedAt: time.Now().UTC(), Choices: sealed}); e != nil {
			return e
		}
		if purpose == githubapp.Builds {
			if e := h.refreshBuildSources(ctx, id, selected); e != nil {
				return e
			}
		}
		_, e = s.g.db.C(s.g.flows).DeleteOne(ctx, pgdoc.M{"_id": id})
		return e
	})
	if !httpx.WriteError(w, err) {
		answer["saved"] = true
		httpx.OK(w, answer)
	}
}
