package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	githubAppType       = "GitHubApp"
	buildsAppID         = "github-app-builds"
	githubManifestFlows = "github_builds_manifest_flows"
)

var githubAppConflict = httpx.NewError(409, 409, "GitHub App already registered or changed; reload the integration before replacing it")
var githubAppNoKey = httpx.NewError(503, 503, "GitHub App registration requires credential encryption")

func (h *Handler) appStore() githubAppStore {
	if h.githubAppStore != nil {
		return h.githubAppStore
	}
	return h.repo
}

type githubAppCheck func(context.Context, *githubapp.Client) error

type githubAppStore interface {
	FindDoc(context.Context, string, string) (pgdoc.M, error)
	InsertDocKeepID(context.Context, string, pgdoc.M) error
	replaceGitHubApp(context.Context, string, string, pgdoc.M) (bool, error)
}

// Compare the registration generation at commit, not just before the GitHub
// check. A concurrent rotation or delete/recreate must win over a late PUT.
func (r *Repo) replaceGitHubApp(ctx context.Context, id, generation string, doc pgdoc.M) (bool, error) {
	filter := pgdoc.M{"_id": id, "thirdParty": githubAppType, "generation": generation}
	set := maps.Clone(doc)
	delete(set, "_id")
	return r.c(integrationCollection).SetFieldsOne(ctx, filter, set, nil)
}

// Only these fields can be written. Do not copy the free-form config,
// metadata or display strings into a response or an audit snapshot.
func parseApp(req thirdPartyIntegrationReq) (githubapp.Config, error) {
	public, ok := req.Config.(map[string]any)
	secret, secretOK := req.Secret.(map[string]any)
	if !ok || !secretOK || len(public) != 4 || len(secret) != 2 || len(req.Metadata) != 0 {
		return githubapp.Config{}, githubapp.ErrConfig
	}
	purpose, _ := public["purpose"].(string)
	appID, _ := public["appId"].(float64)
	clientID, _ := public["clientId"].(string)
	slug, _ := public["slug"].(string)
	clientSecret, _ := secret["clientSecret"].(string)
	privateKey, _ := secret["privateKey"].(string)
	if appID <= 0 || appID > 1<<53-1 || float64(int64(appID)) != appID || strings.TrimSpace(clientSecret) == "" {
		return githubapp.Config{}, githubapp.ErrConfig
	}
	return githubapp.Config{Purpose: githubapp.Purpose(purpose), AppID: int64(appID), ClientID: clientID, Slug: slug, ClientSecret: clientSecret, PrivateKey: privateKey}, nil
}

// saveGitHubApp runs after the normal integration manage gate. An App is not
// an enable switch. Registering it never offers builds or agents to projects.
func (h *Handler) saveGitHubApp(w http.ResponseWriter, r *http.Request, req thirdPartyIntegrationReq, updateID string) {
	cfg, err := parseApp(req)
	if err != nil {
		httpx.WriteError(w, httpx.BadRequest("Provide the GitHub App purpose, appId, clientId, slug, clientSecret and RSA privateKey"))
		return
	}
	h.persistGitHubApp(w, r, cfg, updateID)
}

