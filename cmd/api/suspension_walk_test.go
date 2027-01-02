//go:build integration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// walkPVE is a one-node PVE that holds power states and can refuse a verb on a VM. It proves the calls the walk makes, not what
// real PVE would refuse.
type walkPVE struct {
	mu     sync.Mutex
	status map[int]string // running | paused | stopped
	pool   map[int]string
	calls  []string
	refuse map[string]bool // "resume 101"
	noRead map[int]bool    // status/current answers 500 for these
	down   bool
	onVerb func(verb string, id int)
	// late: the task of this verb is accepted, its first poll is refused, and it does its work just after the next read of the VM.
	late    string
	lateVM  int
	noTasks bool // the node's task list answers 500
	gateway bool // VM 101 routes a customer network
}

var walkQemu = regexp.MustCompile(`/nodes/n1/qemu/(\d+)/status/(\w+)`)

func (f *walkPVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	reply := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		http.Error(w, "gone", http.StatusInternalServerError)
		return
	}
	const vm = "/nodes/n1/qemu/101/"
	switch {
	case f.gateway && path == vm+"config":
		reply(map[string]string{"tags": "proxcloud;pc-gateway", "smbios1": "uuid=gateway-uuid", "net0": "virtio,bridge=xfw12345,firewall=1"})
	case f.gateway && path == "/cluster/sdn/vnets/xfw12345/subnets":
		reply([]map[string]string{{"cidr": "192.0.2.0/24"}})
	case f.gateway && path == vm+"firewall/rules":
		if f.refuse["firewall"] {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, `{"data":[{"type":"in","action":"ACCEPT","iface":"net0","source":"192.0.2.0/24","enable":1,"comment":"proxcloud:gateway"},
			{"type":"out","action":"ACCEPT","iface":"net0","dest":"192.0.2.0/24","enable":1,"comment":"proxcloud:gateway"},
			{"type":"out","action":"DROP","iface":"net0","enable":1,"comment":"proxcloud:gateway"}]}`)
	case f.gateway && strings.HasPrefix(path, vm+"firewall/ipset"):
		reply([]any{})
	case f.gateway && path == vm+"firewall/options":
		f.calls = append(f.calls, "options 101")
		reply(nil)
	case strings.HasPrefix(path, "/cluster/resources"):
		if r.URL.Query().Get("type") == "node" {
			reply([]map[string]any{{"type": "node", "node": "n1", "status": "online"}})
			return
		}
		out := []map[string]any{}
		for id, st := range f.status {
			if st == "paused" {
				st = "running" // cluster/resources does not tell
			}
			out = append(out, map[string]any{"type": "qemu", "vmid": id, "node": "n1", "pool": f.pool[id], "status": st, "name": fmt.Sprint("vm", id)})
		}
		reply(out)
	case strings.HasSuffix(path, "/nodes/n1/tasks") && f.noTasks:
		http.Error(w, "node busy", http.StatusInternalServerError)
	case strings.HasSuffix(path, "/nodes/n1/tasks"):
		q := r.URL.Query()
		if f.lateVM == 0 || q.Get("typefilter") != map[string]string{"resume": "qmresume", "suspend": "qmpause"}[f.late] || q.Get("vmid") != strconv.Itoa(f.lateVM) {
			reply([]any{})
			return
		}
		reply([]map[string]any{{"upid": "UPID:late", "id": q.Get("vmid"), "type": q.Get("typefilter"), "starttime": 1}})
		f.late, f.lateVM = "", 0
	case strings.Contains(path, "/tasks/") && f.lateVM != 0:
		http.Error(w, "permission denied", http.StatusForbidden)
	case strings.Contains(path, "/tasks/"):
		reply(map[string]any{"status": "stopped", "exitstatus": "OK"})
	default:
		m := walkQemu.FindStringSubmatch(path)
		if m == nil {
			http.Error(w, "unknown "+path, http.StatusNotFound)
			return
		}
		id, _ := strconv.Atoi(m[1])
		verb := m[2]
		if verb == "current" {
			if f.noRead[id] {
				http.Error(w, "read failed", http.StatusInternalServerError)
				return
			}
			st := f.status[id]
			if id == f.lateVM {
				f.status[id] = map[string]string{"resume": "running", "suspend": "paused"}[f.late]
			}
			power := st
			if st == "paused" {
				power = "running"
			}
			row := map[string]any{"status": power, "qmpstatus": st, "name": fmt.Sprint("vm", id)}
			if id == 101 && f.gateway {
				row["tags"] = "proxcloud;pc-gateway"
			}
			reply(row)
			return
		}
		f.calls = append(f.calls, fmt.Sprintf("%s %d", verb, id))
		if f.refuse[fmt.Sprintf("%s %d", verb, id)] {
			http.Error(w, "VM is locked (snapshot)", http.StatusInternalServerError)
			return
		}
		switch {
		case verb == f.late:
			f.lateVM = id
		case verb == "suspend":
			f.status[id] = "paused"
		case verb == "resume":
			f.status[id] = "running"
		}
		if f.onVerb != nil {
			f.onVerb(verb, id)
		}
		reply("UPID:n1:0:0:0:qm:" + m[1] + ":root@pam:")
	}
}

func (f *walkPVE) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *walkPVE) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

func (f *walkPVE) st(id int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status[id]
}

type walkEnv struct {
	t    *testing.T
	db   *pgdoc.DB
	pve  *walkPVE
	sus  billingCloudSuspender
	bill *billing.Repo
	proj *project.Repo
	rows *cloud.Repo
}

