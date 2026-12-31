package pve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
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
			})
		}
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
// Its new guest ends the build, and only a guest proven to be another's does.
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
			{"unreadable", false, func(f *leftSite) { f.vms[118] = "someone's" }},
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
