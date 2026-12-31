package project

import (
	"context"
	"log/slog"
	"net/http"
	"reflect"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	identityRBACGroup = "rbac.authorization.k8s.io"
	identityRBACName  = "proxcloud-registry-identity"
)

func registryIdentityObjects() (role, binding map[string]any) {
	// Keep the grant identical to the chart's ClusterResourceSet. It is for one audience and system:nodes only.
	object := func(kind string) map[string]any {
		return map[string]any{"apiVersion": identityRBACGroup + "/v1", "kind": kind, "metadata": map[string]any{"name": identityRBACName}}
	}
	role, binding = object("ClusterRole"), object("ClusterRoleBinding")
	role["rules"] = []any{map[string]any{"apiGroups": []any{""}, "resources": []any{registry.ClusterAudience}, "verbs": []any{"request-serviceaccounts-token-audience"}}}
	binding["roleRef"] = map[string]any{"apiGroup": identityRBACGroup, "kind": "ClusterRole", "name": identityRBACName}
	binding["subjects"] = []any{map[string]any{"apiGroup": identityRBACGroup, "kind": "Group", "name": "system:nodes"}}
	return role, binding
}

type registryIdentityRBAC interface {
	GetClusterScoped(context.Context, string, string, string, string) (map[string]any, error)
	ApplyClusterScoped(context.Context, string, string, string, map[string]any) error
}

func registryIdentityRulePresent(ctx context.Context, c registryIdentityRBAC) (bool, error) {
	role, err := c.GetClusterScoped(ctx, identityRBACGroup, "v1", "clusterroles", identityRBACName)
	if err != nil || role == nil {
		return false, err
	}
	binding, err := c.GetClusterScoped(ctx, identityRBACGroup, "v1", "clusterrolebindings", identityRBACName)
	if err != nil || binding == nil {
		return false, err
	}
	wantRole, wantBinding := registryIdentityObjects()
	return registryIdentityRoleMatches(role, wantRole) && registryIdentityBindingMatches(binding, wantBinding), nil
}

func registryIdentityRoleMatches(have, want map[string]any) bool {
	return have["aggregationRule"] == nil && reflect.DeepEqual(have["rules"], want["rules"])
}

func registryIdentityBindingMatches(have, want map[string]any) bool {
	return reflect.DeepEqual(have["roleRef"], want["roleRef"]) && reflect.DeepEqual(have["subjects"], want["subjects"])
}

func repairRegistryIdentityRule(ctx context.Context, c registryIdentityRBAC) error {
	role, binding := registryIdentityObjects()
	// An immutable roleRef or an aggregated role under our reserved name isn't safe to replace automatically.
	haveRole, err := c.GetClusterScoped(ctx, identityRBACGroup, "v1", "clusterroles", identityRBACName)
	if err != nil {
		return clusterUnread(err)
	}
	haveBinding, err := c.GetClusterScoped(ctx, identityRBACGroup, "v1", "clusterrolebindings", identityRBACName)
	if err != nil {
		return clusterUnread(err)
	}
	if haveRole["aggregationRule"] != nil || haveBinding != nil && !reflect.DeepEqual(haveBinding["roleRef"], binding["roleRef"]) {
		return conflict("Another RBAC object uses the platform's name proxcloud-registry-identity. Remove or rename it before repairing")
	}
	roleOK := registryIdentityRoleMatches(haveRole, role)
	bindingOK := registryIdentityBindingMatches(haveBinding, binding)
	if roleOK && bindingOK {
		return nil // no rewrite on a retry that finds the rule already restored
	}
	if !roleOK {
		writeErr := c.ApplyClusterScoped(ctx, identityRBACGroup, "v1", "clusterroles", role)
		// A lost apply response is not proof that nothing changed. Read back before binding,
		// including after success: admission may have changed the stored rule.
		observed, err := c.GetClusterScoped(ctx, identityRBACGroup, "v1", "clusterroles", identityRBACName)
		if err != nil || !registryIdentityRoleMatches(observed, role) {
			return registryRepairUnconfirmed(err, writeErr)
		}
	}
	var writeErr error
	if !bindingOK {
		writeErr = c.ApplyClusterScoped(ctx, identityRBACGroup, "v1", "clusterrolebindings", binding)
	}
	present, err := registryIdentityRulePresent(ctx, c)
	if err != nil || !present {
		return registryRepairUnconfirmed(err, writeErr)
	}
	return nil
}

func registryRepairUnconfirmed(readErr, writeErr error) error {
	msg := "Could not confirm the registry rule after Repair. Refresh attachments and retry if the rule is still missing"
	if readErr != nil {
		return conflict(msg).WithCause(readErr)
	}
	if writeErr != nil {
		return conflict(msg).WithCause(writeErr)
	}
	return conflict(msg)
}

func identityKubernetesVersion(version string) (supported, known bool) {
	major, minor, _, err := kamaji.ParseVersion(version)
	return err == nil && (major > 1 || major == 1 && minor >= 35), err == nil
}

