package pve

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// memClones is a CutCloneStore of one project.
type memClones struct {
	clones []CutClone
	err    error
}

func (m *memClones) Of(_ context.Context, project string) ([]CutClone, error) {
	if project != "p1" && project != "" {
		return nil, m.err
	}
	return slices.DeleteFunc(slices.Clone(m.clones), func(c CutClone) bool { return c.Pending && project == "" }), m.err
}

func (m *memClones) Drop(_ context.Context, c CutClone) error {
	m.clones = slices.DeleteFunc(m.clones, func(k CutClone) bool { return k == c })
	return nil
}

// cutoffSite is a cluster where project p1 has a server with the group gwebwebw and a clone of it was cut off: VM 119 has
// the group too and is in no pool, as Proxmox puts a clone into its pool at the end. So the token does not see it.
func cutoffSite(t *testing.T) (f *sandboxFake, s *Service, server, clone *fakeVM, kept *memClones) {
	pause := looksPause
	looksPause = time.Millisecond
	t.Cleanup(func() { looksPause = pause })
	f, s = newSandboxFake(t)
	f.groups["gwebwebw"], f.grpNote["gwebwebw"] = []FirewallRule{}, "st:p1:web"
	f.groups["gdbdbdbd"], f.grpNote["gdbdbdbd"] = []FirewallRule{}, "st:p2:db"
	server = f.addVM(201, "web", "pc-p1")
	server.rules = []FirewallRule{ownRule}
	clone = f.addVM(119, imageJobPrefix+"1", "")
	clone.rules, clone.hidden = []FirewallRule{groupRef("gwebwebw"), ownRule}, true
	kept = &memClones{clones: []CutClone{{VMID: 119, Node: "pve1", Name: imageJobPrefix + "1"}}}
	s.CutClones = kept
	return f, s, server, clone, kept
}

// groupDeletes are the ways in which a project's group goes.
var groupDeletes = map[string]func(t *testing.T, s *Service) error{
	"customer": func(t *testing.T, s *Service) error { return s.DeleteSecurityGroup(t.Context(), "p1", "gwebwebw") },
	"teardown": func(t *testing.T, s *Service) error { return s.DeleteProjectSecurityGroups(t.Context(), "p1") },
}

// refusedDelete wants del refused with want in the answer, the group still there and nothing written.
func refusedDelete(t *testing.T, f *sandboxFake, del func() error, want string) {
	t.Helper()
	f.writes = nil
	err := del()
	var ce *ConflictError
	if _, there := f.groups["gwebwebw"]; !there || len(f.writes) != 0 || want != "" && (!errors.As(err, &ce) || !strings.Contains(ce.Msg, want)) || err == nil {
		t.Fatalf("group there %v, wrote %v, %v; want a refusal with %q", there, f.writes, err, want)
	}
}

// The token sees nothing of a clone that was cut off, so the recorded number holds the groups of its project until
// Proxmox says that the number is free or another VM has it.
func TestACutOffCloneHoldsTheGroupsOfItsProject(t *testing.T) {
	for name, del := range groupDeletes {
		t.Run(name, func(t *testing.T) {
			f, s, _, _, kept := cutoffSite(t)
			run := func() error { return del(t, s) }
			refusedDelete(t, f, run, "unfinished VM 119")
			if err := s.DeleteSecurityGroup(t.Context(), "p2", "gdbdbdbd"); err != nil { // another project's
				t.Fatal(err)
			}
			if text, err := s.UnfinishedClones(t.Context()); err != nil || !strings.Contains(text, "on node pve1: qm unlock 119, then qm destroy 119") {
				t.Fatalf("the operator reads %q, %v", text, err)
			}

			delete(f.vms, 119) // root removed it
			if err := run(); err != nil || f.groups["gwebwebw"] != nil || len(kept.clones) != 0 {
				t.Fatalf("%v, group %v, records %+v", err, f.groups["gwebwebw"], kept.clones)
			}

			// The number went to another server meanwhile.
			f, s, _, _, kept = cutoffSite(t)
			f.addVM(119, "other", "pc-p2")
			if err := run(); err != nil || f.groups["gwebwebw"] != nil || len(kept.clones) != 0 {
				t.Fatalf("%v, group %v, records %+v", err, f.groups["gwebwebw"], kept.clones)
			}

			// The job that made the clone has not ended yet: its journal holds too, and is not the operator's yet.
			f, s, _, _, kept = cutoffSite(t)
			kept.clones[0].Pending = true
			refusedDelete(t, f, run, "is being copied")
			if text, err := s.UnfinishedClones(t.Context()); err != nil || text != "" {
				t.Fatalf("the operator reads %q, %v", text, err)
			}

			kept.err = errors.New("no database")
			refusedDelete(t, f, run, "")
		})
	}
}