func newWalkEnv(t *testing.T) *walkEnv {
	t.Helper()
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("walk"), tcpostgres.WithUsername("walk"),
		tcpostgres.WithPassword("walk"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, err := pgc.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(ctx) })
	enc := textcrypt.New("test-key")
	fp := &walkPVE{status: map[int]string{}, pool: map[int]string{}, refuse: map[string]bool{}, noRead: map[int]bool{}}
	srv := httptest.NewServer(fp)
	t.Cleanup(srv.Close)
	e := &walkEnv{t: t, db: db, pve: fp, bill: billing.NewRepo(db), proj: project.NewRepo(db), rows: cloud.NewRepo(db)}
	e.insert("externalService", pgdoc.M{"_id": "pv", "name": "pv", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "proxmox", "apiUrl": srv.URL, "tokenId": "t@pam!x", "region": "r1"}, "secret": enc.EncryptObject(map[string]any{"tokenSecret": "x"})})
	e.sus = billingCloudSuspender{orgs: org.NewRepo(db), projects: e.proj, cloud: e.rows, services: externalservice.NewService(externalservice.NewRepo(db), enc), log: slog.Default()}
	e.sus.allowsEnabled = project.NewService(e.proj, e.sus.orgs, e.bill, nil, nil).BillingAllowsEnabled
	e.insert("billingProfile", pgdoc.M{"_id": "bp1", "organizationId": "o1", "status": billing.StatusActive})
	e.insert("organization", pgdoc.M{"_id": "o1", "name": "o1", "billingProfileId": "bp1"})
	return e
}

func (e *walkEnv) insert(coll string, doc pgdoc.M) {
	e.t.Helper()
	if _, err := e.db.C(coll).InsertOne(context.Background(), doc); err != nil {
		e.t.Fatal(err)
	}
}

// project adds a project and its VMs, all running.
func (e *walkEnv) project(id, status string, vms ...int) {
	e.t.Helper()
	e.insert("project", pgdoc.M{"_id": id, "name": id, "organizationId": "o1", "status": status,
		"services": []any{pgdoc.M{"serviceId": "pv", "provider": "proxmox", "region": "r1"}}})
	for _, v := range vms {
		e.pve.set(func() { e.pve.status[v], e.pve.pool[v] = "running", "pc-"+id })
		e.insert("cloudResource", pgdoc.M{"_id": fmt.Sprint("r", v), "projectId": id, "serviceId": "pv", "externalId": fmt.Sprint(v), "type": cloud.TypeServer})
	}
}

func (e *walkEnv) act() *billing.ActivationService {
	a := billing.NewActivationService(e.bill, nil, slog.Default())
	a.SetClouds(e.sus)
	return a
}

func (e *walkEnv) suspend() {
	e.t.Helper()
	bp, err := e.bill.FindByID(context.Background(), "bp1")
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.act().Suspend(context.Background(), bp, billing.SourceAdmin); err != nil {
		e.t.Fatal(err)
	}
	e.pve.take()
}

func (e *walkEnv) unsuspend(ctx context.Context) {
	e.t.Helper()
	bp, err := e.bill.FindByID(context.Background(), "bp1")
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.act().Unsuspend(ctx, bp, billing.SourceAdmin); err != nil {
		e.t.Fatal(err)
	}
}

func (e *walkEnv) pass() {
	e.t.Helper()
	j := billing.NewSuspensionJob(e.bill, nil)
	j.SetCloudSuspender(e.sus)
	if _, err := j.ExecuteDunning(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *walkEnv) marked(v int) bool {
	e.t.Helper()
	r, err := e.rows.FindByServiceIDAndExternalID(context.Background(), "pv", fmt.Sprint(v))
	if err != nil || r == nil {
		e.t.Fatalf("row %d: %v %v", v, r, err)
	}
	return r.PausedBySuspension
}

func (e *walkEnv) projectStatus(id string) string {
	e.t.Helper()
	p, err := e.proj.FindByID(context.Background(), id)
	if err != nil || p == nil {
		e.t.Fatalf("project %s: %v %v", id, p, err)
	}
	return p.Status
}

func TestGatewaySuspensionWaitsForFirewall(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101)
	e.pve.set(func() { e.pve.gateway = true })
	if _, err := e.db.C("cloudResource").SetByID(t.Context(), "r101", pgdoc.M{"data": pgdoc.M{"server": pgdoc.M{"gateway": true}, "pveUUID": "gateway-uuid"}}, nil); err != nil {
		t.Fatal(err)
	}
	e.suspend()
	if !e.marked(101) || e.pve.st(101) != "paused" {
		t.Fatal("gateway not paused")
	}
	e.pve.set(func() { e.pve.refuse["firewall"] = true })
	e.unsuspend(t.Context())
	if !e.marked(101) || e.pve.st(101) != "paused" {
		t.Fatal("resumed without the firewall")
	}
	e.pve.set(func() { delete(e.pve.refuse, "firewall") })
	e.pass()
	if calls := e.pve.take(); e.marked(101) || e.pve.st(101) != "running" || !slices.Equal(calls, []string{"options 101", "resume 101"}) {
		t.Fatalf("gateway did not resume after firewall recovery: %v", calls)
	}
	e.pass()
	if calls := e.pve.take(); len(calls) != 0 {
		t.Fatalf("running gateway changed: %v", calls)
	}
}

