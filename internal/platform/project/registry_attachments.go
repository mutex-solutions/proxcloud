package project

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/sync/errgroup"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	registryAttachmentsCollection = "registry_attachments"
	attachmentCluster             = "cluster"
	attachmentNamespaces          = "namespaces"
	maxAttachmentNamespaces       = 100
)

type registryAttachmentScope struct {
	Scope      string   `json:"scope"`
	Namespaces []string `json:"namespaces"`
}

func (s *registryAttachmentScope) validate() error {
	switch s.Scope {
	case attachmentCluster:
		if len(s.Namespaces) != 0 {
			return httpx.BadRequest("Whole cluster access does not take namespace names")
		}
	case attachmentNamespaces:
		if len(s.Namespaces) == 0 || len(s.Namespaces) > maxAttachmentNamespaces {
			return httpx.BadRequest("Choose between 1 and 100 namespaces")
		}
		for _, name := range s.Namespaces {
			if !namespaceRe.MatchString(name) {
				return httpx.BadRequest("Namespace names must have 1 to 63 lowercase letters, digits and hyphens, with no hyphen at their start or end")
			}
		}
	default:
		return httpx.BadRequest("Scope must be cluster or namespaces")
	}
	// Normalize before comparing or storing. Names need not exist yet.
	if s.Namespaces == nil {
		s.Namespaces = []string{}
	}
	slices.Sort(s.Namespaces)
	s.Namespaces = slices.Compact(s.Namespaces)
	return nil
}

