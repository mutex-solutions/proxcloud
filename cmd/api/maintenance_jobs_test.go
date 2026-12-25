package main

import (
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/scheduler"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// A portal with managed services looks for their lost machines without a setting, and one without them does not.
func TestMaintenanceJobs(t *testing.T) {
	names := func(jobs []scheduler.Job) (out []string) {
		for _, j := range jobs {
			out = append(out, j.Name)
		}
		return out
	}
	if got := names(maintenanceJobs(nil, nil, nil, nil, nil)); !slices.Equal(got, []string{"dnsTokenCleanup", "dnsNames", "dnsNamesPowerDNS", "certificates", "certificatePlaces", "databaseSweep", "backupExpiry"}) {
		t.Errorf("without managed services: %v", got)
	}
	jobs := maintenanceJobs(nil, nil, nil, nil, &platformlife.LostMachines{})
	if got := names(jobs); !slices.Equal(got, []string{"dnsTokenCleanup", "dnsNames", "dnsNamesPowerDNS", "certificates", "certificatePlaces", "databaseSweep", "backupExpiry", "platformLostMachines"}) {
		t.Fatalf("with managed services: %v", got)
	}
	if j := jobs[7]; j.Spec != scheduler.LostMachinesSpec || j.AtMostFor != time.Minute || j.AtLeastFor != 10*time.Second || j.Fn == nil {
		t.Errorf("%+v", j)
	}
}
