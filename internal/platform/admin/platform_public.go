package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Read only the public configuration. No resolver comes from the installation request.
func (h *Handler) publicEdgeSites(ctx context.Context, pf *platformlife.Preflight) error {
	if pf.Installation.Spec.PublicEdge() == nil {
		return nil
	}
	rows, err := externalservice.NewRepo(h.repo.db).FindByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return err
	}
	var resolvers any
	for _, es := range rows {
		if es.ServesDNS() && resolvers == nil && !es.IsDisabled() {
			resolvers = es.Config["ownershipResolvers"]
		}
	}
	pf.PublicDNS, err = powerdns.OwnershipResolvers(resolvers)
	if err != nil {
		return err
	}
	all, err := h.platform.List(ctx)
	if err != nil {
		return err
	}
	claimed, err := project.ClaimedFunctionDomains(ctx, h.repo.db)
	if err != nil {
		return err
	}
	pf.ReservedDomains = append(pf.Installation.ReservedPublicDomains(all, rows), claimed...)
	return nil
}

// Saves and run starts check the last built edge, not the previous draft. The runner
// repeats the check under the same lock when it actually withdraws the edge.
func (h *Handler) publicEdgeChange(ctx context.Context, in *platformlife.Installation, remove bool) error {
	built := in.BuiltPublicEdge()
	if built == nil || !remove && sameJSONValue(built, in.Spec.PublicEdge()) {
		return nil
	}
	if in.Status.Providers == nil || in.Status.Providers.Sandbox == "" {
		return h.functionEdgeGone(ctx, in)
	}
	return h.repo.db.WithTx(ctx, func(tc context.Context) error { return h.FunctionEdgeFree(tc, in.Status.Providers.Sandbox) })
}

// functionEdgeGone confirms that a built edge went with its provider: the installation names no sandbox provider, and no
// row of its own holds an edge. An operator can delete the provider only when no custom domain is left on it.
func (h *Handler) functionEdgeGone(ctx context.Context, in *platformlife.Installation) error {
	if in.Status.Providers != nil && in.Status.Providers.Sandbox != "" {
		return platformlife.ErrProviderConflict
	}
	rows, err := h.repo.ListRaw(ctx, externalServiceCollection)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if cfg, _ := row["config"].(map[string]any); cfg[platformlife.ProviderMarker] == in.ID && functionEdge(cfg) != nil {
			return platformlife.ErrProviderConflict
		}
	}
	return nil
}

func publicEdgeConflict(err error) string {
	var refused *httpx.HTTPError
	if errors.As(err, &refused) && refused.Status == http.StatusConflict {
		return refused.Msg
	}
	return "Cannot check public access or custom domains of the sandbox provider. Retry before changing the edge."
}

// Only a run can withdraw a built edge. Keep the provider locked through the write.
func (h *Handler) withdrawFunctionEdge(ctx context.Context, id string, doc pgdoc.M) error {
	if err := h.FunctionEdgeFree(ctx, id); err != nil {
		return fmt.Errorf("%w: %s", platformlife.ErrProviderConflict, publicEdgeConflict(err))
	}
	return dropFunctionEdge(doc)
}

// Called inside PlatformSandboxSite's transaction, after the installation lock. A
// project cannot acquire a binding between the final check and losing the edge.
func (h *Handler) setBuiltPublicEdge(ctx context.Context, in *platformlife.Installation, site *platformlife.SandboxSite) error {
	id := site.FunctionProviderID
	if site.PublicEdge != nil {
		if err := h.repo.db.LockXact(ctx, project.FunctionDomainZonesLock); err != nil {
			return err
		}
	}
	if in.Status.Providers == nil || in.Status.Providers.Sandbox != id {
		return platformlife.ErrProviderConflict
	}
	var doc pgdoc.M
	found, err := h.repo.c(externalServiceCollection).GetForUpdate(ctx, id, &doc)
	if err != nil {
		return err
	}
	if !found && site.PublicEdge == nil {
		return nil
	}
	es := h.sandboxOf(doc)
	if es == nil || !platformlife.OwnsProvider(doc, in.ID) {
		return platformlife.ErrProviderConflict
	}
	cfg := es.SandboxConfig()
	edge := site.PublicEdge
	if edge == nil {
		if err := h.withdrawFunctionEdge(ctx, id, doc); err != nil {
			return err
		}
	} else {
		if !cfg.Shared || cfg.Kubeconfig == "" || cfg.Kubeconfig != site.Kubeconfig || es.SandboxProxmoxServiceID() != in.ServiceID ||
			cfg.FunctionPublicWakeToken == "" || cfg.FunctionPublicWakeToken == cfg.FunctionWakeToken || !sameJSONValue(edge, in.BuiltPublicEdge()) || !sameJSONValue(edge, in.Spec.PublicEdge()) {
			return fmt.Errorf("%w: the public proxy's connection or credentials changed. Apply again", platformlife.ErrProviderConflict)
		}
		if sameJSONValue(edge, cfg.Functions.PublicEdge) {
			return nil
		}
		if cfg.Functions.Public.Enabled || cfg.Functions.PublicEdge != nil {
			return fmt.Errorf("%w: switch off public access and remove the old edge first", platformlife.ErrProviderConflict)
		}
		// Again after Check: until now nothing kept a customer from claiming a name below this zone.
		claimed, err := project.ClaimedFunctionDomains(ctx, h.repo.db)
		if err != nil {
			return err
		}
		if why := in.Spec.PublicEdgeOverlap(claimed); why != "" {
			return fmt.Errorf("%w: %s", platformlife.ErrProviderConflict, why)
		}
		f := ensureMap(ensureMap(ensureConfig(doc), "sandbox"), "functions")
		f["publicEdge"] = edge
	}
	return h.repo.ReplaceDoc(ctx, externalServiceCollection, id, doc)
}
