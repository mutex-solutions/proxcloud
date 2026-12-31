package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
)

func TestMediaProfileQualification(t *testing.T) {
	s, _, req := installFake(t, &buildCluster{}, fakeRoutes{})
	build := MediaBuild{"test", "only", "fake"}
	checks := []MediaNodeCheck{{Node: "pve1", Build: build}}
	s.MediaProfiles = MediaProfiles{BIOS: true, UEFI: true, Windows: true}
	boot := map[string]bool{"pve1": true}
	req.Install.Profile = MediaUEFI
	if err := req.SourceOK(t.Context()); err == nil {
		t.Fatal("S6 alone enabled UEFI")
	}
	mediaQualifiedHardware[build][MediaHardware{MediaUEFI, false}] = true
	if err := req.SourceOK(t.Context()); err != nil {
		t.Fatal(err)
	}
	req.Install.Compatible = true
	if err := req.SourceOK(t.Context()); err == nil {
		t.Fatal("unqualified SATA")
	}
	if got := s.InstallHardware(checks, boot); len(got) != 3 || !slices.Contains(got, MediaHardware{MediaUEFI, false}) {
		t.Fatalf("%v", got)
	}
	if got := (MediaProfiles{UEFI: true}).Qualified(build); !slices.Equal(got, []MediaHardware{{MediaUEFI, false}}) {
		t.Fatalf("qualified and permitted: %v", got)
	}
	checks[0].Build.RepoID = "upgraded"
	if got := s.InstallHardware(checks, boot); len(got) != 0 {
		t.Fatalf("upgraded: %v", got)
	}
	checks[0].Build = build
	checks[0].Problem = "offline"
	if got := s.InstallHardware(checks, boot); len(got) != 0 {
		t.Fatalf("offline: %v", got)
	}
	s.MediaProfiles.UEFI = false
	req.Install.Compatible = false
	if err := req.SourceOK(t.Context()); err == nil {
		t.Fatal("closed profile")
	}
}

func TestMediaProfileBlankDispatch(t *testing.T) {
	recorded, posts := 0, 0
	b := &buildCluster{}
	s, _, req := installFake(t, b, fakeRoutes{"POST /api2/json/nodes/pve1/qemu": func(w http.ResponseWriter, r *http.Request) {
		posts++
		_ = r.ParseForm()
		if recorded != 500 || r.PostForm.Get("bios") != "ovmf" || r.PostForm.Get("cpu") != "host" || r.PostForm.Get("sata0") != "disk:64" || r.PostForm.Get("efidisk0") != "disk:0,efitype=4m,pre-enrolled-keys=1" || r.PostForm.Get("tpmstate0") != "disk:0,version=v2.0" || r.PostForm.Has("sata4") || r.PostForm.Has("tags") {
			t.Errorf("invalid blank create %v", r.PostForm)
		}
		w.WriteHeader(http.StatusBadGateway)
	}})
	s.MediaProfiles.Windows = true
	mediaQualifiedHardware[MediaBuild{"test", "only", "fake"}][MediaHardware{MediaWindows, true}] = true
	req.Install.Profile, req.Install.Compatible = MediaWindows, true
	req.Spec.VCPUs, req.Spec.RAMMb, req.Spec.DiskGb = 2, 4096, 64
	req.Cloned = func(_ context.Context, id int, _ string) error { recorded = id; return nil }
	req.Publish = func(context.Context) error { return nil }
	req.Install.HeadroomPct = 5 // 70 GiB free minus 5 GiB headroom fits only root + one state disk
	if _, err := s.CreateServer(t.Context(), req); !errors.Is(err, ErrStorageFull) || posts != 0 || recorded != 0 {
		t.Fatalf("capacity %v %d %d", err, posts, recorded)
	}
	req.Install.HeadroomPct = 4
	var left *VMLeftError
	if _, err := s.CreateServer(t.Context(), req); !errors.As(err, &left) || posts != 1 || b.deleted != 0 {
		t.Fatalf("unknown dispatch: %v posts=%d deleted=%d", err, posts, b.deleted)
	}
}

