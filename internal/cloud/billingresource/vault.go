package billingresource

import (
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func vaultType() *billingapi.BillingResourceType {
	return &billingapi.BillingResourceType{ResourceType: "vault", Attributes: []billingapi.ResourceAttribute{
		{Name: "secret_count", Type: "number"}, {Name: "key_count", Type: "number"},
	}}
}

// VaultHour projects an explicit receipt only. Generic cloud rows and cached
// display counts must never drive billing, even if they claim a Vault type.
func VaultHour(h cloud.VaultUsageHour, payer, service, region, install, tariff string, observedBy time.Time) *billingapi.BillingResource {
	if !h.Valid() || h.Scope.Payer != payer || h.Scope.Service != service || h.Scope.Region != region || h.Scope.Installation != install || h.Tariff != tariff ||
		h.ObservedAt.After(observedBy) || (h.Secrets == 0 && h.Keys == 0) {
		return nil
	}
	b := &billingapi.BillingResource{ResourceID: h.ID, ProjectID: h.Scope.Project, ResourceType: "vault", BillingResourceType: vaultType(),
		CreatedAt: &h.From, DeletedAt: &h.Until, Values: map[string]any{"secret_count": h.Secrets, "key_count": h.Keys, "usage_hour": h.From}}
	StampLocation(b, region, service)
	return b
}