// A VM whose resume is refused stays paused for now, and a later pass brings it back; then the pass has nothing to do.
func TestResumeFailureRecoversOnALaterPass(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101, 102)
	e.suspend()
	e.pve.set(func() { e.pve.refuse["resume 102"] = true })
	e.unsuspend(context.Background())
	if e.pve.st(101) != "running" || e.pve.st(102) != "paused" || e.marked(101) || !e.marked(102) {
		t.Fatalf("after the failed resume: 101=%s 102=%s marks %v %v", e.pve.st(101), e.pve.st(102), e.marked(101), e.marked(102))
	}
	if e.projectStatus("p1") != project.StatusEnabled {
		t.Fatalf("project %s", e.projectStatus("p1"))
	}
	e.pve.take()
	e.pass() // still refused: nothing changes, nothing is lost
	if e.pve.st(102) != "paused" || !e.marked(102) {
		t.Fatalf("refused again: %s %v", e.pve.st(102), e.marked(102))
	}
	e.pve.set(func() { delete(e.pve.refuse, "resume 102") })
	e.pve.take()
	e.pass()
	if c := e.pve.take(); !slices.Equal(c, []string{"resume 102"}) {
		t.Fatalf("the pass should resume 102 only: %v", c)
	}
	if e.pve.st(102) != "running" || e.marked(102) {
		t.Fatalf("not recovered: %s %v", e.pve.st(102), e.marked(102))
	}
	e.pass()
	if c := e.pve.take(); len(c) != 0 {
		t.Fatalf("a settled pass must only read: %v", c)
	}

	// PVE away for the whole resume.
	e.suspend()
	e.pve.set(func() { e.pve.down = true })
	e.unsuspend(context.Background())
	e.pve.set(func() { e.pve.down = false })
	if e.pve.st(101) != "paused" {
		t.Fatalf("101 %s", e.pve.st(101))
	}
	e.pass()
	if e.pve.st(101) != "running" || e.pve.st(102) != "running" {
		t.Fatalf("after PVE came back: %s %s", e.pve.st(101), e.pve.st(102))
	}
}

// One failed status read during the resume makes a paused VM look running: the mark stays, and a later pass resumes it.
func TestFailedReadDuringResumeKeepsTheMark(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101)
	e.suspend()
	e.pve.set(func() { e.pve.noRead[101] = true })
	e.unsuspend(context.Background())
	if e.pve.st(101) != "paused" || !e.marked(101) {
		t.Fatalf("after the failed read: %s mark %v", e.pve.st(101), e.marked(101))
	}
	e.pve.set(func() { delete(e.pve.noRead, 101) })
	e.pve.take()
	e.pass()
	if c := e.pve.take(); !slices.Equal(c, []string{"resume 101"}) {
		t.Fatalf("calls %v", c)
	}
	if e.pve.st(101) != "running" || e.marked(101) {
		t.Fatalf("not recovered: %s %v", e.pve.st(101), e.marked(101))
	}
}

// One failed status read during the suspend makes a hand-paused VM look running: the walk must not take it as its own. A VM
// really running waits for the next pass.
func TestFailedReadDuringSuspendMarksNothing(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101, 102)
	e.pve.set(func() {
		e.pve.status[101] = "paused"
		e.pve.noRead[101], e.pve.noRead[102] = true, true
	})
	e.suspend()
	if e.marked(101) || e.marked(102) || e.pve.st(102) != "running" {
		t.Fatalf("marks %v %v, 102 %s", e.marked(101), e.marked(102), e.pve.st(102))
	}
	e.pve.set(func() { e.pve.noRead = map[int]bool{} })
	e.pass()
	if e.marked(101) || !e.marked(102) || e.pve.st(102) != "paused" {
		t.Fatalf("after the pass: marks %v %v, 102 %s", e.marked(101), e.marked(102), e.pve.st(102))
	}
	e.unsuspend(context.Background())
	if e.pve.st(101) != "paused" || e.pve.st(102) != "running" {
		t.Fatalf("after the resume: 101 %s 102 %s", e.pve.st(101), e.pve.st(102))
	}
}

// The resume brings back what the walk paused and nothing else.
func TestResumeLeavesWhatTheWalkDidNotPause(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101, 102, 103, 104)
	e.pve.set(func() {
		e.pve.status[102] = "stopped" // stopped by the tenant before the suspension
		e.pve.status[103] = "paused"  // paused by someone else before it
	})
	e.suspend()
	if e.marked(102) || e.marked(103) || !e.marked(101) {
		t.Fatalf("marks: 101 %v 102 %v 103 %v", e.marked(101), e.marked(102), e.marked(103))
	}
	e.pve.set(func() { e.pve.status[104] = "stopped" }) // a member stops a held VM
	e.unsuspend(context.Background())
	e.pass()
	for vm, want := range map[int]string{101: "running", 102: "stopped", 103: "paused", 104: "stopped"} {
		if got := e.pve.st(vm); got != want {
			t.Errorf("vm %d: %s, want %s", vm, got, want)
		}
		if e.marked(vm) {
			t.Errorf("vm %d keeps its mark", vm)
		}
	}
	if c := e.pve.take(); !slices.Equal(c, []string{"resume 101"}) {
		t.Errorf("calls %v", c)
	}
}

// A resume fails, then a member stops the VM: the later pass must not bring it back.
func TestLaterPassLeavesWhatAMemberStopped(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101)
	e.suspend()
	e.pve.set(func() { e.pve.refuse["resume 101"] = true })
	e.unsuspend(context.Background())
	e.pve.set(func() { e.pve.status[101] = "stopped"; delete(e.pve.refuse, "resume 101") })
	e.pass()
	if e.pve.st(101) != "stopped" || e.marked(101) {
		t.Fatalf("%s mark %v", e.pve.st(101), e.marked(101))
	}
}