// The sync names the unfinished VMs and forgets those that are gone, also when nobody deletes a group.
func TestUnfinishedClonesForgetsWhatIsGone(t *testing.T) {
	f, s, _, _, kept := cutoffSite(t)
	delete(f.vms, 119)
	if text, err := s.UnfinishedClones(t.Context()); err != nil || text != "" || len(kept.clones) != 0 {
		t.Fatalf("%q, %v, records %+v", text, err, kept.clones)
	}
}

// No group is deleted while any VM of the cluster that the token sees names it, whatever its pool: the node of that VM
// would stop applying firewall changes for all its servers.
func TestNoGroupIsDeletedWhileAnyVMNamesIt(t *testing.T) {
	for name, del := range groupDeletes {
		t.Run(name, func(t *testing.T) {
			site := func() (*sandboxFake, *Service, *fakeVM) {
				f, s, _, other, kept := cutoffSite(t)
				kept.clones, other.hidden, other.name = nil, false, "secret-name"
				return f, s, other
			}
			// A VM that is not the project's is never changed: its number is in the refusal, not its name.
			for _, pool := range []string{"", "operators", "pc-p2"} {
				f, s, other := site()
				other.pool = pool
				refusedDelete(t, f, func() error { return del(t, s) }, "VM 119")
				if err := del(t, s); strings.Contains(err.Error(), "secret-name") {
					t.Errorf("the refusal names a VM of somebody else: %v", err)
				}
			}

			// One that cannot be read may name it.
			f, s, other := site()
			other.pool, other.rules = "pc-p2", nil
			f.fail = func(method, path string) bool {
				return method == http.MethodGet && path == "/nodes/pve1/qemu/119/firewall/rules"
			}
			refusedDelete(t, f, func() error { return del(t, s) }, "")

			// The token does not see a clone that runs, and the clone has the groups its source had.
			f, s, other = site()
			other.rules = nil
			f.copying = []int{201}
			refusedDelete(t, f, func() error { return del(t, s) }, "is being copied")
			f.copying = []int{119} // not of this project
			if err := del(t, s); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A clone of the server starts and is cut off after the teardown has read who names the group, right before it takes the
// group off the server: the second look finds it.
func TestTeardownFindsACloneThatStartedMeanwhile(t *testing.T) {
	f, s, server, _, kept := cutoffSite(t)
	record := kept.clones
	kept.clones, server.rules = nil, []FirewallRule{groupRef("gwebwebw"), ownRule}
	f.before = func(method, path string) {
		if method == http.MethodDelete && strings.HasPrefix(path, "/nodes/pve1/qemu/201/firewall/rules/") {
			kept.clones = record
		}
	}
	err := s.DeleteProjectSecurityGroups(t.Context(), "p1")
	if _, there := f.groups["gwebwebw"]; !there || err == nil || !strings.Contains(err.Error(), "unfinished VM 119") {
		t.Fatalf("%v, group there %v", err, there)
	}
}

// The sync takes the groups of the product off images, so that a clone of one has none to keep, and leaves what somebody
// else made.
func TestCheckFirewallTakesGroupsOffImages(t *testing.T) {
	f, s, _, _, _ := cutoffSite(t)
	f.groups["gateway1"], f.grpNote["gateway1"] = []FirewallRule{}, "the operator's"
	image := f.addVM(202, "golden", "pc-p2")
	image.template, image.rules = true, []FirewallRule{groupRef("gdbdbdbd"), groupRef("gateway1"), ownRule}
	running := f.addVM(203, "db", "pc-p2")
	running.rules = []FirewallRule{groupRef("gdbdbdbd")}
	if reason, _, err := s.CheckFirewall(t.Context()); err != nil || reason != "" {
		t.Fatalf("%q, %v", reason, err)
	}
	if !slices.Equal(image.rules, []FirewallRule{groupRef("gateway1"), ownRule}) || !slices.Equal(running.rules, []FirewallRule{groupRef("gdbdbdbd")}) {
		t.Fatalf("image %+v, server %+v", image.rules, running.rules)
	}
}

// A node whose firewall service fails again and again is named to the operator, whatever the cause. One failure is not
// enough, and a log the token may not read says nothing.
func TestCheckFirewallReadsTheNodesLog(t *testing.T) {
	const bad = "Jan 01 06:59:10 pve1 proxmox-firewall[812]: error updating firewall rules: cannot execute nftables commands"
	for _, c := range []struct {
		log   []string
		stuck bool
	}{{nil, false}, {[]string{}, false}, {[]string{bad, "other"}, false}, {[]string{bad, bad, bad, bad}, true}} {
		f, s := newSandboxFake(t)
		f.fwLog = c.log
		reason, _, err := s.CheckFirewall(t.Context())
		if err != nil || strings.Contains(reason, "the firewall service of node pve1 cannot apply its rules") != c.stuck || !c.stuck && reason != "" {
			t.Errorf("log %q: %q, %v", c.log, reason, err)
		}
	}
}

// A node found stuck is reported although another node's log could not be read.
func TestAStuckNodeIsReportedBesideOneThatDoesNotAnswer(t *testing.T) {
	const bad = "proxmox-firewall[812]: error updating firewall rules: cannot execute nftables commands"
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/nodes": func(w http.ResponseWriter, _ *http.Request) {
			reply(w, []map[string]any{{"node": "pve1", "status": "online"}, {"node": "pve2", "status": "online"}})
		},
		"GET /api2/json/cluster/firewall/options":    func(w http.ResponseWriter, _ *http.Request) { reply(w, map[string]any{"enable": 1}) },
		"GET /api2/json/nodes/pve1/firewall/options": func(w http.ResponseWriter, _ *http.Request) { reply(w, map[string]any{"nftables": 1}) },
		"GET /api2/json/nodes/pve2/firewall/options": func(w http.ResponseWriter, _ *http.Request) { reply(w, map[string]any{"nftables": 1}) },
		"GET /api2/json/cluster/firewall/groups":     func(w http.ResponseWriter, _ *http.Request) { reply(w, []any{}) },
		"GET /api2/json/cluster/firewall/ipset":      func(w http.ResponseWriter, _ *http.Request) { reply(w, []any{}) },
		"GET /api2/json/cluster/resources":           func(w http.ResponseWriter, _ *http.Request) { reply(w, []any{}) },
		"GET /api2/json/nodes/pve1/time":             func(w http.ResponseWriter, _ *http.Request) { reply(w, map[string]any{"localtime": 1798786800}) },
		"GET /api2/json/nodes/pve2/time":             func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"GET /api2/json/nodes/pve1/syslog": func(w http.ResponseWriter, _ *http.Request) {
			reply(w, []map[string]any{{"t": bad}, {"t": bad}, {"t": bad}})
		},
	})
	if reason, _, err := (&Service{C: c, PoolPrefix: "pc-"}).CheckFirewall(t.Context()); err != nil || !strings.Contains(reason, "node pve1 cannot apply its rules") {
		t.Fatalf("%q, %v", reason, err)
	}
}

// A node that goes down during the donor's clone leaves a VM with the lock of a clone. Proxmox runs no task on it any more
// and destroys a locked VM for root alone: the rebuild ends with the old disk, and the operator gets the number.
func TestRebuildEndsWhenItsCloneWasCutOff(t *testing.T) {
	for name, c := range map[string]struct {
		left           VMConfig
		hidden         bool // in no pool
		lostLog, reply bool // the node has no log of the task; the clone's answer was lost as well
	}{
		"hidden":              {hidden: true, left: VMConfig{"lock": "clone"}},
		"hidden, log lost":    {hidden: true, lostLog: true, left: VMConfig{"lock": "clone"}},
		"hidden, reply lost":  {hidden: true, reply: true, left: VMConfig{"lock": "clone"}},
		"locked":              {left: VMConfig{"lock": "clone", "name": rebuildJobDonor("nonce")}},
		"locked, log lost":    {lostLog: true, left: VMConfig{"lock": "clone", "name": rebuildJobDonor("nonce")}},
		"before its name":     {left: VMConfig{"lock": "clone"}},
		"locked, reply lost ": {reply: true, left: VMConfig{"lock": "clone", "name": rebuildJobDonor("nonce")}},
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			f := newRebuildSite(t)
			f.exits["clone 200"] = "unexpected status"
			cut := func() {
				f.donorID, f.donorNode, f.donor = 200, "pve1", c.left
				f.hidden, f.lostLog = c.hidden, c.lostLog
			}
			f.served = func(change string) bool {
				if change == "clone 200" {
					cut()
					return c.reply
				}
				return false
			}
			s := f.service()
			st, err := runRebuild(t.Context(), s, f.request())
			for range 9 { // the run that lost the answer ended with it
				if st.Step != "done" {
					_ = s.ResumeRebuild(t.Context(), f.request(), &st, func(context.Context) error { return nil })
				}
			}
			if st.Step != "done" || err == nil || !st.CutOff || st.DonorID != 200 || st.Fault != "Could not copy the image; the original boot disk was kept" {
				t.Fatalf("%+v, %v", st, err)
			}
			if out := logged.String(); strings.Count(out, "pve_clone_left") != 1 || !strings.Contains(out, "vmid=200") {
				t.Errorf("the log says:\n%s", out)
			}
			if f.donor == nil || !slices.Equal(f.did, []string{"clone 200"}) {
				t.Errorf("did %v, the left VM %v", f.did, f.donor)
			}
			f.donor = nil
			f.settled(true)
		})
	}
}