func (h *Handler) persistGitHubApp(w http.ResponseWriter, r *http.Request, cfg githubapp.Config, updateID string) {
	client, err := githubapp.New(cfg)
	if err != nil {
		httpx.WriteError(w, httpx.BadRequest("Provide the GitHub App purpose, appId, clientId, slug, clientSecret and RSA privateKey"))
		return
	}
	id := "github-app-" + string(cfg.Purpose)
	if updateID != "" && updateID != id {
		httpx.WriteError(w, httpx.BadRequest("A GitHub App cannot change its type or purpose"))
		return
	}
	if !h.esSvc.HasEncryptionKey() {
		httpx.WriteError(w, githubAppNoKey)
		return
	}
	store := h.appStore()
	ctx := r.Context()
	before, err := store.FindDoc(ctx, integrationCollection, id)
	if httpx.WriteError(w, err) {
		return
	}
	generation, _ := before["generation"].(string)
	if updateID == "" && before != nil {
		httpx.WriteError(w, githubAppConflict)
		return
	}
	if updateID != "" && (before["thirdParty"] != githubAppType || generation == "") {
		httpx.WriteError(w, httpx.NotFound("GitHub App registration not found"))
		return
	}
	check := h.githubAppCheck
	if check == nil {
		check = func(ctx context.Context, client *githubapp.Client) error { return client.Check(ctx) }
	}
	if err := check(ctx, client); err != nil {
		var status *githubapp.StatusError
		if errors.Is(err, githubapp.ErrConfig) || (errors.As(err, &status) && status.Status == 401) {
			httpx.WriteError(w, httpx.BadRequest("GitHub App identity, key or permissions do not match the requested purpose"))
		} else {
			httpx.WriteError(w, httpx.NewError(502, 502, "GitHub App verification unavailable"))
		}
		return
	}
	sealed, ok := h.esSvc.EncryptSecret(map[string]any{"clientSecret": cfg.ClientSecret, "privateKey": cfg.PrivateKey}).(map[string]any)
	if !ok || sealed["clientSecret"] == cfg.ClientSecret || sealed["privateKey"] == cfg.PrivateKey {
		httpx.WriteError(w, githubAppNoKey)
		return
	}
	public := pgdoc.M{"purpose": string(cfg.Purpose), "appId": cfg.AppID, "clientId": cfg.ClientID, "slug": cfg.Slug}
	doc := integrationDoc("GitHub App ("+string(cfg.Purpose)+")", "", githubAppType, public, sealed, nil)
	// The purpose is the unique key. The generation changes on every save,
	// including re-registration of the same App after deletion.
	doc["_id"], doc["generation"] = id, pgdoc.NewID()
	if updateID == "" {
		err = store.InsertDocKeepID(ctx, integrationCollection, doc)
		if pgdoc.IsDup(err) {
			err = githubAppConflict
		}
	} else {
		var changed bool
		changed, err = store.replaceGitHubApp(ctx, id, generation, doc)
		if err == nil && !changed {
			err = githubAppConflict
		}
	}
	if httpx.WriteError(w, err) {
		return
	}
	if h.integrationsChanged != nil {
		h.integrationsChanged()
	}
	if before != nil {
		audit.RecordSnapshots(ctx, shapeIntegration(maps.Clone(before)), shapeIntegration(maps.Clone(doc)))
	}
	httpx.OK(w, integrationDto(maps.Clone(doc)))
}

// Only configured HTTPS origins are used; the browser cannot supply a return URL or permissions.
func (h *Handler) SetGitHubAppOrigins(admin, customer string) {
	h.githubAppAdminOrigin = githubAppOrigin(admin)
	h.githubAppClientOrigin = githubAppOrigin(customer)
}

func githubAppOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.EscapedPath() != "" && u.EscapedPath() != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (h *Handler) githubManifestSite(w http.ResponseWriter, r *http.Request) *platformlife.Installation {
	w.Header().Set("Cache-Control", "no-store")
	rc := httpx.RC(r.Context())
	if rc == nil || rc.Sub == "" || rc.PAT || rc.ProjectToken != nil || rc.SigV4KeyID != "" {
		httpx.Err(w, 403, 403, "An operator session is required")
		return nil
	}
	if !h.platformGate(w, r, externalServiceManagePerm) || !h.require(w, r, integrationManagePerm) {
		return nil
	}
	if !h.esSvc.HasEncryptionKey() {
		httpx.WriteError(w, githubAppNoKey)
		return nil
	}
	in, err := h.platform.Get(r.Context(), chi.URLParam(r, "id"))
	if platformStoreErr(w, err) {
		return nil
	}
	return in
}