// A new suspension arrives during the first resume task. Its walk must see the result of that
// task, but neither the rest of this walk nor a late resume request may lift anything else.
func TestSuspensionOvertakesCloudResume(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101, 102)
	e.project("p2", project.StatusEnabled, 103)
	e.suspend()
	ctx := t.Context()
	done := make(chan error, 1)
	e.pve.set(func() {
		e.pve.onVerb = func(verb string, id int) {
			if verb != "resume" {
				return
			}
			e.pve.onVerb = nil
			// Commit the profile change while the VM is still in flight, then start its walk.
			bp := &billing.BillingProfile{ID: "bp1", Status: billing.StatusActive}
			if err := billing.NewActivationService(e.bill, nil, nil).Suspend(ctx, bp, billing.SourceAdmin); err != nil {
				done <- err
				return
			}
			go func() { done <- e.sus.SuspendBillingProfileClouds(ctx, bp.ID) }()
		}
	})
	e.unsuspend(ctx)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("suspension did not finish")
	}
	if err := e.sus.ResumeBillingProfileClouds(ctx, "bp1"); err != nil {
		t.Fatal(err)
	}
	if calls := e.pve.take(); len(calls) != 2 || !strings.HasPrefix(calls[0], "resume ") || calls[1] != "suspend "+strings.TrimPrefix(calls[0], "resume ") {
		t.Fatalf("expected only the in-flight resume and its suspension, got %v", calls)
	}
	for _, id := range []int{101, 102, 103} {
		if e.pve.st(id) != "paused" || !e.marked(id) {
			t.Errorf("vm %d: %s, marked %v", id, e.pve.st(id), e.marked(id))
		}
	}
	if e.projectStatus("p1") != project.StatusDisabled || e.projectStatus("p2") != project.StatusDisabled {
		t.Fatal("the old walk enabled a suspended project")
	}
}

// An operator's disable and enable bring the VMs back whatever the payer is, as long as it is not suspended. A later pass
// does the same for a VM whose resume failed, and an operator's disable during a resume stops it.
func TestOperatorEnableBringsTheVMsBack(t *testing.T) {
	ctx := t.Context()
	e := newWalkEnv(t)
	e.insert("billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	e.project("p1", project.StatusEnabled, 101, 102)
	set := func(status string, byOperator bool) {
		t.Helper()
		if _, err := e.db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": status, "disabledByOperator": byOperator}, nil); err != nil {
			t.Fatal(err)
		}
	}
	servers := func(pause bool) { // as the admin route does
		t.Helper()
		if err := e.sus.pauseForOperator(ctx, "p1", e.projectStatus("p1") == project.StatusEnabled, pause); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when, status string, marked bool) {
		t.Helper()
		for _, vm := range []int{101, 102} {
			if e.pve.st(vm) != status || e.marked(vm) != marked {
				t.Errorf("%s: vm %d %s, marked %v", when, vm, e.pve.st(vm), e.marked(vm))
			}
		}
	}
	disable := func() {
		t.Helper()
		servers(true)
		set(project.StatusDisabled, true)
		servers(true)
		want("disabled", "paused", true)
	}
	for _, payer := range []string{billing.StatusActive, billing.StatusNew, billing.StatusSkip, ""} {
		profile := "bp1"
		if payer == "" {
			profile = ""
		} else if _, err := e.db.C("billingProfile").SetByID(ctx, "bp1", pgdoc.M{"status": payer}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.C("organization").SetByID(ctx, "o1", pgdoc.M{"billingProfileId": profile}, nil); err != nil {
			t.Fatal(err)
		}
		disable()
		set(project.StatusEnabled, false)
		servers(false)
		want("enabled, payer "+payer, "running", false)

		disable()
		set(project.StatusEnabled, false)
		if err := e.sus.FinishResumes(ctx); err != nil {
			t.Fatal(err)
		}
		want("later pass, payer "+payer, "running", false)
	}

	// The payer is suspended: the enable brings back nothing.
	if _, err := e.db.C("billingProfile").SetByID(ctx, "bp1", pgdoc.M{"status": billing.StatusSuspended}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.C("organization").SetByID(ctx, "o1", pgdoc.M{"billingProfileId": "bp1"}, nil); err != nil {
		t.Fatal(err)
	}
	disable()
	set(project.StatusEnabled, false)
	servers(false)
	want("payer suspended", "paused", true)

	// The operator disables the project again while the first VM comes back.
	if _, err := e.db.C("billingProfile").SetByID(ctx, "bp1", pgdoc.M{"status": billing.StatusSkip}, nil); err != nil {
		t.Fatal(err)
	}
	e.pve.take()
	e.pve.set(func() {
		e.pve.onVerb = func(string, int) {
			e.pve.onVerb = nil
			_, _ = e.db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": project.StatusDisabled, "disabledByOperator": true}, nil)
		}
	})
	servers(false)
	if calls := e.pve.take(); len(calls) != 1 {
		t.Errorf("the resume went on after the operator's disable: %v", calls)
	}
}

// The portal ends right after an operator's enable, before it resumed a server. The next pass brings the servers back, and leaves
// those of a disabled project alone, and those of a project at which another walk is at work.
func TestEnabledProjectGetsItsServersBackAfterAStop(t *testing.T) {
	ctx := t.Context()
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101, 102)
	e.project("p2", project.StatusEnabled, 103)
	for _, id := range []string{"p1", "p2"} {
		if err := e.sus.pauseForOperator(ctx, id, true, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.db.C("project").SetByID(ctx, "p2", pgdoc.M{"status": project.StatusDisabled, "disabledByOperator": true}, nil); err != nil {
		t.Fatal(err)
	}
	release, ok, err := e.db.TryAdvisoryLock(ctx, billingCloudKey("p1"))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	e.sus.ResumeEnabled(ctx)
	if e.pve.st(101) != "paused" || !e.marked(101) {
		t.Errorf("a server was resumed beside a walk at work")
	}
	release()
	e.sus.ResumeEnabled(ctx)
	for _, vm := range []int{101, 102} {
		if e.pve.st(vm) != "running" || e.marked(vm) {
			t.Errorf("vm %d: %s, marked %v", vm, e.pve.st(vm), e.marked(vm))
		}
	}
	if e.pve.st(103) != "paused" || !e.marked(103) {
		t.Errorf("a server of a disabled project: %s, marked %v", e.pve.st(103), e.marked(103))
	}
}

// An operator disables the project just after a resume asked for the last time whether the VM may run, and before it asks PVE.
// The disable waits for the resume and pauses the VM again: no later pass does that for a profile that pays.
func TestOperatorDisableWaitsForTheResumeAtWork(t *testing.T) {
	ctx := t.Context()
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101)
	e.suspend()
	if _, err := e.db.C("billingProfile").SetByID(ctx, "bp1", pgdoc.M{"status": billing.StatusActive}, nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	disable := func() error { // as the admin route does
		if err := e.sus.pauseForOperator(ctx, "p1", true, true); err != nil {
			return err
		}
		if _, err := e.db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": project.StatusDisabled, "disabledByOperator": true}, nil); err != nil {
			return err
		}
		return e.sus.pauseForOperator(ctx, "p1", false, true)
	}
	walk, started := e.sus, false
	walk.allowsEnabled = func(ctx context.Context, p *project.Project) (bool, error) {
		ok, err := e.sus.allowsEnabled(ctx, p)
		if !p.IsEnabled() || started {
			return ok, err
		}
		started = true
		go func() { done <- disable() }()
		for end := time.Now().Add(20 * time.Second); len(done) == 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			var waiting int
			if err := e.db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
				return false, err
			}
			if waiting > 0 {
				break
			}
		}
		return ok, err
	}
	if err := walk.FinishResumes(ctx); err != nil {
		t.Fatal(err)
	}
	if !started {
		t.Fatal("the resume did not reach the VM")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if e.pve.st(101) != "paused" || !e.marked(101) || e.projectStatus("p1") != project.StatusDisabled {
		t.Fatalf("a VM of a disabled project: %s, marked %v, project %s", e.pve.st(101), e.marked(101), e.projectStatus("p1"))
	}

	// The project was enabled while the last pause of a disable waited: it is left alone, a pause would delete its sandboxes.
	if _, err := e.db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": project.StatusEnabled, "disabledByOperator": false}, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.sus.pauseForOperator(ctx, "p1", true, false); err != nil {
		t.Fatal(err)
	}
	if err := e.sus.pauseForOperator(ctx, "p1", false, true); err != nil {
		t.Fatal(err)
	}
	if e.pve.st(101) != "running" || e.marked(101) {
		t.Fatalf("a late pause of an enabled project: %s, marked %v", e.pve.st(101), e.marked(101))
	}
}