// registryReadyNodeCounts counts the Ready nodes that were set up for this host. The Application names a new host at once,
// while the workers that were there are not replaced yet.
func registryReadyNodeCounts(nodes []map[string]any, host string) (ready, total int) {
	label := kamaji.RegistryIdentityNodeLabel(host)
	for _, node := range nodes {
		meta, _ := node["metadata"].(map[string]any)
		if meta["deletionTimestamp"] != nil {
			continue
		}
		total++
		labels, _ := meta["labels"].(map[string]any)
		if labels[label] != "1" {
			continue
		}
		status, _ := node["status"].(map[string]any)
		conditions, _ := status["conditions"].([]any)
		for _, raw := range conditions {
			c, _ := raw.(map[string]any)
			if c["type"] == "Ready" && c["status"] == "True" {
				ready++
				break
			}
		}
	}
	return ready, total
}

func (h *Handler) registryAttachmentReadiness(ctx context.Context, cr *cloud.CloudResource, host string, view *registryAttachmentView) {
	ks, err := h.attachmentKamaji(ctx, cr)
	if err != nil {
		return
	}
	version, configured, err := ks.RegistryIdentityConfig(ctx, cr.ProjectID, cr.ExternalID, host)
	if err != nil {
		return
	}
	if supported, known := identityKubernetesVersion(version); !supported {
		if known {
			view.State = "tooOld"
		}
		return
	}
	if !configured {
		view.State = "needsUpdate"
		return
	}
	tenant, err := registryAttachmentTenant(ctx, ks, cr)
	if err != nil {
		return
	}
	nodes, err := tenant.ListNodes(ctx)
	if err != nil {
		return
	}
	view.ReadyNodes, view.TotalNodes = registryReadyNodeCounts(nodes, host)
	present, err := registryIdentityRulePresent(ctx, tenant)
	if err != nil {
		return
	}
	switch {
	case !present:
		view.State = "ruleMissing"
	case view.ReadyNodes == view.TotalNodes && view.TotalNodes > 0:
		view.State = "ready"
	default:
		view.State = "waitingForNodes"
	}
}

func (h *Handler) registryAttachmentRepair(w http.ResponseWriter, r *http.Request) {
	u, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	if err := refuseNewUsage(p); err != nil {
		h.fail(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), tenantReadWait)
	defer cancel()
	cr, err := h.attachmentCluster(ctx, p, chi.URLParam(r, "clusterId"))
	if err != nil {
		h.fail(w, err)
		return
	}
	var a registryAttachment
	found, err := h.cloud.DB().C(registryAttachmentsCollection).Get(ctx, registryAttachmentID(es.ID, cr.ServiceID, cr.ExternalID), &a)
	if err != nil {
		h.fail(w, err)
		return
	}
	if !found || !a.belongsTo(p.ID, es.ID, cr.ServiceID, cr.ExternalID) {
		h.fail(w, httpx.NotFound("Registry attachment not found"))
		return
	}
	cfg, err := es.RegistryConfig()
	if err != nil {
		h.fail(w, err)
		return
	}
	ks, err := h.attachmentKamaji(ctx, cr)
	if err != nil {
		h.fail(w, attachmentClusterError(err))
		return
	}
	version, configured, err := ks.RegistryIdentityConfig(ctx, p.ID, cr.ExternalID, cfg.Host)
	if err != nil {
		h.fail(w, attachmentClusterError(err))
		return
	}
	if supported, _ := identityKubernetesVersion(version); !supported || !configured {
		h.fail(w, conflict("Update the cluster to Kubernetes 1.35 or later and a platform chart configured for this registry before repairing"))
		return
	}
	tenant, err := registryAttachmentTenant(ctx, ks, cr)
	if err != nil {
		h.fail(w, clusterUnread(err))
		return
	}
	err = repairRegistryIdentityRule(ctx, tenant)
	ev := registryAudit(u, p, audit.ActionUpdate)
	ev.ResourceMetadata = map[string]any{"field": "registryAttachment", "operation": "repair", "registryId": es.ID, "serviceId": cr.ServiceID, "clusterId": cr.ID}
	if err != nil {
		ev.Outcome = audit.OutcomeFailure
	}
	h.audit.LogAsync(ev)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]bool{"repaired": true})
}

func (h *Handler) dropClusterRegistryAttachments(ctx context.Context, cr *cloud.CloudResource) {
	// The pull authorizer refuses a deleted cluster independently of this cleanup.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tenantReadWait)
	defer cancel()
	if _, err := h.cloud.DB().C(registryAttachmentsCollection).DeleteMany(ctx, pgdoc.M{
		"projectId": cr.ProjectID, "clusterProjectId": cr.ProjectID, "serviceId": cr.ServiceID, "refId": cr.ExternalID,
	}); err != nil {
		slog.Warn("registry: could not remove attachments of a deleted cluster", "cluster", cr.ExternalID, "err", err)
	}
}