// A UEFI or Windows server is made without tags, which the documented role may not send with a create, and has them
// from the first write on. A run cut off in between leaves an untagged VM with firmware disks: it keeps what it holds
// until the job's next run or the sweep destroys it, disks and all, and neither takes a VM of another name for it.
func TestMediaProfileCreateSendsNoTags(t *testing.T) {
	for _, profile := range []string{MediaUEFI, MediaWindows} {
		for _, end := range []string{"whole", "next run", "sweep", "another VM"} {
			t.Run(profile+"/"+end, func(t *testing.T) {
				b, cfg := &buildCluster{}, VMConfig{}
				var volumes []string
				var writes []url.Values
				task := say(fmt.Sprintf(`{"data":%q}`, buildUPID))
				var slots []string
				s, f, req := installFake(t, b, fakeRoutes{
					"GET /api2/json/cluster/ha/resources": say(`{"data":[]}`),
					"GET /api2/json/cluster/replication":  say(`{"data":[]}`),
					"POST /api2/json/nodes/pve1/qemu": func(w http.ResponseWriter, r *http.Request) {
						_ = r.ParseForm()
						cfg["digest"], cfg["smbios1"] = "digest", "uuid=known-uuid"
						for _, k := range []string{"name", "bios", "boot", "ostype"} {
							cfg[k] = r.PostForm.Get(k)
						}
						for _, slot := range slots {
							v := r.PostForm.Get(slot)
							if v == "" {
								continue
							}
							volume, size := fmt.Sprintf("disk:vm-500-disk-%d", len(volumes)), "4M"
							if slot == slots[0] {
								size = strings.TrimPrefix(v, "disk:") + "G"
							}
							_, opts, _ := strings.Cut(v+",", ",")
							cfg[slot] = volume + "," + opts + "size=" + size
							volumes = append(volumes, volume)
						}
						b.name = cfg.Str("name")
						task(w, r)
					},
					"GET " + mediaVM + "/config": func(w http.ResponseWriter, r *http.Request) {
						_ = json.NewEncoder(w).Encode(map[string]any{"data": cfg})
					},
					"POST " + mediaVM + "/config": func(w http.ResponseWriter, r *http.Request) {
						_ = r.ParseForm()
						writes = append(writes, r.PostForm)
						for k := range r.PostForm {
							cfg[k] = r.PostForm.Get(k)
						}
						b.name = cfg.Str("name")
						task(w, r)
					},
					"GET /api2/json/nodes/pve1/storage/disk/content": func(w http.ResponseWriter, r *http.Request) {
						rows := []map[string]any{}
						for _, v := range volumes {
							rows = append(rows, map[string]any{"vmid": 500, "content": "images", "volid": v, "size": 4 << 20})
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"data": rows})
					},
					"DELETE " + mediaVM: func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Query().Has("destroy-unreferenced-disks") {
							t.Error("unreferenced volumes would be destroyed")
						}
						b.deleted++
						volumes = slices.DeleteFunc(volumes, func(v string) bool {
							return slices.ContainsFunc(slots, func(slot string) bool { return diskVol(cfg.Str(slot)) == v })
						})
						task(w, r)
					},
				})
				s.MediaProfiles = MediaProfiles{UEFI: true, Windows: true}
				mediaQualifiedHardware[MediaBuild{"test", "only", "fake"}][MediaHardware{profile, true}] = true
				req.Install.Profile, req.Install.Compatible, req.Install.HeadroomPct = profile, true, 4
				req.Spec.VCPUs, req.Spec.RAMMb, req.Spec.DiskGb = 2, 4096, 64
				slots = []string{req.Install.disk(), "efidisk0", "tpmstate0"}
				disks := 1 + MediaStateGiB(profile)
				req.BuildName = newBuildName(time.Now().Add(-buildingGrace - time.Minute))
				req.Publish = func(context.Context) error { return nil }
				recorded := 0
				req.Cloned = func(_ context.Context, id int, uuid string) error {
					recorded = id
					if end != "whole" && uuid != "" {
						return durablejobs.ErrLeaseLost // the run is over: nothing after the create happens
					}
					return nil
				}
				_, err := s.CreateServer(t.Context(), req)
				if end == "whole" {
					if err != nil || b.started != 1 || len(volumes) != disks || len(writes) == 0 {
						t.Fatalf("create: %v, started %d, volumes %v, %d writes", err, b.started, volumes, len(writes))
					}
					if tags := writes[0].Get("tags"); MediaServerID(tags) != testServerID || mediaHardwareOf(tags) != req.Install.hardware() || !HasTag(tags, TagManaged) {
						t.Fatalf("tags of the first write: %q", tags)
					}
					return
				}
				var left *VMLeftError
				if !errors.As(err, &left) || left.VMID != 500 || recorded != 500 || len(writes) != 0 || cfg.Str("tags") != "" || b.deleted != 0 || len(volumes) != disks {
					t.Fatalf("cut: %v, recorded %d, %d writes, tags %q, %d deletes, volumes %v", err, recorded, len(writes), cfg.Str("tags"), b.deleted, volumes)
				}
				if end == "another VM" {
					cfg["name"], b.name = "web-1", "web-1"
				}
				var removed []string
				if end != "sweep" {
					id, err := s.RemoveBuild(t.Context(), "p1", req.BuildName, recorded)
					if err != nil {
						t.Fatal(err)
					}
					if id != 0 {
						removed = append(removed, strconv.Itoa(id))
					}
				}
				if end != "next run" {
					if err := s.RemoveStaleBuilds(t.Context(), "p1", func(id int, uuid string, _ time.Time) {
						removed = append(removed, strconv.Itoa(id)+" "+uuid)
					}); err != nil {
						t.Fatal(err)
					}
				}
				want := map[string][]string{"next run": {"500"}, "sweep": {"500 known-uuid"}}[end]
				if !slices.Equal(removed, want) || b.deleted != len(want) || (len(volumes) == 0) != (len(want) == 1) {
					t.Fatalf("removed %v, %d deletes, volumes %v", removed, b.deleted, volumes)
				}
				if released := slices.Equal(f.gone, []string{req.BuildName}); released != (end == "sweep") {
					t.Fatalf("discs released for %v", f.gone)
				}
			})
		}
	}
}

