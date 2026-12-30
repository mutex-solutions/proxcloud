package admin

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const githubAppType = "GitHubApp"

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
	client, keyErr := githubapp.New(cfg)
	if err != nil || keyErr != nil {
		httpx.WriteError(w, httpx.BadRequest("Provide the GitHub App purpose, appId, clientId, slug, clientSecret and RSA privateKey"))
		return
	}
	id := "github-app-" + string(cfg.Purpose)
	if updateID != "" && updateID != id {
		httpx.WriteError(w, httpx.BadRequest("A GitHub App cannot change its type or purpose"))
		return
	}
	noKey := httpx.NewError(503, 503, "GitHub App registration requires credential encryption")
	if !h.esSvc.HasEncryptionKey() {
		httpx.WriteError(w, noKey)
		return
	}
	store := h.githubAppStore
	if store == nil {
		store = h.repo
	}
	ctx := r.Context()
	before, err := store.FindDoc(ctx, integrationCollection, id)
	if httpx.WriteError(w, err) {
		return
	}
	conflict := httpx.NewError(409, 409, "GitHub App already registered or changed; reload the integration before replacing it")
	generation, _ := before["generation"].(string)
	if updateID == "" && before != nil {
		httpx.WriteError(w, conflict)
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
		httpx.WriteError(w, noKey)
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
			err = conflict
		}
	} else {
		var changed bool
		changed, err = store.replaceGitHubApp(ctx, id, generation, doc)
		if err == nil && !changed {
			err = conflict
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
