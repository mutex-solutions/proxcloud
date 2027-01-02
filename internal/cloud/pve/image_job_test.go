package pve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func (f *leftSite) imageJob(t *testing.T) (*Service, ImageCreateState) {
	t.Helper()
	st, err := PlanImage(&ClusterResource{VMID: 200, Node: "pve1"}, VMConfig{"smbios1": "uuid=u-web"}, "golden")
	if err != nil {
		t.Fatal(err)
	}
	return &Service{C: f.client(t), PoolPrefix: "tp-"}, st
}

func TestResumeImage(t *testing.T) {
	if vms, templates := splitVMs([]ClusterResource{{VMID: 118, Type: "qemu", Name: imageJobPrefix + "test", Pool: "tp-p1", Template: 1}}, "tp-p1"); len(vms)+len(templates) != 0 {
		t.Fatal("inventory published an unfinished image")
	}
	for _, step := range []string{"clone", "clean", "drive", "template", "publish"} {
		for _, when := range []string{"intent", "lost-reply", "receipt"} {
			t.Run(step+"-"+when, func(t *testing.T) {
				f := newLeftSite()
				f.seeded = true
				s, st := f.imageJob(t)
				var journal []byte
				stop := errors.New("process stopped")
				save := func(context.Context) error {
					crash := st.Step == step && (st.Task == "") == (when == "intent")
					if !crash || when != "lost-reply" {
						var err error
						journal, err = json.Marshal(st)
						if err != nil || strings.Contains(string(journal), "serial=") || strings.Contains(string(journal), testSeedName) {
							t.Fatal("invalid or sensitive journal")
						}
					}
					if crash {
						return stop
					}
					return nil
				}
				if err := s.ResumeImage(t.Context(), "p1", &st, nil, save); !errors.Is(err, stop) {
					t.Fatalf("did not stop at %s: %v", step, err)
				}
				var resumed ImageCreateState
				if err := json.Unmarshal(journal, &resumed); err != nil || resumed.Step != step || resumed.VMID != 118 || (resumed.Task != "") != (when == "receipt") {
					t.Fatalf("wrong checkpoint at %s: %v", step, err)
				}
				if err := s.ResumeImage(t.Context(), "p1", &resumed, nil, func(context.Context) error { return nil }); err != nil {
					t.Fatal(err)
				}
				cfg := f.configs[118]
				if len(f.clones) != 1 || len(f.deletes) != 0 || len(f.writes) != 4 || cfg.Str("name") != "golden" || cfg.Int("template") != 1 ||
					cfg.Str("tags") != "proxcloud" || cfg.Str("smbios1") != "uuid=u-118" || seedVolOf(cfg) != "" || cloudInitSlot(cfg) != "ide2" {
					t.Fatalf("not one clean template: %v %v %v", f.clones, f.writes, cfg)
				}
				for _, key := range []string{"cipassword", "sshkeys", "ipconfig0", "ipconfig1"} {
					if _, kept := cfg[key]; kept {
						t.Errorf("the image keeps %s of its source", key)
					}
				}
			})
		}
	}
}

// An earlier release left the login of the source in the clone. Its job is published wherever it stopped.
func TestResumeImageOfAnEarlierRelease(t *testing.T) {
	for _, tc := range []struct {
		step string
		left bool // the first clone's drive meets a volume that was left there: the build goes on with the next number
		id   int
	}{
		{"clean", false, 118}, {"drive", false, 118}, {"drive", true, 119}, {"discard", true, 119}, {"template", false, 118},
	} {
		t.Run(tc.step+" left "+strconv.FormatBool(tc.left), func(t *testing.T) {
			f := newLeftSite()
			f.seeded, f.left[118] = true, tc.left
			s, st := f.imageJob(t)
			stop := errors.New("process stopped")
			err := s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error {
				if st.Step == tc.step && (st.Task == "") == (tc.step == "discard") {
					return stop
				}
				return nil
			})
			if !errors.Is(err, stop) {
				t.Fatal(err)
			}
			old := f.configs[118]
			old["cipassword"], old["sshkeys"], old["ipconfig0"] = "**********", "ssh-ed25519%20AAAA", "ip=dhcp"
			if err := s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error { return nil }); err != nil || f.vms[tc.id] != "golden" {
				t.Fatalf("not published: %v, %v, step %s", err, f.vms, st.Step)
			}
			cfg := f.configs[tc.id]
			if tc.step != "template" && (len(inheritedLogin(cfg)) != 0 || cfg.Str("ipconfig0") != "") {
				t.Errorf("the image keeps the login: %v", cfg)
			}
			if cloudInitSlot(cfg) == "" || cfg.Int("template") != 1 {
				t.Errorf("not a finished template: %v", cfg)
			}
		})
	}
}

