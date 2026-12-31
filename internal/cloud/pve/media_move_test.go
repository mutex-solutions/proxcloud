package pve

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

// movePVE is a three-node cluster with one shared ISO store. Its fields change what the nodes answer.
type movePVE struct {
	cfg      VMConfig
	unquali  string // this node runs another build
	offline  string
	ha, zfs  bool
	job      string // replication target
	efiOwner int
	moved    []string
}

func (p *movePVE) answer(t *testing.T, r *http.Request) any {
	path, form := strings.TrimPrefix(r.URL.Path, "/api2/json"), url.Values{}
	if r.Method != http.MethodGet {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		form = r.PostForm
	}
	nodes := []string{"pve1", "pve2", "pve3"}
	disk := map[string]any{"storage": "disk", "type": "rbd", "content": "images", "shared": 1, "active": 1, "enabled": 1}
	if p.zfs {
		disk["type"], disk["shared"] = "zfspool", 0
	}
	iso := map[string]any{"storage": "media", "type": "nfs", "content": "iso", "shared": 1, "active": 1, "enabled": 1, "path": "/mnt/pve/media", "server": "192.0.2.9", "export": "/iso"}
	var node string
	for _, n := range nodes {
		if rest, ok := strings.CutPrefix(path, "/nodes/"+n); ok {
			node, path = n, "/node"+rest
		}
	}
	switch r.Method + " " + path {
	case "GET /storage":
		return []any{iso, disk}
	case "GET /nodes":
		var out []any
		for _, n := range nodes {
			state := "online"
			if n == p.offline {
				state = "offline"
			}
			out = append(out, map[string]any{"node": n, "status": state, "maxcpu": 32, "maxmem": int64(256) << 30})
		}
		return out
	case "GET /node/version":
		build := "fake"
		if node == p.unquali {
			build = "other"
		}
		return map[string]any{"version": "test", "release": "only", "repoid": build}
	case "GET /node/apt/versions":
		return json.RawMessage(strings.TrimSuffix(strings.TrimPrefix(mediaPackageRows, `{"data":`), "}"))
	case "GET /node/storage":
		return []any{iso, disk}
	case "GET /node/certificates/info":
		return []any{map[string]any{"filename": "pve-root-ca.pem", "fingerprint": strings.Repeat("a", 64)}}
	case "GET /node/storage/media/content":
		return []any{map[string]any{"volid": testDisc, "content": "iso", "size": 65536, "ctime": 1000}}
	case "GET /node/storage/disk/content":
		return []any{map[string]any{"volid": "disk:vm-500-disk-1", "content": "images", "size": 4 << 20, "vmid": p.efiOwner}}
	case "GET /cluster/resources":
		if r.URL.Query().Get("type") == "vm" {
			return []any{map[string]any{"type": "qemu", "vmid": 500, "node": "pve1", "name": "server", "status": "running", "pool": "tp-p1", "tags": p.cfg.Str("tags")}}
		}
		var out []any
		for _, n := range nodes {
			out = append(out, map[string]any{"type": "storage", "storage": "disk", "node": n, "status": "available", "maxdisk": int64(1) << 40, "disk": 0})
		}
		return out
	case "GET /cluster/ha/resources":
		if p.ha {
			return []any{map[string]any{"sid": "vm:500"}}
		}
		return []any{}
	case "GET /cluster/replication":
		if p.job != "" {
			return []any{map[string]any{"id": "500-0", "guest": 500, "target": p.job}}
		}
		return []any{}
	case "GET /node/qemu/500/config":
		return p.cfg
	case "GET /node/qemu/500/status/current":
		return map[string]any{"status": "stopped"}
	case "POST /node/qemu/500/config":
		for k := range form {
			if k != "delete" {
				p.cfg[k] = form.Get(k)
			}
		}
		for slot := range strings.SplitSeq(form.Get("delete"), ",") {
			delete(p.cfg, slot)
		}
		return buildUPID
	case "POST /node/qemu/500/migrate":
		p.moved = append(p.moved, form.Get("target"))
		return buildUPID
	case "GET /node/tasks/" + buildUPID + "/status":
		return map[string]any{"status": "stopped", "exitstatus": "OK"}
	}
	t.Errorf("unexpected request %s %s", r.Method, r.URL)
	return nil
}

