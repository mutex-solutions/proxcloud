package pve

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// cutoffSite is a cluster where project p1 has a server with the group gwebwebw and a clone of it was cut off: VM 119 has
// the group too and is in no pool, as Proxmox puts a clone into its pool at the end.
func cutoffSite(t *testing.T) (f *sandboxFake, s *Service, server, clone *fakeVM) {
	f, s = newSandboxFake(t)
	f.groups["gwebwebw"], f.grpNote["gwebwebw"] = []FirewallRule{}, "st:p1:web"
	f.groups["gdbdbdbd"], f.grpNote["gdbdbdbd"] = []FirewallRule{}, "st:p2:db"
	server = f.addVM(201, "web", "pc-p1")
	server.rules = []FirewallRule{groupRef("gwebwebw"), ownRule}
	clone = f.addVM(119, rebuildJobDonor("34258e34"), "")
	clone.rules = []FirewallRule{groupRef("gwebwebw"), ownRule}
	return f, s, server, clone
}

// No group is deleted while any VM of the cluster names it, whatever its pool: the node of that VM would stop applying
// firewall changes for all its servers. A clone of the product in no pool loses the reference.
func TestNoGroupIsDeletedWhileAnyVMNamesIt(t *testing.T) {
	deletes := map[string]func(s *Service) error{
		"customer": func(s *Service) error { return s.DeleteSecurityGroup(t.Context(), "p1", "gwebwebw") },
		"teardown": func(s *Service) error { return s.DeleteProjectSecurityGroups(t.Context(), "p1") },
	}
	for name, del := range deletes {
		t.Run(name, func(t *testing.T) {
			refused := func(f *sandboxFake, s *Service, want string) {
				t.Helper()
				f.writes = nil
				err := del(s)
				var ce *ConflictError
				if _, there := f.groups["gwebwebw"]; !there || len(f.writes) != 0 || want != "" && (!errors.As(err, &ce) || !strings.Contains(ce.Msg, want)) || err == nil {
					t.Fatalf("group there %v, wrote %v, %v; want a refusal with %q", there, f.writes, err, want)
				}
			}

			f, s, server, clone := cutoffSite(t)
			if name == "customer" {
				server.rules = []FirewallRule{ownRule}
			}
			if err := del(s); err != nil {
				t.Fatal(err)
			}
			if _, there := f.groups["gwebwebw"]; there || !slices.Equal(clone.rules, []FirewallRule{ownRule}) || !slices.Equal(server.rules, []FirewallRule{ownRule}) || f.groups["gdbdbdbd"] == nil {
				t.Fatalf("group there %v, clone %+v, server %+v", there, clone.rules, server.rules)
			}

			// A VM that is not the product's, or another project's, is never changed: its number is in the refusal, not its name.
			for _, pool := range []string{"", "operators", "pc-p2"} {
				f, s, server, clone = cutoffSite(t)
				clone.name, clone.pool, server.rules = "secret-name", pool, nil
				refused(f, s, "VM 119")
				if err := del(s); strings.Contains(err.Error(), "secret-name") {
					t.Errorf("the refusal names a VM of somebody else: %v", err)
				}
			}

			// One that cannot be read may name it.
			f, s, server, clone = cutoffSite(t)
			clone.name, clone.pool, clone.rules, server.rules = "other", "pc-p2", nil, nil
			f.fail = func(method, path string) bool {
				return method == http.MethodGet && path == "/nodes/pve1/qemu/119/firewall/rules"
			}
			refused(f, s, "")

			// The token does not see a clone that runs, and the clone has the groups its source had.
			f, s, server, clone = cutoffSite(t)
			clone.rules, server.rules = nil, nil
			f.copying = []int{201}
			refused(f, s, "is being copied")
			f.copying = []int{119} // not of this project
			if err := del(s); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A clone of the server starts and is cut off after the teardown has read who names the group, right before it takes the
// group off the server: the second look finds it.
func TestTeardownFindsACloneThatStartedMeanwhile(t *testing.T) {
	f, s, server, clone := cutoffSite(t)
	delete(f.vms, 119)
	f.before = func(method, path string) {
		if method == http.MethodDelete && strings.HasPrefix(path, "/nodes/pve1/qemu/201/firewall/rules/") {
			f.mu.Lock()
			f.vms[119] = clone
			f.mu.Unlock()
		}
	}
	err := s.DeleteProjectSecurityGroups(t.Context(), "p1")
	if _, there := f.groups["gwebwebw"]; err != nil || there || namesGroup(server.rules, "gwebwebw") || namesGroup(clone.rules, "gwebwebw") {
		t.Fatalf("%v, group there %v, server %+v, clone %+v", err, there, server.rules, clone.rules)
	}
}

// An installation can have such a VM already, with its group gone: the sync heals the node. It also takes the groups of
// the product off images, so that a clone of one has none to keep, and leaves what somebody else made.
func TestCheckFirewallHealsACloneThatWasCutOff(t *testing.T) {
	f, s, server, clone := cutoffSite(t)
	delete(f.groups, "gwebwebw")
	server.rules = nil
	f.groups["gateway1"], f.grpNote["gateway1"] = []FirewallRule{}, "the operator's"
	image := f.addVM(202, "golden", "pc-p2")
	image.template, image.rules = true, []FirewallRule{groupRef("gdbdbdbd"), groupRef("gateway1"), ownRule}
	running := f.addVM(203, "db", "pc-p2")
	running.rules = []FirewallRule{groupRef("gdbdbdbd")}
	if reason, _, err := s.CheckFirewall(t.Context()); err != nil || reason != "" {
		t.Fatalf("%q, %v", reason, err)
	}
	if !slices.Equal(clone.rules, []FirewallRule{ownRule}) || !slices.Equal(image.rules, []FirewallRule{groupRef("gateway1"), ownRule}) || !slices.Equal(running.rules, []FirewallRule{groupRef("gdbdbdbd")}) {
		t.Fatalf("clone %+v, image %+v, server %+v", clone.rules, image.rules, running.rules)
	}
	if reason, _, err := s.C.FirewallNotEnforcing(t.Context()); err != nil || reason != "" {
		t.Fatalf("a look without a repair: %q, %v", reason, err)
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
			if st.Step != "done" || err == nil || st.Fault != "Could not copy the image; the original boot disk was kept" {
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
		if !errors.Is(err, ErrImageCloneFailed) || len(f.writes)+len(f.deletes) != 0 || len(f.clones) != 1 {
			t.Errorf("hidden %v: %v, wrote %v, destroyed %v, cloned %v", hidden, err, f.writes, f.deletes, f.clones)
		}
		if out := logged.String(); !strings.Contains(out, "pve_clone_left") || !strings.Contains(out, "vmid=118") {
			t.Errorf("hidden %v: the log says:\n%s", hidden, out)
		}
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
