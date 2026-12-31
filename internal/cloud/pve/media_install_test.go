package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

const testDiscID = "0123456789abcdef01234567"
const testDisc = "media:iso/pc-" + testDiscID + "-1.iso"
const testServerID = "abcdef0123456789abcdef01"
const mediaVM = "/api2/json/nodes/pve1/qemu/500"

type discFake struct {
	row  media.Row
	gone []string // builds whose claims were released
}

func (f *discFake) AttachIntent(ctx context.Context, service, owner, id, server, nonce string, begin bool) error {
	if _, err := f.Get(ctx, service, owner, id); err != nil {
		return err
	}
	return f.row.AttachIntent(server, nonce, begin)
}

func (f *discFake) BuildGone(_ context.Context, _, _, name string) error {
	f.gone = append(f.gone, name)
	return nil
}

func (f *discFake) BuildDiscs(context.Context, string, string) ([]media.Row, error) {
	return []media.Row{f.row}, nil
}

func (f *discFake) ReleaseExcept(ctx context.Context, service, project, server string, keep []string) error {
	if slices.Contains(keep, f.row.ID) {
		return nil
	}
	if f.row.ProjectID == "" {
		project = ""
	}
	return f.Claim(ctx, service, project, f.row.ID, server, false)
}

func (f *discFake) Get(_ context.Context, service, project, id string) (media.Row, error) {
	if service != f.row.ServiceID || project != f.row.ProjectID || id != f.row.ID {
		return media.Row{}, media.ErrNotFound
	}
	return f.row, nil
}
func (f *discFake) Claim(ctx context.Context, service, project, id, server string, add bool) error {
	if _, err := f.Get(ctx, service, project, id); err != nil {
		return err
	}
	if add {
		f.row.UsedBy = []string{server}
	} else {
		f.row.UsedBy = slices.DeleteFunc(f.row.UsedBy, func(s string) bool { return s == server })
	}
	return nil
}

func installFake(t *testing.T, b *buildCluster, routes fakeRoutes) (*Service, *discFake, CreateServerReq) {
	t.Helper()
	build := MediaBuild{"test", "only", "fake"}
	old := mediaQualifiedBuilds
	oldHardware := mediaQualifiedHardware
	mediaQualifiedHardware = map[MediaBuild]map[MediaHardware]bool{build: {{MediaBIOS, false}: true, {MediaBIOS, true}: true}}
	t.Cleanup(func() { mediaQualifiedHardware = oldHardware })
	mediaQualifiedBuilds = map[MediaBuild]bool{build: true}
	t.Cleanup(func() { mediaQualifiedBuilds = old })
	ca := strings.Repeat("a", 64)
	routes["GET /api2/json/storage"] = say(`{"data":[{"storage":"media","content":"iso","type":"dir","nodes":"pve1","path":"/mnt/iso"}]}`)
	routes["GET /api2/json/nodes"] = say(`{"data":[{"node":"pve1","status":"online"}]}`)
	routes["GET /api2/json/nodes/pve1/version"] = say(`{"data":{"version":"test","release":"only","repoid":"fake"}}`)
	routes["GET /api2/json/nodes/pve1/storage"] = say(`{"data":[{"storage":"media","content":"iso","active":1,"enabled":1},{"storage":"disk","content":"images","active":1,"enabled":1,"total":107374182400,"avail":75161927680}]}`)
	routes["GET /api2/json/nodes/pve1/certificates/info"] = say(fmt.Sprintf(`{"data":[{"filename":"pve-root-ca.pem","fingerprint":%q}]}`, ca))
	routes["GET /api2/json/nodes/pve1/storage/media/content"] = say(fmt.Sprintf(`{"data":[{"volid":%q,"content":"iso","size":65536,"ctime":1000}]}`, testDisc))
	s := b.service(t, routes)
	backing, err := s.C.MediaBacking(t.Context(), "pve1", "media")
	if err != nil {
		t.Fatal(err)
	}
	f := &discFake{row: media.Row{ID: testDiscID, ServiceID: "provider", ProjectID: "p1", State: media.Ready, Size: 65536, SHA256: ca, Volume: testDisc, ClusterKey: ca, UsedBy: []string{testServerID}, Attempts: []media.Attempt{{Name: "pc-" + testDiscID + "-1.iso", Node: "pve1", Storage: "media", Size: 65536, CTime: 1000, Backing: backing, Settled: true}}}}
	s.Media, s.ServiceID, s.MediaStore, s.MediaOpen = f, "provider", "media", func(context.Context) bool { return true }
	s.MediaProfiles = MediaProfiles{BIOS: true}
	req := buildReq
	req.TemplateVMID, req.TemplateNode, req.Storage, req.TargetNode, req.Bridge = 0, "", "disk", "pve1", "private"
	req.Install = &MediaInstall{Profile: "bios", ServerID: testServerID, Discs: []InstallDisc{{ID: testDiscID, Owner: "p1", Volume: testDisc}}}
	req.SourceOK = func(ctx context.Context) error { _, err := s.InstallNodes(ctx, "p1", "pve1", req.Install); return err }
	return s, f, req
}