func moveFake(t *testing.T, p *movePVE) (*Service, *discFake, *ClusterResource) {
	t.Helper()
	s, err := NewService(Config{APIURL: "https://fixture.invalid", TokenID: "t", Secret: "s"}, "provider", "tp-")
	if err != nil {
		t.Fatal(err)
	}
	s.C.http.Transport = observationRoundTrip(func(r *http.Request) (*http.Response, error) {
		body, err := json.Marshal(map[string]any{"data": p.answer(t, r)})
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body))), Header: make(http.Header), Request: r}, err
	})
	build := MediaBuild{"test", "only", "fake"}
	builds, hw := mediaQualifiedBuilds, mediaQualifiedHardware
	mediaQualifiedBuilds = map[MediaBuild]bool{build: true}
	mediaQualifiedHardware = map[MediaBuild]map[MediaHardware]bool{build: {{MediaBIOS, true}: true}}
	t.Cleanup(func() { mediaQualifiedBuilds, mediaQualifiedHardware = builds, hw })
	backing, err := s.C.MediaBacking(t.Context(), "pve1", "media")
	if err != nil {
		t.Fatal(err)
	}
	sum := strings.Repeat("a", 64)
	f := &discFake{row: media.Row{ID: testDiscID, ServiceID: "provider", ProjectID: "p1", State: media.Ready, Size: 65536, SHA256: sum, Volume: testDisc, ClusterKey: sum,
		UsedBy: []string{testServerID}, Attempts: []media.Attempt{{Name: "pc-" + testDiscID + "-1.iso", Node: "pve1", Storage: "media", Size: 65536, CTime: 1000, Backing: backing, Settled: true}}}}
	s.Media, s.MediaStore, s.MediaOpen, s.MediaProfiles = f, "media", func(context.Context) bool { return true }, MediaProfiles{BIOS: true}
	return s, f, &ClusterResource{VMID: 500, Node: "pve1", Pool: "tp-p1", Tags: p.cfg.Str("tags"), Name: "server", Status: "stopped", MaxCPU: 1, MaxMem: 1 << 30}
}

func heldLock(ctx context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
	return ctx, func() {}, true, nil
}

func attachedConfig() VMConfig {
	cfg := mediaConfigFixture()
	delete(cfg, "ide2")
	cfg["sata4"], cfg["boot"] = testDisc+",media=cdrom", "order=sata4;sata0"
	cfg["tags"] = addTag(cfg.Str("tags"), mediaAttachedTag)
	return cfg
}

// The move asks for its target alone, protection for every node HA can use.
func TestSharedMediaMovesAndFailsOverOnlyToQualifiedNodes(t *testing.T) {
	for _, tc := range []struct {
		name              string
		p                 movePVE
		closed, gone      bool
		migrate, failover bool
	}{
		{name: "all qualified", migrate: true, failover: true},
		{name: "target not qualified", p: movePVE{unquali: "pve2"}},
		{name: "another node not qualified", p: movePVE{unquali: "pve3"}, migrate: true},
		{name: "another node offline", p: movePVE{offline: "pve3"}, migrate: true},
		{name: "offer closed", closed: true},
		{name: "ISO replaced", gone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.p.cfg = attachedConfig()
			s, f, vm := moveFake(t, &tc.p)
			if tc.closed {
				s.MediaOpen = func(context.Context) bool { return false }
			}
			if tc.gone {
				f.row.Attempts[0].CTime++
			}
			s.FirewallLock = heldLock
			err := s.MigrateServer(t.Context(), 500, "pve2")
			if (err == nil) != tc.migrate || (len(tc.p.moved) == 1) != tc.migrate || err != nil && !strings.Contains(err.Error(), "Eject") {
				t.Fatalf("migrate: %v, moved %v", err, tc.p.moved)
			}
			_, shared, err := s.ProtectableDisks(t.Context(), vm, tc.p.cfg)
			if (err == nil && shared) != tc.failover {
				t.Fatalf("protection: shared=%v %v", shared, err)
			}
			// On local ZFS only the pair counts, so an unqualified node is passed over.
			tc.p.zfs = true
			target, _, err := s.protectionTarget(t.Context(), vm, tc.p.cfg, 10, 4)
			if usable := !tc.closed && !tc.gone; (err == nil) != usable || usable && (target == tc.p.unquali || target == tc.p.offline) {
				t.Fatalf("replica node %q: %v", target, err)
			}
		})
	}
}