// An image of an earlier release still has the first login of its source. A server made from it gets only the login it
// was created with; a template of the operator keeps what they put into it.
func TestCreateServerDropsTheImagesLogin(t *testing.T) {
	for _, tc := range []struct {
		name, pool, keys, password string
		wantPassword, wantKeys     string
	}{
		{"no login", "pc-p1", "", "", "", ""},
		{"a key pair", "pc-p1", "ssh-ed25519 NEW", "", "", "ssh-ed25519%20NEW"},
		{"a password", "pc-p1", "", "new", "new", ""},
		{"both", "pc-p1", "ssh-ed25519 NEW", "new", "new", "ssh-ed25519%20NEW"},
		{"the operator's template", "pc-templates", "", "", "old", "OLD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := newSandboxFake(t)
			tpl := egressVM(f, 9000, "vtenant")
			tpl.pool = tc.pool
			tpl.cfg["cipassword"], tpl.cfg["sshkeys"] = "old", "OLD"
			cr, err := s.CreateServer(t.Context(), CreateServerReq{ProjectID: "p1", Name: "web", TemplateVMID: 9000, TemplateNode: "pve1",
				Spec: ServerSpec{Slug: "s", VCPUs: 1, RAMMb: 512}, SSHKeys: tc.keys, Password: tc.password})
			if err != nil {
				t.Fatal(err)
			}
			id, _ := strconv.Atoi(cr.ExternalID)
			if cfg := f.vms[id].cfg; cfg.Str("cipassword") != tc.wantPassword || cfg.Str("sshkeys") != tc.wantKeys {
				t.Errorf("password %q, keys %q; want %q, %q", cfg.Str("cipassword"), cfg.Str("sshkeys"), tc.wantPassword, tc.wantKeys)
			}
		})
	}
}

func TestImageCloneIntentLosesNumber(t *testing.T) {
	for _, when := range []string{"refusal", "before dispatch"} {
		t.Run(when, func(t *testing.T) {
			f := newLeftSite()
			f.backup = when == "refusal"
			s, st := f.imageJob(t)
			var saved ImageCreateState
			stop := errors.New("crash before dispatch")
			err := s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error {
				saved = st
				if !f.backup {
					return stop
				}
				return nil
			})
			resume := func() error {
				return s.ResumeImage(t.Context(), "p1", &saved, nil, func(context.Context) error { return nil })
			}
			if f.backup {
				if !errors.Is(err, ErrBuildBusy) || saved.VMID != 0 || saved.Step != "" || saved.Task != "" {
					t.Fatalf("refused intent not cleared: %+v, %v", saved, err)
				}
				f.backup = false
			} else {
				if !errors.Is(err, stop) || saved.VMID != 118 || saved.Step != "clone" {
					t.Fatalf("wrong intent: %+v, %v", saved, err)
				}
				f.activeID = "200"
				if err := resume(); !errors.Is(err, ErrBuildBusy) {
					t.Fatalf("active clone: %v", err)
				}
				f.activeID, f.vms[118] = "", "someone's" // invisible to this token
				if err := resume(); !errors.Is(err, ErrBuildUnproven) || saved.VMID != 118 {
					t.Fatalf("unreadable holder: %+v, %v", saved, err)
				}
			}
			f.vms[118] = "unrelated"
			if err := resume(); err != nil || saved.VMID != 119 || len(f.clones) != 1 || f.vms[119] != "golden" || f.vms[118] != "unrelated" || len(f.deletes) != 0 {
				t.Fatalf("replay: %v, clones %v, deletes %v", err, f.clones, f.deletes)
			}
		})
	}
}