func (h *Handler) githubManifestStart(w http.ResponseWriter, r *http.Request) {
	in := h.githubManifestSite(w, r)
	if in == nil {
		return
	}
	if h.githubAppAdminOrigin == "" || h.githubAppClientOrigin == "" {
		httpx.Err(w, 503, 503, "Configure the admin and client console HTTPS origins before creating a GitHub App")
		return
	}
	ctx := r.Context()
	before, err := h.appStore().FindDoc(ctx, integrationCollection, buildsAppID)
	if httpx.WriteError(w, err) {
		return
	}
	if before != nil {
		httpx.WriteError(w, githubAppConflict)
		return
	}
	state := rand.Text()
	flows := h.repo.c(githubManifestFlows)
	if err := flows.Upsert(ctx, githubManifestFlowID(r, in.ID), pgdoc.M{
		"digest": githubManifestDigest(state), "expires": time.Now().Add(15 * time.Minute).Unix(),
	}); httpx.WriteError(w, err) {
		return
	}
	callback := h.githubAppAdminOrigin + "/github/builds/callback?" + url.Values{"installation": {in.ID}, "location": {in.ServiceID}}.Encode()
	// Omit the name so GitHub asks the operator to pick one unique to their account.
	// No hook_attributes: GitHub refuses that object without a public URL, and no webhook is wanted.
	manifest := pgdoc.M{
		"url": h.githubAppClientOrigin, "redirect_url": callback,
		"callback_urls": []string{h.githubAppClientOrigin + "/github/callback"},
		"public":        true, "request_oauth_on_install": true,
		"default_permissions": pgdoc.M{"contents": "read"}, "default_events": []string{},
	}
	httpx.OK(w, pgdoc.M{"manifest": manifest, "state": state})
}

func (h *Handler) githubManifestReturn(w http.ResponseWriter, r *http.Request) {
	in := h.githubManifestSite(w, r)
	if in == nil {
		return
	}
	var q struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if !decodeStrictLimited(w, r, &q, 2048) {
		return
	}
	if q.Code == "" || len(q.Code) > 100 || q.State == "" || len(q.State) > 128 {
		httpx.WriteError(w, httpx.BadRequest("Invalid GitHub App callback"))
		return
	}
	ctx := r.Context()
	// Delete atomically before making any outbound request. The stored hash is
	// not a bearer value; another operator or installation cannot consume it.
	ok, err := h.repo.c(githubManifestFlows).DeleteOne(ctx, pgdoc.M{
		"_id": githubManifestFlowID(r, in.ID), "digest": githubManifestDigest(q.State),
		"expires": pgdoc.M{"$gt": time.Now().Unix()},
	})
	if httpx.WriteError(w, err) {
		return
	}
	if !ok {
		httpx.WriteError(w, httpx.BadRequest("GitHub App registration expired or changed; start again"))
		return
	}
	before, err := h.appStore().FindDoc(ctx, integrationCollection, buildsAppID)
	if httpx.WriteError(w, err) {
		return
	}
	if before != nil {
		httpx.WriteError(w, githubAppConflict)
		return
	}
	convert := h.githubAppConvert
	if convert == nil {
		convert = githubapp.ConvertManifest
	}
	cfg, err := convert(ctx, githubapp.Builds, q.Code)
	if err != nil {
		var status *githubapp.StatusError
		if errors.Is(err, githubapp.ErrConfig) || (errors.As(err, &status) && (status.Status == 404 || status.Status == 422)) {
			httpx.WriteError(w, httpx.BadRequest("GitHub App registration code or permissions were rejected; start again"))
		} else {
			httpx.Err(w, 502, 502, "GitHub App conversion unavailable; start again")
		}
		return
	}
	h.persistGitHubApp(w, r, cfg, "")
}

func githubManifestDigest(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

// At most one pending flow per operator and installation, on any API replica.
func githubManifestFlowID(r *http.Request, installation string) string {
	rc := httpx.RC(r.Context())
	scope, _ := json.Marshal([]string{rc.Issuer, rc.Sub, installation})
	return githubManifestDigest(string(scope))
}