func TestMediaInstallOwnershipAndClaim(t *testing.T) {
	s, f, r := installFake(t, &buildCluster{}, fakeRoutes{})
	if err := r.SourceOK(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*media.Row){func(r *media.Row) { r.ProjectID = "other" }, func(r *media.Row) { r.ServiceID = "other" }, func(r *media.Row) { r.State = media.Deleting }, func(r *media.Row) { r.UsedBy = nil }, func(r *media.Row) { r.ClusterKey = "other" }, func(r *media.Row) { r.Volume = "seed:iso/seed.iso" }} {
		old := f.row
		change(&f.row)
		if err := r.SourceOK(t.Context()); err == nil {
			t.Fatal("accepted mismatched row")
		}
		f.row = old
	}
	f.row.Attempts[0].CTime++
	if err := r.SourceOK(t.Context()); err == nil {
		t.Fatal("accepted replacement")
	}
	f.row.Attempts[0].CTime--
	mediaQualifiedBuilds = map[MediaBuild]bool{}
	if err := r.SourceOK(t.Context()); err == nil {
		t.Fatal("accepted unqualified node")
	}
	if _, err := s.InstallNodes(t.Context(), "p1", "", r.Install); err == nil {
		t.Fatal("unqualified placement")
	}
}

func TestMediaCatalogCannotBeSelectedForNewInstall(t *testing.T) {
	s, _ := catalogMediaFake(t, mediaConfigFixture())
	for _, project := range []string{"p1", "p2"} {
		m := &MediaInstall{Profile: MediaBIOS, Discs: []InstallDisc{{ID: testDiscID}}}
		if _, err := s.InstallNodes(t.Context(), project, "", m); err == nil {
			t.Fatalf("unapproved catalog accepted for %s", project)
		}
	}
}

func TestMediaInstallReadbackNeverUndoesNamedVM(t *testing.T) {
	b := &buildCluster{}
	cfg := VMConfig{"digest": "digest", "smbios1": "uuid=known-uuid", "scsi0": "disk:vm-500-disk-0,size=20G"}
	var recorded, published bool
	task := say(fmt.Sprintf(`{"data":%q}`, buildUPID))
	s, _, req := installFake(t, b, fakeRoutes{
		"GET /api2/json/cluster/ha/resources": say(`{"data":[]}`),
		"GET /api2/json/cluster/replication":  say(`{"data":[]}`),
		"POST /api2/json/nodes/pve1/qemu": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			cfg["name"] = r.PostForm.Get("name")
			if !IsBuildName(cfg.Str("name")) || r.PostForm.Get("scsi0") != "disk:20" || r.PostForm.Get("pool") != "tp-p1" || r.PostForm.Has("sata4") || r.PostForm.Has("start") {
				t.Errorf("blank: %v", r.PostForm)
			}
			task(w, r)
		},
		"GET " + mediaVM + "/config": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": cfg})
		},
		"POST " + mediaVM + "/config": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			if !recorded || r.PostForm.Has("name") && !published {
				t.Error("missing durable checkpoint")
			}
			for k := range r.PostForm {
				cfg[k] = r.PostForm.Get(k)
			}
			task(w, r)
		},
		"GET " + mediaVM + "/status/current": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) },
	})
	req.Cloned = func(_ context.Context, id int, uuid string) error {
		recorded = id == 500 && uuid == "known-uuid"
		return nil
	}
	req.Publish = func(context.Context) error { published = true; return nil }
	_, err := s.CreateServer(t.Context(), req)
	var left *VMLeftError
	if !errors.As(err, &left) || !published || b.started != 1 || b.deleted != 0 || b.stopped != 0 {
		t.Fatalf("err=%v, published=%v, started=%d deleted=%d stopped=%d", err, published, b.started, b.deleted, b.stopped)
	}
	if cfg.Str("agent") != "0" || cfg.Str("ide2") != "" || cfg.Str("sata4") != testDisc+",media=cdrom" || cfg.Str("boot") != "order=sata4;scsi0" || cfg.Str("ipconfig0") != "ip=dhcp" || cfg.Str("net0") != "virtio,bridge=private,firewall=1" {
		t.Fatalf("config: %v", cfg)
	}
}