// The walk loses sight of its task and the task still runs. The next walk the other way waits for it: what it reads before
// the end of the task is not what the VM will be.
func TestWalkWaitsForATaskItLostSightOf(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101)
	e.suspend()
	e.pve.set(func() { e.pve.late = "resume" })
	e.unsuspend(t.Context())
	if e.pve.st(101) != "paused" || !e.marked(101) {
		t.Fatalf("the resume is still running: %s, marked %v", e.pve.st(101), e.marked(101))
	}
	e.suspend()
	if e.pve.st(101) != "paused" || !e.marked(101) {
		t.Fatalf("the VM runs under a suspended profile: %s, marked %v", e.pve.st(101), e.marked(101))
	}
	e.unsuspend(t.Context())
	e.pve.set(func() { e.pve.late = "suspend" })
	e.suspend()
	e.unsuspend(t.Context())
	if e.pve.st(101) != "running" || e.marked(101) {
		t.Fatalf("the VM stays paused on a profile that pays: %s, marked %v", e.pve.st(101), e.marked(101))
	}
}

// An operator disables the project while a resume that the portal lost sight of still runs, and PVE does not list its tasks: both
// pauses leave the VM alone, and it runs. The profile pays, so no suspension walks it again: a later pass must pause it.
func TestLaterPassPausesWhatADisableCouldNot(t *testing.T) {
	ctx := t.Context()
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101, 102)
	e.suspend()
	e.pve.set(func() { e.pve.late, e.pve.refuse["resume 102"] = "resume", true })
	e.unsuspend(ctx)
	e.pve.set(func() { e.pve.noTasks = true })
	if err := e.sus.pauseForOperator(ctx, "p1", true, true); err != nil { // as the admin route does
		t.Fatal(err)
	}
	if _, err := e.db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": project.StatusDisabled, "disabledByOperator": true}, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.sus.pauseForOperator(ctx, "p1", false, true); err != nil {
		t.Fatal(err)
	}
	if e.pve.st(101) != "running" || !e.marked(101) {
		t.Fatalf("the late resume did not land: %s, marked %v", e.pve.st(101), e.marked(101))
	}
	e.sus.deleteSandboxes = func(context.Context, *project.Project) (int, error) {
		t.Error("the later pass deletes sandboxes again")
		return 0, nil
	}
	e.pve.take()
	e.pass() // still no task list
	if c := e.pve.take(); len(c) != 0 {
		t.Fatalf("acted without knowing the tasks: %v", c)
	}
	e.pve.set(func() { e.pve.noTasks = false })
	e.pass()
	e.pass()
	if c := e.pve.take(); !slices.Equal(c, []string{"suspend 101"}) {
		t.Fatalf("the passes should pause 101 once and resume nothing: %v", c)
	}
	for _, vm := range []int{101, 102} {
		if e.pve.st(vm) != "paused" || !e.marked(vm) {
			t.Errorf("vm %d of a disabled project: %s, marked %v", vm, e.pve.st(vm), e.marked(vm))
		}
	}
	if e.projectStatus("p1") != project.StatusDisabled {
		t.Fatal("the pass enabled a project that an operator disabled")
	}
}

