package project

import (
	"context"
	"net/http"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// No shared overview DTO: adding a console feature must not widen the tool.
type vaultMetadataView struct {
	SecretCount int `json:"secretCount"`
	KeyCount    int `json:"keyCount"`
	SecretLimit int `json:"secretLimit"`
	KeyLimit    int `json:"keyLimit"`
}

type vaultMetadataFence interface {
	WithVaultMetadata(context.Context, string, string, string, string, func(string, string) error) error
}

// Only inspect the two attached provider records. Do not use Service.Get,
// which opens credentials for every provider. As in vaultUsageOwner, the
// installation's own ServiceID is independently checked under the site lock.
func (h *Handler) vaultMetadataProviders(r *http.Request, p *Project) ([]projectProvider, error) {
	params := r.URL.Query()
	service, location := params.Get("serviceId"), params.Get("location")
	var providers []projectProvider
	for _, id := range p.ServiceIDs() {
		if id != service && id != location {
			continue
		}
		var es externalservice.ExternalService
		ok, err := h.cloud.DB().C("externalService").Get(r.Context(), id, &es)
		if err != nil {
			return nil, vault.ErrUnavailable
		}
		if !ok || id == service && es.Status != externalservice.StatusPrivate || id == location && es.PVERegion() != p.ServiceRegion(id) {
			continue
		}
		providers = append(providers, projectProvider{&es, location})
	}
	return providers, nil
}

func (v *vaultProvider) metadata(ctx context.Context, t vaultTarget, org string) (vaultAnswer, error) {
	fence, ok := v.access.(vaultMetadataFence)
	if !ok || org == "" {
		return nil, vault.ErrUnavailable
	}
	var view *vaultMetadataView
	err := fence.WithVaultMetadata(ctx, t.installation, t.service, t.location, t.region, func(cluster, seal string) error {
		// Read on the original project lock session. No namespace API,
		// provisioning, credential issuance, metering or reconciliation.
		id := t.project + ":" + t.service
		row, found, err := v.bindings.load(ctx, id)
		if err != nil {
			return vault.ErrUnavailable
		}
		if !found {
			return vault.ErrNotFound
		}
		owner := vaultOwner{org, t.installation, t.location, t.region, cluster, seal}
		if row.Phase == vaultReview && row.owned(t, owner) {
			return vault.ErrConflict
		}
		if row.Phase != vaultReady || !row.owned(t, owner) {
			return vault.ErrUnavailable
		}
		site := vaultSite{binding: row.Namespace, secretLimit: vaultSecretLimit, keyLimit: vaultKeyLimit}
		q, err := v.quota(ctx, id, site)
		if err != nil || q == nil || !q.valid(row.Namespace) || !vaultObjectID.MatchString(q.InventoryRevision) {
			return vault.ErrUnavailable
		}
		for _, slots := range []map[string]vaultSlot{q.Secrets, q.Keys} {
			for _, slot := range slots {
				if slot.Pending {
					return vault.ErrConflict
				}
			}
		}
		n := q.counts()
		view = &vaultMetadataView{n.Secrets, n.Keys, site.secretLimit, site.keyLimit}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if view == nil || ctx.Err() != nil {
		return nil, vault.ErrUnavailable
	}
	return func() any { return *view }, nil
}
