package project

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// workloadRules is the table of the workloads that may act as a service account without a stored key.
const workloadRules = "workload_rules"

const (
	workloadKubernetes = "kubernetes"
	workloadGitHub     = "github"
)

var (
	workloadRepositoryRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)
	workloadBranchRe     = regexp.MustCompile(`^[^\p{Z}\p{Cc}*]{1,255}$`)
)

// maxWorkloadRules is how many rules one service account has.
const maxWorkloadRules = 20

// workloadRuleView is a rule as the API answers it.
type workloadRuleView struct {
	ID            string     `json:"id"`
	Kind          string     `json:"kind"`
	ClusterID     string     `json:"clusterId,omitempty"` // the cloud resource
	Namespace     string     `json:"namespace,omitempty"`
	Account       string     `json:"account,omitempty"`
	Repository    string     `json:"repository,omitempty"`
	Branch        string     `json:"branch,omitempty"`
	MadeBy        string     `json:"madeBy"`
	CreatedAt     time.Time  `json:"createdAt"`
	LastUsedAt    *time.Time `json:"lastUsedAt,omitempty"`
	LastRefusedAt *time.Time `json:"lastRefusedAt,omitempty"`
	LastRefusal   string     `json:"lastRefusal,omitempty"` // one of the fixed sentences of workload_exchange.go

	// In answers only.
	ClusterName string `json:"clusterName,omitempty"`
	Audience    string `json:"audience,omitempty"`
	TokenURL    string `json:"tokenUrl,omitempty"`
}

// workloadRule says that one workload may act as one service account. It belongs to the organization it was made in: an
// older portal can move a project without knowing this table.
type workloadRule struct {
	workloadRuleView
	OrganizationID   string `json:"organizationId"`
	ProjectID        string `json:"projectId"`
	ServiceAccountID string `json:"serviceAccountId"`
	RepositoryID     string `json:"repositoryId,omitempty"` // pinned on first successful GitHub exchange
}

const workloadAudiencePrefix = "proxcloud-"

// audience is what the workload asks its own token for, and sends as audience in the exchange.
func (r workloadRule) audience() string { return workloadAudiencePrefix + r.ID }

// viewWorkloadRule names the exchange with its host: a workload has no address of its own to complete a path with.
func (h *Handler) viewWorkloadRule(r *http.Request, rule workloadRule, clusterName string) workloadRuleView {
	v := rule.workloadRuleView
	v.ClusterName, v.Audience, v.TokenURL = clusterName, rule.audience(), h.publicBase(r)+"/api/v1/iam/token"
	return v
}

// requireWorkloadIdentity refuses while the operator's switch is off.
func (h *Handler) requireWorkloadIdentity(ctx context.Context) error {
	access, err := h.svc.AccessSwitches(ctx)
	if err != nil {
		return httpx.AccessUnchecked(err)
	}
	if !access.WorkloadIdentity {
		return httpx.Forbidden("The operator has switched off workload identity.")
	}
	return nil
}

// dropWorkloadRules joins the transaction that ends what the rules stand on.
func dropWorkloadRules(ctx context.Context, db *pgdoc.DB, filter pgdoc.M) error {
	_, err := db.C(workloadRules).DeleteMany(ctx, filter)
	return err
}

func (h *Handler) workloadRoutes(r chi.Router) {
	r.Get("/project/{id}/service-accounts/{accountId}/workloads", h.workloadRuleList)
	r.Post("/project/{id}/service-accounts/{accountId}/workloads", h.workloadRuleCreate)
	r.Delete("/project/{id}/service-accounts/{accountId}/workloads/{ruleId}", h.workloadRuleDelete)
	r.Post("/iam/token", h.workloadExchange) // the workload's own identity token is the auth (public in pkg/auth)
}

func (h *Handler) workloadRuleList(w http.ResponseWriter, r *http.Request) {
	p, _, ok := h.serviceLoginOwner(w, r)
	if !ok {
		return
	}
	var rules []workloadRule
	filter := pgdoc.M{"projectId": p.ID, "organizationId": p.OrganizationID, "serviceAccountId": chi.URLParam(r, "accountId")}
	if err := h.accessTokens.DB().C(workloadRules).Find(r.Context(), filter, &rules, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime))); err != nil {
		h.fail(w, httpx.AccessUnchecked(err))
		return
	}
	names := map[string]string{}
	if slices.ContainsFunc(rules, func(rule workloadRule) bool { return rule.Kind == workloadKubernetes }) {
		clusters, err := h.cloud.FindByProjectAndType(r.Context(), p.ID, cloud.TypeKubernetesCluster)
		if err != nil {
			h.fail(w, err)
			return
		}
		for i := range clusters {
			names[clusters[i].ID] = clusterDisplayName(&clusters[i])
		}
	}
	out := make([]workloadRuleView, len(rules))
	for i, rule := range rules {
		out[i] = h.viewWorkloadRule(r, rule, names[rule.ClusterID])
	}
	httpx.OK(w, out)
}

