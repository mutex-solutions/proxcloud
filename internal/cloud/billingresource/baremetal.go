package billingresource

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// BaremetalProvider maps a rented physical server to an "instance" with is_bareMetal=true and the class as instance_type.
// The row exists from the verified delivery to the authorized return, and all of that time is charged: a status or a
// power state never changes it.
type BaremetalProvider struct {
	// Held: the rentals on record may be out of date, so nothing is charged now. Once it says false, a pass
	// charges the time of its own billing month. Earlier months stay uncharged.
	Held func(context.Context) bool
}

func (BaremetalProvider) Type() string { return cloud.TypeBaremetalServer }

func (p BaremetalProvider) GetBillingInformation(ctx context.Context, _ billingapi.BillingContext, cr *cloud.CloudResource) ([]*billingapi.BillingResource, error) {
	b := (&ServerProvider{}).instanceBR(cr, false)
	if b == nil {
		return nil, nil
	}
	b.Values["is_bareMetal"], b.SkipInterval = true, false
	b.NotEligibleForBilling = b.NotEligibleForBilling || p.Held != nil && p.Held(ctx)
	return []*billingapi.BillingResource{b}, nil
}

// IsMetalRental reports a line of BaremetalProvider.
func IsMetalRental(b *billingapi.BillingResource) bool {
	return b != nil && b.ResourceType == "instance" && b.Values["is_bareMetal"] == true
}