// The walk lists its projects first and reaches the last one minutes later. By then another profile can pay for it, or its
// own is ACTIVE again: its sandboxes must live, a resume brings none back. And nobody can move the project at work.
func TestStaleSuspensionLeavesAProjectThatIsPaidFor(t *testing.T) {
	for _, change := range []string{"moved", "resumed"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			e := newWalkEnv(t)
			e.insert("billingProfile", pgdoc.M{"_id": "bp2", "organizationId": "o2", "status": billing.StatusActive})
			e.insert("organization", pgdoc.M{"_id": "o2", "name": "o2", "billingProfileId": "bp2"})
			e.project("p1", project.StatusEnabled, 101)
			e.project("p2", project.StatusEnabled, 102)
			other := map[string]string{"p1": "p2", "p2": "p1"}
			var ended []string
			e.sus.deleteSandboxes = func(_ context.Context, p *project.Project) (int, error) {
				ended = append(ended, p.ID)
				if len(ended) > 1 {
					return 0, nil
				}
				if err := project.WithBillingMove(ctx, e.db, p.ID, func(context.Context) error { return nil }); err == nil {
					t.Error("the project could move while its walk runs")
				}
				var err error
				if change == "moved" {
					err = project.WithBillingMove(ctx, e.db, other[p.ID], func(ctx context.Context) error {
						_, err := e.db.C("project").SetByID(ctx, other[p.ID], pgdoc.M{"organizationId": "o2"}, nil)
						return err
					})
				} else {
					_, err = e.db.C("billingProfile").SetByID(ctx, "bp1", pgdoc.M{"status": billing.StatusActive}, nil)
				}
				return 0, err
			}
			e.suspend()
			if len(ended) != 1 {
				t.Fatalf("sandboxes deleted in %v, want the first project only", ended)
			}
			vm := map[string]int{"p1": 101, "p2": 102}[other[ended[0]]]
			if e.projectStatus(other[ended[0]]) != project.StatusEnabled || e.pve.st(vm) != "running" || e.marked(vm) {
				t.Fatalf("%s: %s, vm %s", other[ended[0]], e.projectStatus(other[ended[0]]), e.pve.st(vm))
			}
		})
	}
}

// The request going away mid-walk stops nothing.
func TestResumeOutlivesTheRequest(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101)
	e.project("p2", project.StatusEnabled, 102)
	e.suspend()
	rctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.pve.set(func() { e.pve.onVerb = func(string, int) { cancel() } })
	e.unsuspend(rctx)
	e.pve.set(func() { e.pve.onVerb = nil })
	if e.pve.st(101) != "running" || e.pve.st(102) != "running" || e.projectStatus("p1") != project.StatusEnabled || e.projectStatus("p2") != project.StatusEnabled {
		t.Fatalf("walk stopped: %s %s %s %s", e.pve.st(101), e.pve.st(102), e.projectStatus("p1"), e.projectStatus("p2"))
	}
}

// What a resume that died leaves: a project still DISABLED with a marked VM, on a profile that pays. The pass lifts it. Held ones stay.
func TestPassFinishesAResumeThatDied(t *testing.T) {
	e := newWalkEnv(t)
	e.sus.allowsEnabled = func(ctx context.Context, p *project.Project) (bool, error) {
		return e.bill.IsActive(ctx, "bp1")
	}
	e.project("died", project.StatusEnabled, 101)
	e.project("pinned", project.StatusEnabled, 102)
	e.suspend()
	if _, err := e.db.C("project").SetByID(context.Background(), "pinned", pgdoc.M{"disabledByOperator": true}, nil); err != nil {
		t.Fatal(err)
	}
	e.pass() // profile still SUSPENDED: nothing comes back
	if e.pve.st(101) != "paused" || e.projectStatus("died") != project.StatusDisabled {
		t.Fatalf("a held project came back: %s %s", e.pve.st(101), e.projectStatus("died"))
	}
	if _, err := e.db.C("billingProfile").SetByID(context.Background(), "bp1", pgdoc.M{"status": billing.StatusActive}, nil); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if e.pve.st(101) != "running" || e.projectStatus("died") != project.StatusEnabled || e.marked(101) {
		t.Fatalf("not finished: %s %s %v", e.pve.st(101), e.projectStatus("died"), e.marked(101))
	}
	if e.pve.st(102) != "paused" || e.projectStatus("pinned") != project.StatusDisabled {
		t.Fatalf("what an operator disabled came back: %s %s", e.pve.st(102), e.projectStatus("pinned"))
	}
}