func TestProtectedServerKeepsOnlyMediaEveryNodeCanOpen(t *testing.T) {
	attach := MediaChange{Action: "ATTACH_MEDIA", ServerID: testServerID, Slot: "sata4", MediaID: testDiscID}
	for _, tc := range []struct {
		name string
		p    movePVE
		ok   bool
	}{
		{"HA on shared storage", movePVE{ha: true}, true},
		{"HA with an unqualified node", movePVE{ha: true, unquali: "pve3"}, false},
		{"replication pair", movePVE{ha: true, job: "pve2", unquali: "pve3"}, true},
		{"replication to an unqualified node", movePVE{ha: true, job: "pve3", unquali: "pve3"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.p.cfg = mediaConfigFixture()
			s, _, vm := moveFake(t, &tc.p)
			err := s.reconcileMedia(t.Context(), "p1", vm, maps.Clone(tc.p.cfg), attach)
			if (err == nil) != tc.ok || (tc.p.cfg.Str("sata4") != "") != tc.ok || err != nil && !strings.Contains(err.Error(), "protection") {
				t.Fatalf("attach: %v, sata4=%q", err, tc.p.cfg.Str("sata4"))
			}
			// A rollback that brings the disc back keeps it on the same terms, and empties the slot otherwise.
			tc.p.cfg = attachedConfig()
			vm.Tags = tc.p.cfg.Str("tags")
			if err := s.beforeMediaStart(t.Context(), "p1", vm, true); err != nil || (tc.p.cfg.Str("sata4") != "") != tc.ok {
				t.Fatalf("recovery: %v, sata4=%q", err, tc.p.cfg.Str("sata4"))
			}
		})
	}
}

// After eject the firmware disks move with the server, as long as they are its own and lie where its disk lies.
func TestFirmwareStateMovesAfterEject(t *testing.T) {
	uefi := func() VMConfig {
		cfg := mediaConfigFixture()
		delete(cfg, "ide2")
		cfg["tags"] = addTag(cfg.Str("tags"), mediaUEFITag)
		cfg["bios"], cfg["efidisk0"] = "ovmf", "disk:vm-500-disk-1,efitype=4m,size=4M"
		return cfg
	}
	for _, tc := range []struct {
		name  string
		owner int
		root  string
		move  bool
		ha    bool
	}{
		{"own state", 500, "disk:vm-500-disk-0,size=20G", true, true},
		{"foreign state", 501, "disk:vm-500-disk-0,size=20G", false, false},
		{"state on another storage", 500, "elsewhere:vm-500-disk-0,size=20G", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &movePVE{cfg: uefi(), efiOwner: tc.owner}
			p.cfg["sata0"] = tc.root
			s, _, vm := moveFake(t, p)
			s.FirewallLock = heldLock
			if err := s.MigrateServer(t.Context(), 500, "pve2"); (err == nil) != tc.move || slices.Contains(p.moved, "pve2") != tc.move {
				t.Fatalf("migrate: %v %v", err, p.moved)
			}
			stores, shared, err := s.ProtectableDisks(t.Context(), vm, p.cfg)
			if (err == nil) != tc.ha || tc.ha && (!shared || !stores["disk"]) {
				t.Fatalf("protection: %v %v %v", stores, shared, err)
			}
		})
	}
	// The state counts as a disk: beside a root on local ZFS, an EFI disk elsewhere would be lost on a failover.
	p := &movePVE{cfg: uefi(), efiOwner: 500, zfs: true}
	s, _, vm := moveFake(t, p)
	if stores, shared, err := s.ProtectableDisks(t.Context(), vm, p.cfg); err != nil || shared || !stores["disk"] {
		t.Fatalf("ZFS: %v %v %v", stores, shared, err)
	}
	caps := ServerData(*vm, nil, nil)["server"].(map[string]any)
	mediaServerData(caps, ClusterResource{Tags: p.cfg.Str("tags")})
	if got := fmt.Sprint(caps["capabilities"].(map[string]any)["protect"], caps["capabilities"].(map[string]any)["createImage"]); !strings.Contains(got, "map[available:true] map[available:false") {
		t.Fatal(got)
	}
}

func TestServerRowOffersMovesWithSharedMedia(t *testing.T) {
	p := &movePVE{cfg: attachedConfig()}
	s, _, vm := moveFake(t, p)
	for _, store := range []string{"disk", "media"} { // zfspool here, then the NFS store
		p.zfs, s.MediaStore = true, store
		data := ServerData(*vm, nil, nil)
		s.StampMedia(t.Context(), *vm, data)
		caps := data["server"].(map[string]any)["capabilities"].(map[string]any)
		for _, action := range []string{"protect", "migrate"} {
			if caps[action].(map[string]any)["available"] != (store == "media") {
				t.Fatalf("%s with the ISO on %s: %v", action, store, caps)
			}
		}
		if caps["createImage"].(map[string]any)["available"] != false {
			t.Fatal("an image of a server with an ISO attached")
		}
	}
}