// The VM ID lease can end between the recorded intent and the clone. Nothing is cloned then, the job's journal still
// takes the reset, and the next run starts over.
func TestImageCloneEndsWithVMIDLease(t *testing.T) {
	f := newLeftSite()
	s, st := f.imageJob(t)
	var lose context.CancelFunc
	s.FirewallLock = func(ctx context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
		work, cancel := context.WithCancel(ctx)
		lose = cancel
		return work, cancel, true, nil
	}
	lost := false
	resume := func() error {
		return s.ResumeImage(t.Context(), "p1", &st, nil, func(ctx context.Context) error {
			if st.Step == "clone" && !lost {
				lost = true
				lose()
			}
			return ctx.Err()
		})
	}
	if err := resume(); !errors.Is(err, context.Canceled) || len(f.clones) != 0 || st.VMID != 0 || st.Step != "" {
		t.Fatalf("lease lost before the clone: %v, clones %v, journal %+v", err, f.clones, st)
	}
	if err := resume(); err != nil || len(f.clones) != 1 || f.vms[118] != "golden" {
		t.Fatalf("next run: %v, clones %v", err, f.clones)
	}
}

func TestImageCloneGatewayTimeoutKeepsIntent(t *testing.T) {
	f := newLeftSite()
	s, st := f.imageJob(t)
	transport := s.C.http.Transport
	s.C.http.Transport = observationRoundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(r)
		if err == nil && strings.HasSuffix(r.URL.Path, "/clone") {
			resp.StatusCode, resp.Status = http.StatusGatewayTimeout, "504 Gateway Timeout"
		}
		return resp, err
	})
	resume := func() error {
		return s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error { return nil })
	}
	if err := resume(); err == nil || errors.Is(err, ErrImageCloneFailed) || st.Step != "clone" || st.VMID != 118 || st.Task != "" {
		t.Fatalf("lost reply: %+v, %v", st, err)
	}
	if err := resume(); err != nil || len(f.clones) != 1 || f.vms[118] != "golden" {
		t.Fatalf("replay: %v, clones %v", err, f.clones)
	}
}