// A resume that died before it reached a project with no server leaves no marked VM. The pass still finds the project by the
// payer that it stopped under. What an operator disabled, what never was up and what another payer stopped stay down.
func TestPassFinishesAResumeOfAProjectWithoutServers(t *testing.T) {
	e := newWalkEnv(t)
	ctx := context.Background()
	for _, id := range []string{"died", "pinned", "moved"} {
		e.project(id, project.StatusEnabled)
	}
	e.project("new", project.StatusDisabled)
	if err := project.EnsureStopPayer(ctx, e.db); err != nil {
		t.Fatal(err)
	}
	e.suspend()
	for id, set := range map[string]pgdoc.M{"pinned": {"disabledByOperator": true}, "moved": {"billingStoppedPayer": "bp2"}} {
		if _, err := e.db.C("project").SetByID(ctx, id, set, nil); err != nil {
			t.Fatal(err)
		}
	}
	e.pass()
	if e.projectStatus("died") != project.StatusDisabled {
		t.Fatal("the pass enabled a project of a suspended profile")
	}
	if _, err := e.db.C("billingProfile").SetByID(ctx, "bp1", pgdoc.M{"status": billing.StatusActive}, nil); err != nil {
		t.Fatal(err)
	}
	e.pass()
	for id, want := range map[string]string{"died": project.StatusEnabled, "pinned": project.StatusDisabled, "moved": project.StatusDisabled, "new": project.StatusDisabled} {
		if got := e.projectStatus(id); got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
}

// The project moves to another payer after the pass read who pays and before its walk has the project: what a resume of the
// first payer left is not the second one's to enable.
func TestPassLeavesAProjectThatMovedMeanwhile(t *testing.T) {
	ctx := t.Context()
	e := newWalkEnv(t)
	e.insert("billingProfile", pgdoc.M{"_id": "bp2", "organizationId": "o1", "status": billing.StatusActive})
	e.project("p1", project.StatusEnabled)
	if err := project.EnsureStopPayer(ctx, e.db); err != nil {
		t.Fatal(err)
	}
	e.suspend()
	if _, err := e.db.C("billingProfile").SetByID(ctx, "bp1", pgdoc.M{"status": billing.StatusActive}, nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	err := project.WithBillingMove(ctx, e.db, "p1", func(move context.Context) error {
		go func() { done <- e.sus.FinishResumes(ctx) }()
		for walks := 0; walks == 0; time.Sleep(10 * time.Millisecond) { // the walk has its own lock: the payer was read
			if err := e.db.Pool.QueryRow(ctx, `SELECT count(*) - 1 FROM pg_locks WHERE locktype = 'advisory' AND granted`).Scan(&walks); err != nil {
				return err
			}
		}
		_, err := e.db.C("project").SetByID(move, "p1", pgdoc.M{"billingProfileId": "bp2"}, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := e.projectStatus("p1"); got != project.StatusDisabled {
		t.Fatalf("the project is %s under the payer it moved to, want %s", got, project.StatusDisabled)
	}
}

// A sync rewrites the row from what PVE says, and must not take the mark with it.
func TestSyncKeepsTheMark(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101)
	e.suspend()
	ctx := context.Background()
	r, err := e.rows.FindByServiceIDAndExternalID(ctx, "pv", "101")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	r.UpdatedAt = &now
	r.Data = map[string]any{"name": "after-sync"}
	if got, err := e.rows.Update(ctx, r); err != nil || got == nil {
		t.Fatalf("%v %v", got, err)
	}
	if !e.marked(101) {
		t.Fatal("the sync took the mark")
	}
}

// D9: a suspension deletes the project's running sandboxes once the project is DISABLED, so nothing can start a new one
// while it runs; a resume brings none back.
func TestSuspendDeletesSandboxesOfADisabledProject(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101)
	var seen []string
	e.sus.deleteSandboxes = func(ctx context.Context, p *project.Project) (int, error) {
		seen = append(seen, p.ID+":"+e.projectStatus(p.ID))
		return 1, nil
	}
	e.suspend()
	if !slices.Equal(seen, []string{"p1:" + project.StatusDisabled}) {
		t.Fatalf("sandbox delete on suspend: %v", seen)
	}
	e.unsuspend(context.Background())
	if len(seen) != 1 {
		t.Fatalf("a resume must not touch sandboxes: %v", seen)
	}
}

// walkKube is a management cluster with one cluster of p1 that autoscales. Its Application's writes are recorded among
// the calls of the PVE, so the order of the two shows.
type walkKube struct {
	kamaji.K8sAPI
	pve    *walkPVE
	app    map[string]any
	away   bool // it answers no list
	refuse bool // it refuses one change
}

func (k *walkKube) GetApplication(context.Context, string, string) (map[string]any, error) {
	return k.copy(), nil
}
func (k *walkKube) ListApplications(context.Context, string, string) ([]map[string]any, error) {
	if k.away {
		return nil, fmt.Errorf("the management cluster is away")
	}
	return []map[string]any{k.copy()}, nil
}
func (k *walkKube) ApplyApplication(_ context.Context, app map[string]any) error {
	k.pve.set(func() { k.pve.calls = append(k.pve.calls, "apply application") })
	if k.refuse {
		k.refuse = false
		return fmt.Errorf("the management cluster is away")
	}
	k.app = app
	k.app = k.copy()
	k.app["status"] = map[string]any{"sync": map[string]any{"status": "Synced", "comparedTo": map[string]any{"source": k.copy()["spec"].(map[string]any)["source"]}}}
	return nil
}
func (k *walkKube) copy() map[string]any {
	var out map[string]any
	b, _ := json.Marshal(k.app)
	_ = json.Unmarshal(b, &out)
	return out
}
func (k *walkKube) paused() any {
	return k.copy()["spec"].(map[string]any)["source"].(map[string]any)["helm"].(map[string]any)["valuesObject"].(map[string]any)["autoscaler"].(map[string]any)["paused"]
}

// A suspension stops the project's autoscalers before it pauses the first VM: they would add billed machines for the
// pods of the paused ones. One that cannot be stopped does not keep the VMs running, and the next pass tries it again.
// A resume leaves it to kamaji's sync, which looks at the machines first.
func TestSuspensionStopsTheAutoscalersFirst(t *testing.T) {
	e := newWalkEnv(t)
	e.insert("externalService", pgdoc.M{"_id": "k8s", "name": "k8s", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "kamaji", "region": "r1"}})
	e.project("p1", project.StatusEnabled, 101)
	if _, err := e.db.C("project").SetByID(context.Background(), "p1", pgdoc.M{"services": []any{
		pgdoc.M{"serviceId": "pv", "provider": "proxmox", "region": "r1"}, pgdoc.M{"serviceId": "k8s", "provider": "kamaji", "region": "r1"}}}, nil); err != nil {
		t.Fatal(err)
	}
	kube := &walkKube{pve: e.pve, app: map[string]any{
		"metadata": map[string]any{"name": "pc-c-1", "labels": map[string]any{kamaji.LabelManagedBy: kamaji.ManagedByValue, kamaji.LabelService: "k8s", kamaji.LabelProject: "p1"}},
		"spec": map[string]any{"source": map[string]any{"targetRevision": kamaji.AutoscaleChartVersion, "helm": map[string]any{"valuesObject": map[string]any{
			"autoscaler": map[string]any{"enabled": true},
			"nodeGroups": []any{map[string]any{"name": "workers", "autoscale": true, "machineCount": 1, "machineCountMin": 1, "machineCountMax": 3}}}}}},
	}}
	e.sus.kamajiFor = func(es *externalservice.ExternalService) (*kamaji.Service, error) {
		return kamaji.NewWithAPI(kube, kamaji.Config{}, es.ID), nil
	}
	walk := func(pause bool) []string {
		t.Helper()
		p, err := e.proj.FindByID(context.Background(), "p1")
		if err != nil || p == nil {
			t.Fatal(p, err)
		}
		e.pve.take()
		e.sus.pauseProjectServers(context.Background(), p, pause)
		return e.pve.take()
	}
	if c := walk(true); !slices.Equal(c, []string{"apply application", "suspend 101"}) || kube.paused() != true {
		t.Fatalf("suspend: %v, paused %v", c, kube.paused())
	}
	if c := walk(false); !slices.Equal(c, []string{"resume 101"}) || kube.paused() != true {
		t.Fatalf("resume: %v, paused %v", c, kube.paused())
	}
	// The management cluster does not answer: the VM is paused all the same. The next pass changes the cluster alone, and
	// tries again what is refused once.
	kube.app["spec"].(map[string]any)["source"].(map[string]any)["helm"].(map[string]any)["valuesObject"].(map[string]any)["autoscaler"] = map[string]any{"enabled": true}
	kube.away, kube.refuse = true, true
	if c := walk(true); !slices.Equal(c, []string{"suspend 101"}) || e.pve.st(101) != "paused" {
		t.Fatalf("suspend without the management cluster: %v, 101 %s", c, e.pve.st(101))
	}
	kube.away = false
	if c := walk(true); !slices.Equal(c, []string{"apply application", "apply application"}) || kube.paused() != true {
		t.Fatalf("the next pass: %v, paused %v", c, kube.paused())
	}
}

// So does the step of an app. An error of the wait does not keep the servers running.
func TestSuspensionWaitsForApps(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101, 102)
	e.pve.set(func() { e.pve.status[102] = "stopped" })
	waited := []string{}
	e.sus.waitForApps = func(_ context.Context, p *project.Project) error {
		waited = append(waited, p.Status+" "+e.pve.st(101))
		e.pve.set(func() { e.pve.status[102] = "running" }) // the step ends with the start it had asked for
		return errors.New("app a stayed locked")
	}
	e.suspend()
	if !slices.Equal(waited, []string{"DISABLED running"}) || e.pve.st(101) != "paused" || e.pve.st(102) != "paused" {
		t.Fatalf("waited %v, 101 %s, 102 %s", waited, e.pve.st(101), e.pve.st(102))
	}
}

// A load balancer change that began before the suspension may be starting a stopped VM. The walk waits for it once the project
// is stored as disabled, and lists the VMs after it: the VM that came up is paused too. The first walk of an operator's
// disable, with the project still enabled, waits for nothing: there is no end to wait for.
func TestSuspensionWaitsForLoadBalancerChanges(t *testing.T) {
	e := newWalkEnv(t)
	e.project("p1", project.StatusEnabled, 101, 102)
	e.pve.set(func() { e.pve.status[102] = "stopped" })
	waited := []string{}
	e.sus.waitForLoadBalancers = func(_ context.Context, p *project.Project) error {
		waited = append(waited, p.Status+" "+e.projectStatus(p.ID)+" "+e.pve.st(101))
		e.pve.set(func() { e.pve.status[102] = "running" }) // the change ends with the start it had asked for
		return nil
	}
	p, err := e.proj.FindByID(context.Background(), "p1")
	if err != nil || p == nil {
		t.Fatal(p, err)
	}
	e.sus.pauseProjectServers(context.Background(), p, true)
	if len(waited) != 0 || e.pve.st(101) != "paused" || e.pve.st(102) != "stopped" {
		t.Fatalf("an enabled project: waited %v, 101 %s, 102 %s", waited, e.pve.st(101), e.pve.st(102))
	}
	e.sus.pauseProjectServers(context.Background(), p, false)
	e.suspend()
	if !slices.Equal(waited, []string{"DISABLED DISABLED running"}) || e.pve.st(101) != "paused" || e.pve.st(102) != "paused" || !e.marked(102) {
		t.Fatalf("waited %v, 101 %s, 102 %s marked %v", waited, e.pve.st(101), e.pve.st(102), e.marked(102))
	}
	e.unsuspend(context.Background())
	if len(waited) != 1 || e.pve.st(102) != "running" {
		t.Fatalf("a resume: waited %v, 102 %s", waited, e.pve.st(102))
	}
}