// While Proxmox still clones the image, the locked VM is the clone at work.
func TestRebuildWaitsForACloneThatRuns(t *testing.T) {
	f := newRebuildSite(t)
	f.cloning, f.donorID, f.donorNode, f.donor = true, 200, "pve1", VMConfig{"lock": "clone", "name": rebuildJobDonor("nonce")}
	st := RebuildState{VMID: 101, DonorID: 200, Node: "pve1", DonorName: rebuildJobDonor("nonce"), Step: "donor-cleanup", Fault: "x"}
	save := func(context.Context) error { return nil }
	s := f.service()
	if err := s.ResumeRebuild(t.Context(), f.request(), &st, save); !errors.Is(err, ErrRebuildUnsettled) || st.Step != "donor-cleanup" {
		t.Fatalf("%v, %+v", err, st)
	}
	f.cloning = false // a rebuild of an installation that waits since a crash ends now
	if err := s.ResumeRebuild(t.Context(), f.request(), &st, save); err != nil || st.Step != "done" {
		t.Fatalf("%v, %+v", err, st)
	}
}

// The same crash under an image's clone ends the image, with the number for the operator and nothing touched.
func TestImageEndsWhenItsCloneWasCutOff(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		logged := captureLog(t)
		f := newLeftSite()
		s, st := f.imageJob(t)
		err := s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error {
			if st.Step == "clone" && st.Task != "" {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.exits[string(st.Task)] = "unexpected status"
				f.configs[118]["lock"] = "clone"
				if hidden {
					f.vms[118] = "someone's"
				}
			}
			return nil
		})
		if !errors.Is(err, ErrImageCloneFailed) || !st.CutOff || st.VMID != 118 || len(f.writes)+len(f.deletes) != 0 || len(f.clones) != 1 {
			t.Errorf("hidden %v: %v, wrote %v, destroyed %v, cloned %v", hidden, err, f.writes, f.deletes, f.clones)
		}
		if out := logged.String(); !strings.Contains(out, "pve_clone_left") || !strings.Contains(out, "vmid=118") {
			t.Errorf("hidden %v: the log says:\n%s", hidden, out)
		}
	}
}