func TestMediaProfileFencedCleanup(t *testing.T) {
	for _, owner := range []int{101, 102} {
		deleted := false
		cfg := `{"data":{"smbios1":"uuid=owned","scsi0":"nas:vm-101-disk-0,size=8G","bios":"ovmf","efidisk0":"nas:vm-101-disk-1,efitype=4m,size=4M","tags":"proxcloud;pc-iso-` + testServerID + `;pc-ovmf"}}`
		s, _, _ := fencedCluster(t, fakeRoutes{
			"GET /api2/json/nodes/pve1/qemu/101/config": func(w http.ResponseWriter, r *http.Request) {
				if deleted {
					w.WriteHeader(403)
					return
				}
				fmt.Fprint(w, cfg)
			},
			"GET /api2/json/nodes/pve1/storage/nas/content": say(fmt.Sprintf(`{"data":[{"vmid":%d,"content":"images","volid":"nas:vm-101-disk-1","size":4194304}]}`, owner)),
			"GET /api2/json/pools/tp-p1": func(w http.ResponseWriter, r *http.Request) {
				if deleted {
					fmt.Fprint(w, `{"data":{"poolid":"tp-p1","members":[]}}`)
					return
				}
				fmt.Fprint(w, `{"data":{"poolid":"tp-p1","members":[{"id":"qemu/101","type":"qemu","node":"pve1","vmid":101}]}}`)
			},
			"DELETE /api2/json/nodes/pve1/qemu/101": func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("destroy-unreferenced-disks") {
					t.Error("unreferenced volumes would be destroyed")
				}
				deleted = true
				fmt.Fprint(w, `{"data":"UPID:pve1:0:0:0:qmdestroy:101:u:"}`)
			},
		})
		_, err := s.RetireServer(t.Context(), "p1", "101", "", false)
		if deleted != (owner == 101) || (err == nil) != deleted {
			t.Fatalf("owner=%d deleted=%v err=%v", owner, deleted, err)
		}
	}
}

