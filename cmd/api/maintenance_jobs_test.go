package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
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
	if got := names(maintenanceJobs(nil, nil, nil, nil, nil, nil, nil, nil)); !slices.Equal(got, []string{"dnsTokenCleanup", "dnsNames", "dnsNamesPowerDNS", "reverseNames", "certificates", "certificatePlaces", "loadBalancerResume", "functionDomains", "databaseSweep", "databaseUsers", "backupExpiry", "gpuQuotaHolds", "clusterAPIAccess", "networkPeerings", "jobCleanup"}) {
		t.Errorf("without managed services: %v", got)
	}
	jobs := maintenanceJobs(nil, nil, nil, nil, nil, &platformlife.LostMachines{}, &platformlife.VaultJobs{}, nil)
	if got := names(jobs); !slices.Equal(got, []string{"dnsTokenCleanup", "dnsNames", "dnsNamesPowerDNS", "reverseNames", "certificates", "certificatePlaces", "loadBalancerResume", "functionDomains", "databaseSweep", "databaseUsers", "backupExpiry", "gpuQuotaHolds", "clusterAPIAccess", "networkPeerings", "platformLostMachines", "vaultSnapshots", "vaultPending", "vaultRevocations", "vaultReminders", "vaultRemovals", "jobCleanup"}) {
		t.Fatalf("with managed services: %v", got)
	}
	if j := jobs[6]; j.Spec != scheduler.LoadBalancerResumeSpec || j.AtMostFor != time.Minute || j.AtLeastFor != 10*time.Second || j.Fn == nil {
		t.Errorf("loadBalancerResume registration: %+v", j)
	}
	if j := jobs[13]; j.Spec != "45 * * * * *" || j.AtMostFor != 5*time.Minute || j.AtLeastFor != 10*time.Second || j.Fn == nil {
		t.Errorf("networkPeerings registration: %+v", j)
	}
	if j := jobs[14]; j.Spec != scheduler.LostMachinesSpec || j.AtMostFor != time.Minute || j.AtLeastFor != 10*time.Second || j.Fn == nil {
		t.Errorf("%+v", j)
	}
	if j := jobs[15]; j.Spec != scheduler.VaultSnapshotsSpec || j.AtMostFor != 50*time.Minute || j.AtLeastFor != 30*time.Second || j.Fn == nil {
		t.Errorf("%+v", j)
	}
	if j := jobs[16]; j.Spec != scheduler.VaultPendingSpec || j.AtMostFor != 4*time.Minute || j.AtLeastFor != 10*time.Second || j.Fn == nil {
		t.Errorf("vaultPending = %+v", j)
	}
	if j := jobs[18]; j.Spec != scheduler.VaultRemindersSpec || j.AtMostFor != 10*time.Minute || j.AtLeastFor != 30*time.Second || j.Fn == nil {
		t.Errorf("vaultReminders = %+v", j)
	}
	if j := jobs[17]; j.Spec != "25 * * * * *" || j.AtMostFor != time.Minute || j.AtLeastFor != 10*time.Second || j.Fn == nil {
		t.Errorf("%+v", j)
	}
}

// docs/jobs-scheduling.md lists every maintenance job with the times it has here, and no other one.
func TestMaintenanceJobsAreDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../docs/jobs-scheduling.md")
	if err != nil {
		t.Fatal(err)
	}
	_, part, _ := strings.Cut(string(doc), "\n### Maintenance jobs\n")
	part, _, _ = strings.Cut(part, "\n### ")
	short := func(d time.Duration) string {
		if d%time.Minute == 0 {
			return fmt.Sprintf("%dm", d/time.Minute)
		}
		return fmt.Sprintf("%ds", d/time.Second)
	}
	jobs := maintenanceJobs(nil, nil, nil, nil, nil, &platformlife.LostMachines{}, &platformlife.VaultJobs{}, nil)
	for _, j := range jobs {
		row := func(line string) bool {
			c := strings.Split(line, " | ")
			return len(c) == 5 && c[0] == "| `"+j.Name+"`" && c[1] == "`"+j.Spec+"`" && c[3] == short(j.AtMostFor)+" / "+short(j.AtLeastFor)
		}
		if !slices.ContainsFunc(strings.Split(part, "\n"), row) {
			t.Errorf("no row for %s, %s, %s / %s", j.Name, j.Spec, short(j.AtMostFor), short(j.AtLeastFor))
		}
	}
	if n := strings.Count(part, "\n| `"); n != len(jobs) {
		t.Errorf("%d jobs in the table, want %d", n, len(jobs))
	}
}