// A clone whose task ended well is whole: while the token cannot read it, nothing ends and nothing is recorded.
func TestAWholeCloneThatCannotBeReadIsWaitedFor(t *testing.T) {
	logged := captureLog(t)
	f := newLeftSite()
	s, st := f.imageJob(t)
	err := s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error {
		if st.Step == "clone" && st.Task != "" {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.vms[118] = "someone's"
		}
		return nil
	})
	if err == nil || errors.Is(err, ErrImageCloneFailed) || st.CutOff {
		t.Errorf("image: %v, %+v", err, st)
	}

	r := newRebuildSite(t)
	r.served = func(change string) bool {
		r.hidden = r.hidden || change == "clone 200"
		return false
	}
	rs := r.service()
	vm, err := rs.ResolveVM(t.Context(), r.request().ProjectID, r.request().ServerID)
	if err != nil {
		t.Fatal(err)
	}
	rst, err := rs.PlanRebuild(t.Context(), r.request(), vm, "nonce")
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		err = rs.ResumeRebuild(t.Context(), r.request(), &rst, func(context.Context) error { return nil })
	}
	if !errors.Is(err, ErrRebuildUnsettled) || rst.Step != "clone" || rst.DonorID != 200 || rst.CutOff {
		t.Errorf("rebuild: %v, %+v", err, rst)
	}
	if strings.Contains(logged.String(), "pve_clone_left") {
		t.Errorf("the log says:\n%s", logged)
	}
}

