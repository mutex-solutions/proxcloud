package billingresource

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// BaremetalProvider maps a rented physical server to an "instance" with is_bareMetal=true and the class as instance_type.
// The row exists from the verified delivery to the authorized return, and all of that time is charged: a status or a
// power state never changes it.
type BaremetalProvider struct{}

func (BaremetalProvider) Type() string { return cloud.TypeBaremetalServer }

func (BaremetalProvider) GetBillingInformation(_ context.Context, _ billingapi.BillingContext, cr *cloud.CloudResource) ([]*billingapi.BillingResource, error) {
	b := (&ServerProvider{}).instanceBR(cr, false)
	if b == nil {
		return nil, nil
	}
	b.Values["is_bareMetal"], b.SkipInterval = true, false
	return []*billingapi.BillingResource{b}, nil
}

// IsMetalRental reports a line of BaremetalProvider.
func IsMetalRental(b *billingapi.BillingResource) bool {
	return b != nil && b.ResourceType == "instance" && b.Values["is_bareMetal"] == true
}
