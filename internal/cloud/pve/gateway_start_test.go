package pve

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func TestGatewayStartIdentityAndRecovery(t *testing.T) {
	f, s := newSandboxFake(t)
	vm := egressVM(f, 101, testGatewayVNet)
	vm.tags, vm.cfg["tags"] = TagGateway, TagGateway
	vm.opts = map[string]any{}
	row := &cloud.CloudResource{ExternalID: "101", Data: map[string]any{vmUUIDKey: "old-uuid"}}
	ctx := WithGatewayRow(t.Context(), row)
	if _, err := s.PowerAction(ctx, "p1", "101", "REBOOT"); err == nil || len(f.writes) != 0 {
		t.Fatalf("reused VM number: %v, writes %v", err, f.writes)
	}
	row.Data[vmUUIDKey] = vmConfigUUID(vm.cfg)
	// No media library, not even an ISO holder tag: the firewall still counts.
	if _, err := s.PowerAction(ctx, "p1", "101", "REBOOT"); err != nil || !slices.Equal(vm.rules, testGatewayRules) || vm.opts["enable"] != "1" {
		t.Fatalf("no ISO service: %v, writes %v", err, f.writes)
	}
	f.writes = nil
	if _, err := s.PowerAction(ctx, "p1", "101", "START"); err != nil || len(f.writes) != 0 {
		t.Fatalf("already running: %v, writes %v", err, f.writes)
	}
	// The recovery worker is the last writer if the API ended during restore.
	group := groupRef("gwebwebw")
	f.groups[group.Action] = nil
	vm.cfg["tags"], vm.cfg["digest"] = TagManaged, "cfg"
	server := &ClusterResource{Node: "pve1", VMID: 101, Tags: vm.tags, Status: "stopped"}
	if err := s.repairRestoredVM(ctx, server, vm.cfg, vmConfigUUID(vm.cfg), groupsKey([]FirewallRule{group}), true); err != nil {
		t.Fatal(err)
	}
	group.Iface = "net1"
	if !HasTag(vm.cfg.Str("tags"), TagGateway) || !slices.Equal(groupRules(vm.rules), []FirewallRule{group}) {
		t.Fatalf("interrupted restore: tags %v, rules %+v", vm.cfg["tags"], vm.rules)
	}
}

// A card without firewall=1 has no filter at all: it is repaired before the start, or the start is refused.
func TestGatewayStartFiltersEachCard(t *testing.T) {
	const on0, on1 = "virtio=BC:24:11:00:00:01,bridge=" + testGatewayVNet + ",firewall=1", "virtio=BC:24:11:00:00:02,bridge=vtenant,firewall=1"
	for _, tc := range []struct {
		name, net0, net1, digest string
		status                   string
		stuck, refused           bool
	}{
		{"private card, missing", strings.TrimSuffix(on0, ",firewall=1"), on1, "d", "stopped", false, false},
		{"private card, off", strings.Replace(on0, "firewall=1", "firewall=0", 1), on1, "d", "stopped", false, false},
		{"public card, missing", on0, strings.TrimSuffix(on1, ",firewall=1"), "d", "stopped", false, false},
		{"public card, off", on0, strings.Replace(on1, "firewall=1", "firewall=0", 1), "d", "stopped", false, false},
		{"public card of a paused server", on0, strings.TrimSuffix(on1, ",firewall=1"), "d", "paused", false, false},
		{"the write has no effect", on0, strings.TrimSuffix(on1, ",firewall=1"), "d", "stopped", true, true},
		{"no digest", on0, strings.TrimSuffix(on1, ",firewall=1"), "", "stopped", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := newSandboxFake(t)
			vm := egressVM(f, 101, testGatewayVNet)
			vm.tags, vm.cfg["tags"] = TagGateway, TagGateway
			vm.cfg["net0"], vm.cfg["net1"], vm.cfg["digest"] = tc.net0, tc.net1, tc.digest
			next, writes := s.C.http.Transport, 0
			s.C.http.Transport = observationRoundTrip(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch {
				case strings.HasSuffix(r.URL.Path, "/status/current"):
					reply(w, map[string]string{"status": tc.status, "tags": TagGateway})
				case strings.HasSuffix(r.URL.Path, "/qemu/101/config") && r.Method != http.MethodGet:
					writes++
					if r.FormValue("digest") != tc.digest {
						t.Errorf("config write without the digest: %v", r.Form)
					}
					if tc.stuck {
						reply(w, "UPID:pve1:1:1:1:qmconfig:101:x:")
						return w.Result(), nil
					}
					f.serve(w, r)
				default:
					return next.RoundTrip(r)
				}
				return w.Result(), nil
			})
			_, err := s.PowerAction(t.Context(), "p1", "101", "START")
			started := slices.ContainsFunc(f.writes, func(w string) bool {
				return strings.HasSuffix(w, "/status/start") || strings.HasSuffix(w, "/status/resume")
			})
			if tc.refused {
				wantConflict(t, err, "The gateway's firewall rules could not be checked. Try again")
				if started {
					t.Fatalf("started with an unfiltered card: %v", f.writes)
				}
				return
			}
			if err != nil || !started || writes != 1 || vm.cfg.Str("net0") != on0 || vm.cfg.Str("net1") != on1 {
				t.Fatalf("err %v, started %v, %d config writes, cards %q %q", err, started, writes, vm.cfg["net0"], vm.cfg["net1"])
			}
		})
	}
}

