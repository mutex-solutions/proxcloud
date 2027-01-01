package billingresource

import (
	"context"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// A share without an export cannot be used, so it costs nothing. A row from before the status counts as usable.
func TestShareWithoutAnExportIsNotBilled(t *testing.T) {
	for status, want := range map[any]int{"available": 1, nil: 1, "error": 0} {
		got, err := NewShareProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{},
			&cloud.CloudResource{Data: map[string]any{"share": map[string]any{"name": "data", "status": status, "sizeBytes": 1 << 30}}})
		if err != nil || len(got) != want {
			t.Errorf("status %v: %d resources, %v", status, len(got), err)
		}
	}
}