func TestMediaProfileStateOwnershipAndRecovery(t *testing.T) {
	for _, profile := range []string{MediaUEFI, MediaWindows} {
		m := &MediaInstall{Profile: profile, Compatible: true, ServerID: testServerID, Discs: []InstallDisc{{Volume: testDisc}, {Volume: "media:iso/drivers.iso"}}}
		if _, err := m.DiskDemand(math.MaxInt64 >> 30); err == nil {
			t.Fatal("state overflows hold")
		}
		params := map[string]string{}
		m.firmware(params, "disk")
		m.configure(params)
		if params["bios"] != "ovmf" || params["boot"] != "" || m.bootOrder() != "order=sata4;sata0" || params["sata5"] != "media:iso/drivers.iso,media=cdrom" || (params["tpmstate0"] != "") != (profile == MediaWindows) {
			t.Fatalf("%v", params)
		}
		cfg := mediaConfigFixture()
		cfg["tags"] = (CreateServerReq{Install: m}).vmTags()
		cfg["bios"] = "ovmf"
		cfg["efidisk0"] = "disk:vm-500-disk-1,efitype=4m,pre-enrolled-keys=0,size=4M"
		if profile == MediaWindows {
			cfg["ostype"] = "win11"
			cfg["efidisk0"] = "disk:vm-500-disk-1,efitype=4m,pre-enrolled-keys=1,size=4M"
			cfg["tpmstate0"] = "disk:vm-500-disk-2,version=v2.0,size=4M"
		}
		if msg := mediaRestoreConflict(cfg, cfg); msg != "" {
			t.Fatal(msg)
		}
		if _, _, gb := RestoreDemandOver(0, 0, 20, cfg); gb != MediaStateGiB(profile) {
			t.Fatalf("delta %d", gb)
		}
		if _, _, gb := RestoreDemand(cfg, cfg); gb != 0 {
			t.Fatalf("double charge %d", gb)
		}
		if len(ParseDisks(cfg)) != 1 || len(diskIdentity(cfg)) != 1+MediaStateGiB(profile) {
			t.Fatalf("firmware is not a movable disk: %v", cfg)
		}
		for _, bad := range []string{"", cfg.Str("efidisk0") + ",pre-enrolled-keys=0", "disk:vm-500-disk-0,efitype=4m,size=4M", "disk:vm-500-disk-1,efitype=4m,size=2G"} {
			copy := maps.Clone(cfg)
			copy["efidisk0"] = bad
			if msg := mediaRestoreConflict(cfg, copy); msg == "" {
				t.Fatalf("accepted %s", bad)
			}
		}
		s := (&buildCluster{}).service(t, fakeRoutes{"GET /api2/json/nodes/pve1/storage/disk/content": say(`{"data":[{"vmid":500,"content":"images","volid":"disk:vm-500-disk-1","size":4194304},{"vmid":500,"content":"images","volid":"disk:vm-500-disk-2","size":4194304}]}`)})
		if err := s.verifyInstalledState(t.Context(), "pve1", 500, cfg); err != nil {
			t.Fatal(err)
		}
		if err := s.verifyInstalledState(t.Context(), "pve1", 501, cfg); err == nil {
			t.Fatal("foreign EFI owner")
		}
		srv := ServerData(ClusterResource{Tags: cfg.Str("tags")}, nil, nil)["server"].(map[string]any)
		if srv["source"].(map[string]any)["profile"] != profile {
			t.Fatal("profile lost")
		}
	}
}