// A resume and a reset go on with the cards the VM has now, a reboot takes the pending ones.
func TestGatewayStartReadsTheCardsInUse(t *testing.T) {
	const on, off = "virtio=BC:24:11:00:00:02,bridge=vtenant,firewall=1", "virtio=BC:24:11:00:00:02,bridge=vtenant,firewall=0"
	for _, tc := range []struct {
		name, verb, status string
		live, pending      string // net1, "" = no card
		refused            bool
		written            string
	}{
		{"hard reboot, filter only pending", "HARDREBOOT", "running", off, on, true, ""},
		{"hard reboot by its other name", "REBOOT_HARD", "running", off, on, true, ""},
		{"hard reboot, repaired", "HARDREBOOT", "running", off, off, false, on},
		{"hard reboot, filtered", "HARDREBOOT", "running", on, off, false, ""},
		{"reboot, filter only pending", "REBOOT", "running", off, on, false, ""},
		{"resume, repaired", "START", "paused", off, off, false, on},
		{"resume, another change pending", "START", "paused", off, off + ",rate=20", true, ""},
		{"resume, deletion pending", "START", "paused", off, "", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := newSandboxFake(t)
			vm := egressVM(f, 101, testGatewayVNet)
			vm.tags, vm.cfg["tags"], vm.cfg["digest"] = TagGateway, TagGateway, "d"
			live, pending, written := tc.live, tc.pending, ""
			next := s.C.http.Transport
			s.C.http.Transport = observationRoundTrip(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch {
				case strings.HasSuffix(r.URL.Path, "/status/current"):
					reply(w, map[string]string{"status": tc.status, "tags": TagGateway})
				case strings.HasSuffix(r.URL.Path, "/qemu/101/config") && r.Method == http.MethodGet:
					cfg := maps.Clone(vm.cfg)
					card := pending
					if r.URL.Query().Get("current") == "1" {
						card = live
					}
					if card != "" {
						cfg["net1"] = card
					}
					reply(w, cfg)
				case strings.HasSuffix(r.URL.Path, "/qemu/101/config"):
					written = r.FormValue("net1")
					live, pending = written, written
					reply(w, "UPID:pve1:1:1:1:qmconfig:101:x:")
				default:
					return next.RoundTrip(r)
				}
				return w.Result(), nil
			})
			_, err := s.PowerAction(t.Context(), "p1", "101", tc.verb)
			started := slices.ContainsFunc(f.writes, func(w string) bool { return strings.Contains(w, "/status/") })
			if tc.refused {
				wantConflict(t, err, "The gateway's firewall rules could not be checked. Try again")
			} else if err != nil {
				t.Fatal(err)
			}
			if started == tc.refused || written != tc.written {
				t.Fatalf("started %v, wrote %q, want refused %v, %q", started, written, tc.refused, tc.written)
			}
		})
	}
}