func TestImageRemovedDuringConversion(t *testing.T) {
	f := newLeftSite()
	s, st := f.imageJob(t)
	stop := errors.New("worker stopped")
	err := s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error {
		if st.Step == "template" && st.Task != "" {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	delete(f.vms, st.VMID)
	resume := func() error {
		return s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error { return nil })
	}
	f.mute = true
	if err := resume(); !errors.Is(err, ErrBuildUnproven) || errors.Is(err, ErrImageCloneFailed) {
		t.Fatalf("unconfirmed absence: %v", err)
	}
	f.mute = false
	if err := resume(); !errors.Is(err, ErrImageCloneFailed) || len(f.clones) != 1 || len(f.deletes) != 0 {
		t.Fatalf("removed clone: %v, clones %v, deletes %v", err, f.clones, f.deletes)
	}
}

// The freed number of a failed or removed clone is the next one PVE hands out.
// Its new guest ends the build. So does one that cannot be read when the clone itself failed: the operator gets its
// number, and nothing is touched. Later only a guest proven to be another's does.
func TestImageNumberTakenByAnotherGuest(t *testing.T) {
	for _, step := range []string{"clone", "template"} {
		for _, tc := range []struct {
			name  string
			ended bool
			hold  func(f *leftSite)
		}{
			{"vm", true, func(*leftSite) {}},
			{"vm on another node", true, func(f *leftSite) { f.node2 = 118 }},
			{"container", true, func(f *leftSite) { f.lxc = 118 }},
			{"unreadable", step == "clone", func(f *leftSite) { f.vms[118] = "someone's" }},
			{"no uuid", step == "clone", func(f *leftSite) { f.configs[118] = VMConfig{} }},
			{"renamed clone", false, func(f *leftSite) { f.configs[118] = VMConfig{"smbios1": "uuid=u-118"} }},
		} {
			if step == "clone" && tc.name == "renamed clone" {
				continue // its UUID is not known yet
			}
			t.Run(step+" "+tc.name, func(t *testing.T) {
				f := newLeftSite()
				s, st := f.imageJob(t)
				stop := errors.New("worker stopped")
				err := s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error {
					if st.Step != step || st.Task == "" {
						return nil
					}
					f.mu.Lock()
					defer f.mu.Unlock()
					if step == "clone" {
						f.exits[string(st.Task)] = "clone failed: No space left on device"
					}
					f.vms[118], f.configs[118] = "next-create", VMConfig{"smbios1": "uuid=u-new"}
					tc.hold(f)
					return stop
				})
				if !errors.Is(err, stop) {
					t.Fatal(err)
				}
				writes, holder := len(f.writes), f.vms[118]
				err = s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error { return nil })
				if err == nil || errors.Is(err, ErrImageCloneFailed) != tc.ended {
					t.Fatalf("want ended %v: %v", tc.ended, err)
				}
				if len(f.writes) != writes || len(f.deletes) != 0 || len(f.clones) != 1 || f.vms[118] != holder {
					t.Fatalf("the other guest was touched: %v %v %v", f.writes, f.deletes, f.clones)
				}
			})
		}
	}
}

func TestImageLeavesReplacementAlone(t *testing.T) {
	for _, step := range []string{"clone", "clean", "template", "publish", "discard"} {
		t.Run(step, func(t *testing.T) {
			f := newLeftSite()
			f.seeded = true
			f.left[118] = step == "discard"
			s, st := f.imageJob(t)
			before := -1
			err := s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error {
				if st.Step == step && (st.Task != "") == (step == "clone" || step == "publish") {
					f.mu.Lock()
					defer f.mu.Unlock()
					before = len(f.writes)
					if step == "clone" {
						f.vms[118] = "another-clone"
					}
					f.configs[118]["smbios1"] = "uuid=replacement"
				}
				return nil
			})
			if !errors.Is(err, ErrBuildUnproven) || before != len(f.writes) || len(f.deletes) != 0 || len(f.clones) != 1 {
				t.Fatalf("replacement: %v, writes %v (before %d), deletes %v", err, f.writes, before, f.deletes)
			}
		})
	}
}

// A clone that did not get its source or its storage ends the run, not the image: the job comes again and clones once.
func TestImageCloneWaitsForABusySource(t *testing.T) {
	for _, exit := range []string{
		"can't lock file '/var/lock/qemu-server/lock-200.conf' - got timeout",
		"VM is locked (backup)",
		"clone failed: cfs-lock 'storage-nas' error: got lock request timeout",
	} {
		t.Run(exit, func(t *testing.T) {
			f := newLeftSite()
			f.busy = []string{exit}
			s, st := f.imageJob(t)
			resume := func() error {
				return s.ResumeImage(t.Context(), "p1", &st, nil, func(context.Context) error { return nil })
			}
			if err := resume(); !errors.Is(err, ErrBuildBusy) || errors.Is(err, ErrImageCloneFailed) || st.VMID != 0 {
				t.Fatalf("busy: %v, journal %+v; want another run", err, st)
			}
			if err := resume(); err != nil || len(f.clones) != 2 || f.vms[118] != "golden" || len(f.deletes) != 0 {
				t.Fatalf("next run: %v, clones %v, VMs %v", err, f.clones, f.vms[118])
			}
		})
	}
}
