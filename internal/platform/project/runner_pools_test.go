package project

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const runnerPayload = `{"name":"go-linux","organization":"acme","serviceId":"compute","flavorId":"m","max":4`

func TestRunnerInput(t *testing.T) {
	for _, item := range []struct {
		extra string
		valid bool
		floor int
	}{
		{"", true, 1}, {`,"minIdle":0`, true, 0}, {`,"minIdle":-1`, false, 0}, {`,"minIdle":5`, false, 0}, {`,"max":1`, false, 0}, {`,"installationId":12`, false, 0}, {`,"groupId":12`, false, 0}, {`,"projectId":"another"`, false, 0}, {`,"network":"tenant"`, false, 0}, {`,"networkMode":"project-dhcp"`, false, 0}, {`,"networkId":"v1"`, true, 1}, {`,"longestMinutes":0`, false, 0}, {`,"longestMinutes":1441`, false, 0}, {`,"state":"ACTIVE"`, false, 0},
	} {
		c, err := runnerConfig(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(runnerPayload+item.extra+"}")))
		if (err == nil) != item.valid || item.valid && (c.MinIdle != item.floor || c.LongestMinutes != 360 || c.Group != "Default") {
			t.Errorf("%s: %+v %v", item.extra, c, err)
		}
	}
}

func runnerFixture(t *testing.T) (runners.Pool, runners.Admission, time.Time) {
	t.Helper()
	now := time.Now().UTC()
	c, err := runnerConfig(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(runnerPayload+"}")))
	if err != nil {
		t.Fatal(err)
	}
	a := runners.Admission{Binding: runners.Binding{ProjectID: "p", Organization: c.Organization, Group: c.Group, InstallationID: 123, GroupID: 99, AdminVerified: true, PrivateOnly: true, CheckedAt: now}, Effective: 2, PoolLimit: 5, SiteLimit: 10, VMQualified: true}
	p, err := runners.NewPool("pool", "p", c, runners.Size{VCPUs: 2, RAMMiB: 8192, DiskGiB: 40}, a.Binding, 5, now)
	if err != nil {
		t.Fatal(err)
	}
	return p, a, now
}

func TestRunnerQuotaAndStorage(t *testing.T) {
	p, _, now := runnerFixture(t)
	row := runnerRow(p, now)
	body, id, err := pgdoc.Marshal(&p)
	if err != nil {
		t.Fatal(err)
	}
	var restored runners.Pool
	if err = pgdoc.Unmarshal(body, id, &restored); err != nil || p != restored {
		t.Fatalf("pgdoc round trip %+v, %v", restored, err)
	}
	other := *row
	other.ServiceID = "other"
	standby := *row // the same quantities under the billing type hold no second quota
	standby.Type = cloud.TypeRunnerStandby
	u := pveUsageOf([]cloud.CloudResource{*row, other, standby}, p.ServiceID)
	if u != (pveQuotaDemand{Servers: 4, VCPUs: 8, RAMMb: 32768, DiskGb: 160}) {
		t.Fatalf("quota %+v", u)
	}
	larger := p
	larger.Max++
	added := pveMissing(runnerDemand(larger), runnerDemand(p))
	if err := checkPVEQuota(row.Data, added, func() (pveQuotaDemand, error) { return u, nil }, nil); err == nil {
		t.Fatal("edit admitted beyond limit")
	}
	if err := checkPVEQuota(row.Data, runnerDemand(p), func() (pveQuotaDemand, error) { return pveQuotaDemand{}, nil }, nil); err != nil {
		t.Fatal("could not reserve exact quota")
	}
	raw, err := json.Marshal(runnerSummary(p, runners.VMCounts{}))
	if err != nil || strings.Contains(string(raw), "installationId") || strings.Contains(string(raw), "groupId") || !strings.Contains(string(raw), "runs-on: go-linux") {
		t.Fatalf("response %s: %v", raw, err)
	}
}

func TestRunnerSummaryNamesTheShortage(t *testing.T) {
	p, _, _ := runnerFixture(t)
	p.State, p.Shortage = runners.Active, runners.ShortAddress
	if v := runnerSummary(p, runners.VMCounts{Starting: p.Max}); v.Shortage != runners.ShortAddress {
		t.Fatal("slots still waiting for an address", v.Shortage)
	}
	p.Shortage = runners.ShortStorage
	for _, tc := range []struct {
		state string
		vms   runners.VMCounts
		want  runners.Shortage
	}{
		{runners.Active, runners.VMCounts{Busy: 1}, runners.ShortStorage},
		{runners.Active, runners.VMCounts{Starting: 1, Idle: 1, Busy: 1, Removing: 1}, "max"},
		{runners.Draining, runners.VMCounts{Busy: 4}, ""},
		{runners.Paused, runners.VMCounts{}, ""},
	} {
		p.State = tc.state
		if v := runnerSummary(p, tc.vms); v.Shortage != tc.want || v.VMs != tc.vms {
			t.Errorf("%s %+v: %q, want %q", tc.state, tc.vms, v.Shortage, tc.want)
		}
	}
}

func TestRunnerShortage(t *testing.T) {
	for _, tc := range []struct {
		effective, eligible, allowed int
		storage, want                runners.Shortage
	}{
		{0, 1, 1, "", runners.ShortSite}, {2, 0, 0, "", runners.ShortSite}, {2, 2, 1, runners.ShortStorage, runners.ShortNode},
		{2, 1, 0, runners.ShortStorage, runners.ShortStorage}, {2, 1, 0, "", ""},
	} {
		if got := runnerShortage(tc.effective, tc.eligible, tc.allowed, tc.storage); got != tc.want {
			t.Errorf("%+v: %q", tc, got)
		}
	}
}

func TestRunnerLifecycle(t *testing.T) {
	old, a, now := runnerFixture(t)
	p := old
	if err := runnerChange(&p, 0, "resume", old, old, a, now); err != nil || p.State != runners.Paused || p.ScaleSetID != 0 || p.Control != runners.ResumePool {
		t.Fatal(err)
	}
	if err := runnerChange(&p, 0, "edit", p, p, a, now); err == nil {
		t.Fatal("edited pool with pending resume")
	}
	if err := runnerChange(&p, 1, "edit", p, p, a, now); err == nil {
		t.Fatal("edited live pool")
	}
	if err := runnerChange(&p, 1, "drain", p, p, runners.Admission{}, now); err != nil || p.State != runners.Draining || p.Want(4) != 0 {
		t.Fatal("drain should stop new work")
	}
	if err := runnerChange(&p, 0, "drain", p, p, runners.Admission{}, now); err != nil || p.State != runners.Paused {
		t.Fatal("did not pause")
	}
	changed := old
	changed.Max++
	if err := runnerChange(&changed, 0, "edit", old, old, a, now); err == nil {
		t.Fatal("stale edit")
	}
	older := old
	older.LongestMinutes = 7200 // stored before the limit of 24 hours
	if older.Validate() != nil || runnerChange(&older, 0, "resume", older, older, a, now) != nil {
		t.Fatal("an older pool cannot run on")
	}
	a.Binding.GroupID++
	if err := runnerChange(&p, 0, "resume", p, p, a, now); err == nil {
		t.Fatal("changed group accepted")
	}
}