// Use the backup fake for the archive and the sandbox fake for the firewall.
// Check the firewall at submission, not after the power task has completed.
func TestGatewayBeforeStart(t *testing.T) {
	for _, action := range []string{"START", "REBOOT", "HARDREBOOT", "resume", "resize", "restore", "rollback", "StartStopped", "resumed create", "HA stop timeout"} {
		for _, mode := range []string{"repair", "outage", "tag outage", "ordinary ISO"} {
			if mode == "tag outage" && action != "restore" && action != "rollback" {
				continue // only these two lose the tag
			}
			t.Run(action+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				b := newBackupCluster(t)
				s := b.s
				s.ServiceID, s.Media = "", &discFake{} // ISO installs no longer offered
				f, _ := newSandboxFake(t)
				vm := egressVM(f, 101, testGatewayVNet)
				vm.cfg["net1"] = "virtio=BC:24:11:00:00:02,bridge=vtenant,firewall=1"
				vm.cfg["name"], vm.cfg["digest"], vm.cfg["memory"] = "web", "current", "512"
				vm.cfg["scsi0"], vm.cfg["boot"] = "z:vm-101-disk-0,size=8G", "order=scsi0"
				vm.cfg["tags"] = JoinTags(TagManaged, mediaServerPrefix+testServerID)
				if mode != "ordinary ISO" {
					vm.cfg["tags"] = addTag(vm.cfg.Str("tags"), TagGateway)
				}
				if action == "START" || action == "StartStopped" || action == "resumed create" {
					vm.status = "stopped"
				} else if action == "resume" {
					vm.status = "paused"
				} else {
					vm.status = "running"
				}
				b.archive = fmt.Sprintf("scsi0: %s\nnet0: %s\nnet1: %s\n#qmdump#map:scsi0:drive-scsi0:z:raw:\n", vm.cfg.Str("scsi0"), vm.cfg.Str("net0"), vm.cfg.Str("net1"))
				group := groupRef("gwebwebw")
				f.groups[group.Action] = nil
				vm.rules = []FirewallRule{testGatewayRules[0], testGatewayRules[2], group}
				vm.sets["ipfilter-net0"] = []IPSet{{CIDR: "192.0.2.1"}}
				vm.sets["ipfilter-net1"] = []IPSet{{CIDR: "198.51.100.10"}}
				clear(vm.opts)
				started, firewallWrites, failed := 0, 0, false
				t.Cleanup(func() {
					want := 1
					if mode == "outage" {
						want = 0
					}
					if failed != strings.HasSuffix(mode, "outage") || started != want {
						t.Errorf("firewall write failed=%v, %d starts, want %d", failed, started, want)
					}
				})
				check := func() {
					started++
					if mode == "ordinary ISO" {
						if firewallWrites != 0 {
							t.Errorf("ordinary server: %d firewall writes", firewallWrites)
						}
						return
					}
					want := group
					want.Iface = "net1"
					if !HasTag(vm.cfg.Str("tags"), TagGateway) || !slices.Equal(groupRules(vm.rules), []FirewallRule{want}) ||
						!slices.Equal(slices.DeleteFunc(slices.Clone(vm.rules), func(r FirewallRule) bool { return r.Type == "group" }), testGatewayRules) ||
						!slices.Equal(cidrsOf(vm.sets["ipfilter-net0"]), []string{"0.0.0.0/1", "128.0.0.0/1"}) ||
						!slices.Equal(cidrsOf(vm.sets["ipfilter-net1"]), []string{"198.51.100.10"}) {
						t.Errorf("unsafe start: tags %v rules %+v sets %+v", vm.cfg["tags"], vm.rules, vm.sets)
					}
					for k, v := range vmFirewallOptions {
						if vm.opts[k] != v {
							t.Errorf("option %s: got %v, want %s", k, vm.opts[k], v)
						}
					}
				}
				next := s.C.http.Transport
				s.C.http.Transport = observationRoundTrip(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					path := r.URL.Path
					const task = "UPID:pve1:0:0:0:x:101:u:"
					switch {
					case strings.HasSuffix(path, "/status/current"):
						tags := vm.cfg.Str("tags")
						if action == "REBOOT" { // only the config has the role
							tags = removeTag(tags, TagGateway)
						}
						reply(w, map[string]string{"status": vm.status, "tags": tags})
					case strings.HasSuffix(path, "/tasks"):
						reply(w, []NodeTask{})
					case strings.HasSuffix(path, "/snapshot"):
						reply(w, []map[string]string{{"name": "s1"}, {"name": "current", "parent": "s1"}})
					case strings.HasSuffix(path, "/snapshot/s1/config"):
						reply(w, vm.cfg)
					case strings.HasSuffix(path, "/rollback"), strings.HasSuffix(path, "/qemu"):
						vm.status = "stopped"
						vm.cfg["tags"] = removeTag(vm.cfg.Str("tags"), TagGateway)
						if action == "restore" && mode != "ordinary ISO" {
							vm.rules = vm.rules[:2] // the archive lacks the current group
						}
						reply(w, task)
					case strings.HasSuffix(path, "/status/shutdown"), strings.HasSuffix(path, "/status/stop"):
						vm.status = "stopped"
						reply(w, task)
					case strings.Contains(path, "/status/"):
						check()
						reply(w, task)
					case mode == "tag outage" && !failed && r.Method == http.MethodPost && HasTag(r.FormValue("tags"), TagGateway):
						failed = true
						w.WriteHeader(500)
					case strings.Contains(path, "/firewall/"), strings.Contains(path, "/sdn/"), strings.HasSuffix(path, "/config"):
						if strings.Contains(path, "/firewall/") && r.Method != http.MethodGet {
							firewallWrites++
							if strings.Contains(path, "ipfilter-net1") {
								t.Error("public filter rewritten")
							}
							if mode == "outage" && !failed && r.FormValue("comment") == gatewayRuleComment {
								failed = true
								w.WriteHeader(500)
								return w.Result(), nil
							}
						}
						f.serve(w, r)
					case strings.Contains(path, "/tasks/"):
						reply(w, map[string]string{"status": "stopped", "exitstatus": "OK"})
					default:
						return next.RoundTrip(r)
					}
					return w.Result(), nil
				})
				guard := false // the restore's record, which holds every start
				s.FinishRestoreVolumes = func(_ context.Context, _ cloud.RestoreEnd, _ VMConfig, repair bool) error {
					guard = repair
					return nil
				}
				var err error
				switch action {
				case "resumed create":
					req := CreateServerReq{ProjectID: "p1", Name: "web", Gateway: mode != "ordinary ISO"}
					row, err := s.ResumedServer(ctx, req, 101, vmConfigUUID(vm.cfg))
					if err != nil || row == nil || (row.Data[DataCreateWarning] != nil) != (mode == "outage") {
						t.Fatalf("resumed create: %v, %d starts, failed=%v", err, started, failed)
					}
					return
				case "HA stop timeout":
					wait, cancel := context.WithCancel(ctx)
					cancel()
					err = s.waitStopped(wait, &ClusterResource{Node: "pve1", VMID: 101, Tags: addTag(vm.cfg.Str("tags"), tagProtected)})
					if err == nil {
						t.Fatalf("HA stop timeout: %v, %d starts, failed=%v", err, started, failed)
					}
					return
				case "resize":
					err = s.ResizeServer(ctx, "p1", "101", ServerSpec{Slug: "s", VCPUs: 1, RAMMb: 512}, 10, nil)
				case "restore":
					err = restoreOld(b)
				case "rollback":
					err = s.RollbackServerSnapshot(ctx, "p1", "101", "s1", func(string) bool { return false }, func(context.Context, VMConfig, VMConfig) error { return nil })
				case "StartStopped":
					rec := cloud.StartAgain{Groups: groupsKey([]FirewallRule{group})}
					if mode == "repair" {
						s.FirewallLock = func(context.Context, string, time.Duration, time.Duration) (context.Context, func(), bool, error) {
							return nil, nil, false, nil
						}
						if up, done, err := s.StartStopped(ctx, "p1", "101", rec); up != "" || done || err == nil || started != 0 {
							t.Fatalf("busy firewall: task %q, done=%v, err=%v, starts=%d", up, done, err, started)
						}
						s.FirewallLock = nil
					}
					var done bool
					_, done, err = s.StartStopped(ctx, "p1", "101", rec)
					if done == (mode == "outage") {
						t.Fatalf("restart record done=%v, err=%v", done, err)
					}
				default:
					verb := action
					if action == "resume" {
						verb = "START"
					}
					_, err = s.PowerAction(ctx, "p1", "101", verb)
				}
				if mode == "tag outage" {
					wantConflict(t, err, "The gateway's firewall rules could not be checked. Try again")
					if started != 0 || guard != (action == "restore") || HasTag(vm.cfg.Str("tags"), TagGateway) {
						t.Fatalf("after the failed tag write: %d starts, guard=%v, tags %v", started, guard, vm.cfg["tags"])
					}
					// The refresh after the action, and a sync, read a server without the tag.
					row := &cloud.CloudResource{ExternalID: "101", Data: map[string]any{vmUUIDKey: vmConfigUUID(vm.cfg), "server": map[string]any{"gateway": true}}}
					for _, merge := range []func(stored, fresh map[string]any){KeepRowIdentity, new(ServerSyncProvider).MergeCached} {
						fresh := ServerData(ClusterResource{VMID: 101, Tags: vm.cfg.Str("tags")}, nil, nil)
						fresh[vmUUIDKey] = vmConfigUUID(vm.cfg)
						merge(row.Data, fresh)
						row.Data = fresh
					}
					rec := cloud.StartAgain{}
					if action == "restore" {
						rec.Groups = groupsKey([]FirewallRule{group})
					}
					if _, done, err := s.StartStopped(WithGatewayRow(ctx, row), "p1", "101", rec); err != nil || !done {
						t.Fatalf("recovery: done=%v, %v", done, err)
					}
					return
				}
				if mode == "outage" {
					wantConflict(t, err, "The gateway's firewall rules could not be checked. Try again")
				} else if err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// The role stays with the VM, not with its number.
func TestCarryGatewayOnlyForTheSameVM(t *testing.T) {
	stored := map[string]any{vmUUIDKey: "a", "server": map[string]any{"gateway": true}}
	for uuid, want := range map[string]any{"a": true, "": true, "b": nil} {
		fresh := map[string]any{vmUUIDKey: uuid, "server": map[string]any{}}
		carryGateway(stored, fresh)
		if got := fresh["server"].(map[string]any)["gateway"]; got != want {
			t.Errorf("uuid %q: gateway %v, want %v", uuid, got, want)
		}
	}
}