func (h *Handler) workloadRuleCreate(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.accessOwner(w, r, true)
	if !ok {
		return
	}
	if err := h.requireWorkloadIdentity(r.Context()); err != nil {
		h.fail(w, err)
		return
	}
	var req struct {
		Kind       string          `json:"kind"`
		ClusterID  string          `json:"clusterId"`
		Namespace  string          `json:"namespace"`
		Account    string          `json:"account"`
		Repository string          `json:"repository"`
		Branch     json.RawMessage `json:"branch"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
		h.fail(w, httpx.BadRequest("Send a Kubernetes or GitHub workload rule."))
		return
	}
	accountID := chi.URLParam(r, "accountId")
	rule := workloadRule{ProjectID: p.ID, ServiceAccountID: accountID, workloadRuleView: workloadRuleView{ID: "wi_" + pgdoc.NewID(),
		Kind: req.Kind, MadeBy: u.Sub, CreatedAt: time.Now().UTC()}}
	meta := map[string]any{"serviceAccountId": accountID, "kind": rule.Kind}
	clusterName := ""
	switch req.Kind {
	case workloadKubernetes:
		if req.Repository != "" || req.Branch != nil || req.ClusterID == "" || !namespaceRe.MatchString(req.Namespace) || !namespaceRe.MatchString(req.Account) {
			h.fail(w, httpx.BadRequest(`Expected {kind: "kubernetes", clusterId, namespace, account} with a Kubernetes namespace and service account name.`))
			return
		}
		cr, err := h.ownedResource(r.Context(), req.ClusterID, p)
		if err != nil {
			h.fail(w, err)
			return
		}
		if cr == nil || cr.Type != cloud.TypeKubernetesCluster {
			h.fail(w, httpx.NotFound("Kubernetes cluster not found"))
			return
		}
		clusterName = clusterDisplayName(cr)
		rule.ClusterID, rule.Namespace, rule.Account = cr.ID, req.Namespace, req.Account
		meta["clusterId"], meta["namespace"], meta["account"] = rule.ClusterID, rule.Namespace, rule.Account
	case workloadGitHub:
		branch := "main"
		if req.Branch != nil {
			branch = ""
			if err := json.Unmarshal(req.Branch, &branch); err != nil {
				h.fail(w, httpx.BadRequest("The GitHub branch must be a string."))
				return
			}
		}
		if req.ClusterID != "" || req.Namespace != "" || req.Account != "" || !workloadRepositoryRe.MatchString(req.Repository) || !workloadBranchRe.MatchString(branch) {
			h.fail(w, httpx.BadRequest(`Expected {kind: "github", repository, branch?} with an owner/name and a branch of 1 to 255 characters without whitespace or wildcards.`))
			return
		}
		rule.Repository, rule.Branch = req.Repository, branch
		meta["repository"], meta["branch"] = rule.Repository, rule.Branch
	default:
		h.fail(w, httpx.BadRequest("The workload kind must be kubernetes or github."))
		return
	}
	err := h.writeAccess(r, u, p, audit.ActionCreate, "WORKLOAD_RULE", rule.ID, meta, func(ctx context.Context, f rbac.Facts) error {
		// Again, now that the account cannot change any more: the body and the lock may have taken a while.
		if err := h.requireWorkloadIdentity(ctx); err != nil {
			return err
		}
		sa, err := h.getServiceAccount(ctx, p, accountID)
		if err != nil {
			return err
		}
		if sa.Disabled || sa.Level == "full" {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "This service account cannot have workloads. Use one that is switched on, with the level read or manage.")
		}
		// The workload gets the whole level of the account: nobody gives away more than they hold.
		if err := canGrantLevel(f, p, rbac.TokenPermissions(sa.Level)); err != nil {
			return err
		}
		rules := h.accessTokens.DB().C(workloadRules)
		var existing []workloadRule
		if err := rules.Find(ctx, pgdoc.M{"projectId": p.ID, "serviceAccountId": accountID}, &existing); err != nil {
			return err
		}
		for _, other := range existing {
			if other.Kind == rule.Kind && other.ClusterID == rule.ClusterID && other.Namespace == rule.Namespace && other.Account == rule.Account &&
				strings.EqualFold(other.Repository, rule.Repository) && other.Branch == rule.Branch {
				return httpx.NewError(http.StatusConflict, http.StatusConflict, "A rule for this workload already exists.")
			}
		}
		if len(existing) >= maxWorkloadRules {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("This service account already has %d workload rules.", maxWorkloadRules))
		}
		rule.OrganizationID = p.OrganizationID
		_, err = rules.InsertOne(ctx, rule)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, h.viewWorkloadRule(r, rule, clusterName))
}

func (h *Handler) workloadRuleDelete(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.accessOwner(w, r, true)
	if !ok {
		return
	}
	id, accountID := chi.URLParam(r, "ruleId"), chi.URLParam(r, "accountId")
	err := h.writeAccess(r, u, p, audit.ActionDelete, "WORKLOAD_RULE", id, map[string]any{"serviceAccountId": accountID}, func(ctx context.Context, _ rbac.Facts) error {
		deleted, err := h.accessTokens.DB().C(workloadRules).DeleteOne(ctx, pgdoc.M{"_id": id, "projectId": p.ID, "serviceAccountId": accountID})
		if err != nil {
			return err
		}
		if !deleted {
			return httpx.NotFound("Workload not found")
		}
		tokens := tokenPrincipal{serviceAccountKind, accountID}.tokens(p.ID)
		tokens["madeBy"] = madeByWorkload(id)
		_, err = h.accessTokens.DeleteMany(ctx, tokens)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]any{})
}