// An image has no group of the server it was made from.
func TestAnImageKeepsNoGroup(t *testing.T) {
	f := newLeftSite()
	f.rules = []FirewallRule{groupRef("gwebwebw"), ownRule}
	s, st := f.imageJob(t)
	if err := s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error { return nil }); err != nil || !slices.Equal(f.rules, []FirewallRule{ownRule}) {
		t.Fatalf("%v, rules %+v", err, f.rules)
	}
}

// The clone of a new server that was cut off is named to the operator too.
func TestACreateNamesItsCutOffClone(t *testing.T) {
	logged := captureLog(t)
	f := newLeftSite()
	f.vms[118], f.exits["UPID:pve1:1:2:3:qmclone:9000:u:"] = "someone's", "unexpected status"
	cause := errors.New("clone failed")
	s := &Service{C: f.client(t), PoolPrefix: "tp-"}
	if err := s.undoClone(t.Context(), 118, "UPID:pve1:1:2:3:qmclone:9000:u:", "pc-build-1", cause); !errors.Is(err, cause) || len(f.deletes) != 0 {
		t.Fatalf("%v, destroyed %v", err, f.deletes)
	}
	if out := logged.String(); !strings.Contains(out, "pve_clone_left") || !strings.Contains(out, "vmid=118") {
		t.Errorf("the log says:\n%s", out)
	}
}