type registryAttachmentView struct {
	registryAttachmentScope
	ClusterID   string     `json:"clusterId"`
	ClusterName string     `json:"clusterName"`
	ReadyNodes  int        `json:"readyNodes"`
	TotalNodes  int        `json:"totalNodes"`
	State       string     `json:"state"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
}

// clusterDisplayName is the name a person gave the cluster, else its id at the provider.
func clusterDisplayName(cr *cloud.CloudResource) string {
	cluster, _ := cr.Data["cluster"].(map[string]any)
	return cmp.Or(strAny(cluster["name"]), cr.ExternalID)
}

func registryAttachmentViewOf(cr *cloud.CloudResource, a registryAttachment) registryAttachmentView {
	names := a.Namespaces
	if names == nil {
		names = []string{}
	}
	return registryAttachmentView{ClusterID: cr.ID, ClusterName: clusterDisplayName(cr), LastUsedAt: a.LastUsedAt,
		registryAttachmentScope: registryAttachmentScope{Scope: a.Scope, Namespaces: names}, State: "unreachable"}
}

func managedAttachmentCluster(cr *cloud.CloudResource, p *Project) bool {
	return resourceOwnedBy(cr, p.ID) && cr.Type == cloud.TypeKubernetesCluster && cr.ServiceID != "" && cr.ExternalID != "" && p.HasService(cr.ServiceID)
}

func (h *Handler) attachmentCluster(ctx context.Context, p *Project, id string) (*cloud.CloudResource, error) {
	cr, err := h.cloud.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if !managedAttachmentCluster(cr, p) {
		return nil, errNoSuchCluster
	}
	return cr, nil
}

func (h *Handler) attachmentKamaji(ctx context.Context, cr *cloud.CloudResource) (*kamaji.Service, error) {
	es, err := h.esSvc.Get(ctx, cr.ServiceID)
	if errors.Is(err, externalservice.ErrNotFound) {
		return nil, errNoSuchCluster
	}
	if err != nil {
		return nil, err
	}
	if !es.IsKamaji() {
		return nil, errNoSuchCluster
	}
	if h.kamajiFor == nil {
		return nil, errors.New("managed kubernetes is not configured")
	}
	return h.kamajiFor(es)
}

func (h *Handler) registryAttachmentList(w http.ResponseWriter, r *http.Request) {
	_, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	cfg, err := es.RegistryConfig()
	if err != nil {
		h.fail(w, err)
		return
	}
	ctx := r.Context()
	rows, views := []registryAttachment{}, []registryAttachmentView{}
	if err := h.cloud.DB().C(registryAttachmentsCollection).Find(ctx, pgdoc.M{"projectId": p.ID, "registryId": es.ID, "clusterProjectId": p.ID}, &rows); err != nil {
		h.fail(w, err)
		return
	}
	clusters := make([]*cloud.CloudResource, 0, len(rows))
	for _, a := range rows {
		cr, err := h.cloud.FindByServiceIDAndExternalID(ctx, a.ServiceID, a.RefID)
		if err != nil {
			h.fail(w, err)
			return
		}
		if managedAttachmentCluster(cr, p) {
			clusters = append(clusters, cr)
			views = append(views, registryAttachmentViewOf(cr, a))
		}
	}
	// A slow or unreachable tenant cannot block the list or make another row look ready.
	check, cancel := context.WithTimeout(ctx, tenantReadWait)
	defer cancel()
	var probes errgroup.Group
	probes.SetLimit(8)
	for i, cr := range clusters {
		probes.Go(func() error {
			if check.Err() == nil {
				h.registryAttachmentReadiness(check, cr, cfg.Host, &views[i])
			}
			return nil
		})
	}
	_ = probes.Wait()
	slices.SortFunc(views, func(a, b registryAttachmentView) int {
		return cmp.Or(cmp.Compare(a.ClusterName, b.ClusterName), cmp.Compare(a.ClusterID, b.ClusterID))
	})
	httpx.OK(w, views)
}

func (h *Handler) registryAttachmentPut(w http.ResponseWriter, r *http.Request) {
	h.registryAttachmentChange(w, r, false)
}

func (h *Handler) registryAttachmentDelete(w http.ResponseWriter, r *http.Request) {
	h.registryAttachmentChange(w, r, true)
}

func (h *Handler) registryAttachmentChange(w http.ResponseWriter, r *http.Request, detach bool) {
	u, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	ctx := r.Context()
	cr, err := h.attachmentCluster(ctx, p, chi.URLParam(r, "clusterId"))
	if err != nil {
		h.fail(w, err)
		return
	}
	var scope registryAttachmentScope
	if !detach {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		dec.DisallowUnknownFields()
		if dec.Decode(&scope) != nil || dec.Decode(new(any)) != io.EOF {
			h.fail(w, httpx.BadRequest("The body must be {scope, namespaces}"))
			return
		}
		if err := scope.validate(); err != nil {
			h.fail(w, err)
			return
		}
		if h.regTokens == nil {
			h.fail(w, registryDown(nil))
			return
		}
		// No tenant API call here: attaching a typed namespace works with an unreachable cluster.
		if provider, err := h.esSvc.Get(ctx, cr.ServiceID); err != nil || !provider.IsKamaji() {
			if err == nil || errors.Is(err, externalservice.ErrNotFound) {
				err = errNoSuchCluster
			}
			h.fail(w, err)
			return
		}
		if _, err := h.customerRegistry(ctx, p, es); err != nil {
			h.fail(w, err)
			return
		}
	}
	db := h.cloud.DB()
	store := db.C(registryAttachmentsCollection)
	for _, table := range []*pgdoc.Store{store, db.C("auditEvent")} {
		if err := table.Ensure(ctx); err != nil {
			h.fail(w, err)
			return
		}
	}
	key := registryAttachmentID(es.ID, cr.ServiceID, cr.ExternalID)
	err = db.WithTx(ctx, func(tx context.Context) error {
		// Serialize with project teardown and a concurrent write, including the first PUT.
		var current Project
		found, err := db.C("project").GetForUpdate(tx, p.ID, &current)
		if err != nil {
			return err
		}
		if !found || !current.HasService(es.ID) {
			return errNoRegistry
		}
		// A row deleted before this lock cannot gain an attachment. A delete that waits drops it afterward.
		var live cloud.CloudResource
		found, err = db.C("cloudResource").GetForUpdate(tx, cr.ID, &live)
		if err != nil {
			return err
		}
		if !found || !managedAttachmentCluster(&live, &current) || live.ServiceID != cr.ServiceID || live.ExternalID != cr.ExternalID {
			return errNoSuchCluster
		}
		var a registryAttachment
		found, err = store.GetForUpdate(tx, key, &a)
		if err != nil {
			return err
		}
		if found && !a.belongsTo(p.ID, es.ID, cr.ServiceID, cr.ExternalID) {
			return errNoSuchCluster
		}
		action := audit.ActionDelete
		if detach {
			if !found { // idempotent
				return nil
			}
			if _, err := store.DeleteByID(tx, key); err != nil {
				return err
			}
		} else {
			if err := refuseNewUsage(&current); err != nil {
				return err
			}
			if _, err := h.registryTakesTokens(tx, &current, es.ID); err != nil {
				return err
			}
			action = audit.ActionUpdate
			if !found {
				action = audit.ActionCreate
				a = registryAttachment{ID: key, ProjectID: p.ID, RegistryID: es.ID, ServiceID: cr.ServiceID, RefID: cr.ExternalID,
					ClusterProjectID: p.ID, CreatedBy: u.Sub, CreatedAt: time.Now().UTC()}
			}
			if !a.setScope(scope) {
				return nil
			}
			if err := store.Upsert(tx, key, &a); err != nil {
				return err
			}
		}
		ev := registryAudit(u, p, action)
		ev.ResourceMetadata = map[string]any{"field": "registryAttachment", "registryId": es.ID, "serviceId": cr.ServiceID,
			"clusterId": cr.ID, "scope": a.Scope, "namespaces": a.Namespaces}
		return h.audit.Log(tx, ev)
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]bool{"attached": !detach})
}

func (a *registryAttachment) setScope(s registryAttachmentScope) bool {
	if a.Scope == s.Scope && slices.Equal(a.Namespaces, s.Namespaces) {
		return false
	}
	a.Scope, a.Namespaces = s.Scope, s.Namespaces
	return true
}

func registryAttachmentTenant(ctx context.Context, ks *kamaji.Service, cr *cloud.CloudResource) (*kamajik8s.Client, error) {
	kc, err := ks.TenantKubeconfig(ctx, cr.ProjectID, cr.ExternalID)
	if err != nil {
		return nil, err
	}
	return kamajik8s.New(string(kc))
}

func (h *Handler) registryAttachmentNamespaces(w http.ResponseWriter, r *http.Request) {
	_, p, _, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), tenantReadWait)
	defer cancel()
	cr, err := h.attachmentCluster(ctx, p, chi.URLParam(r, "clusterId"))
	if err != nil {
		h.fail(w, err)
		return
	}
	ks, err := h.attachmentKamaji(ctx, cr)
	if err != nil {
		h.fail(w, attachmentClusterError(err))
		return
	}
	tenant, err := registryAttachmentTenant(ctx, ks, cr)
	if err != nil {
		h.fail(w, clusterUnread(err))
		return
	}
	items, err := tenant.ListNamespaces(ctx, "")
	if err != nil {
		h.fail(w, clusterUnread(err))
		return
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		m, _ := item["metadata"].(map[string]any)
		if n := strAny(m["name"]); namespaceRe.MatchString(n) && m["deletionTimestamp"] == nil {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	httpx.OK(w, names)
}

func attachmentClusterError(err error) error {
	if errors.Is(err, errNoSuchCluster) || errors.Is(err, kamaji.ErrNoCluster) {
		return errNoSuchCluster
	}
	return clusterUnread(err)
}
