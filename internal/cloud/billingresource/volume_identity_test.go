package billingresource

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func TestVolumeUIDBilling(t *testing.T) {
	start := time.Now().UTC().Add(-time.Hour)
	handover := start.Add(time.Minute)
	v := map[string]any{"profile": "std", "size": 4}
	cr := &cloud.CloudResource{ID: "birth", Type: cloud.TypeVolume, CreatedAt: &start, HandedOverAt: &handover, Data: map[string]any{"volume": v}}
	check := func(id string) {
		t.Helper()
		lines, err := NewVolumeProvider().GetBillingInformation(t.Context(), billingapi.BillingContext{}, cr)
		stampResourceValues(lines, cr)
		if err != nil || len(lines) != 1 || lines[0].ResourceID != id || lines[0].CreatedAt != &handover || lines[0].Values["profile"] != v["profile"] || lines[0].Values["size"] != v["size"] {
			t.Fatalf("lines: %+v, err=%v", lines, err)
		}
	}
	check("birth")
	cr.ID, cr.UID, cr.VolumeBillingID = "next", "disk", "birth"
	v["profile"], v["size"] = "fast", 8
	check("birth")
	cr.ID, cr.UID, cr.VolumeBillingID = "replacement", "new-disk", "replacement"
	check("replacement")
}
