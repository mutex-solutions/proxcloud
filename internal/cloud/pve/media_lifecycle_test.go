package pve

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

func mediaLifecycleFake(t *testing.T, b *buildCluster, cfg VMConfig, running *bool, refuse int) (*Service, *discFake) {
	t.Helper()
	task := say(fmt.Sprintf(`{"data":%q}`, buildUPID))
	get := func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": cfg})
	}
	s, f, _ := installFake(t, b, fakeRoutes{
		"GET /api2/json/cluster/ha/resources": say(`{"data":[]}`),
		"GET /api2/json/cluster/replication":  say(`{"data":[]}`),
		"GET /api2/json/nodes/pve1/tasks":     say(`{"data":[]}`),
		"GET " + mediaVM + "/config":          get,
		"GET " + mediaVM + "/status/current": func(w http.ResponseWriter, r *http.Request) {
			state := "stopped"
			if *running {
				state = "running"
			}
			fmt.Fprintf(w, `{"data":{"status":%q,"name":"server","tags":%q}}`, state, cfg.Str("tags"))
		},
		"POST " + mediaVM + "/config": func(w http.ResponseWriter, r *http.Request) {
			if refuse != 0 {
				w.WriteHeader(refuse)
				return
			}
			_ = r.ParseForm()
			if r.PostForm.Get("digest") != "current" || r.PostForm.Has("ide2") || *running {
				t.Errorf("unsafe write %v", r.PostForm)
			}
			for k := range r.PostForm {
				if k != "delete" {
					cfg[k] = r.PostForm.Get(k)
				}
			}
			for _, slot := range strings.Split(r.PostForm.Get("delete"), ",") {
				delete(cfg, slot)
			}
			task(w, r)
		},
		"GET " + mediaVM + "/snapshot":            say(`{"data":[{"name":"old"},{"name":"current","parent":"old"}]}`),
		"GET " + mediaVM + "/snapshot/old/config": get,
		"POST " + mediaVM + "/snapshot/old/rollback": func(w http.ResponseWriter, r *http.Request) {
			*running = false
			cfg["sata4"] = testDisc + ",media=cdrom"
			cfg["boot"] = "order=sata4;sata0"
			cfg["tags"] = addTag(cfg.Str("tags"), mediaAttachedTag)
			task(w, r)
		},
	})
	s.FirewallLock = func(ctx context.Context, key string, _, _ time.Duration) (context.Context, func(), bool, error) {
		if key != "pve-rebuild-admission/provider/500" {
			t.Errorf("wrong lock %s", key)
		}
		return ctx, func() {}, true, nil
	}
	return s, f
}

func mediaConfigFixture() VMConfig {
	return VMConfig{"name": "server", "tags": JoinTags(TagManaged, mediaServerPrefix+testServerID, mediaCompatibleTag), "digest": "current", "smbios1": "uuid=known-uuid", "boot": "order=sata0", "sata0": "disk:vm-500-disk-0,size=20G", "ide2": "seed:iso/" + testSeedName + ",media=cdrom"}
}

func TestMediaInstallLifecycle(t *testing.T) {
	ctx := t.Context()
	cfg := mediaConfigFixture()
	running := false
	s, f := mediaLifecycleFake(t, &buildCluster{}, cfg, &running, 0)
	f.row.UsedBy = nil
	change := func(action string) error {
		return s.ChangeMedia(ctx, "p1", "500", MediaChange{Action: action, ServerID: testServerID, Slot: "sata4", MediaID: testDiscID, Installed: true})
	}
	before := cfg.Str("tags")
	if err := s.ChangeMedia(ctx, "p1", "500", MediaChange{Action: "ATTACH_MEDIA", ServerID: testServerID, Slot: "sata4", MediaID: testDiscID, ExpectedUUID: "replaced"}); err == nil || len(f.row.UsedBy) != 0 {
		t.Fatal("accepted stale VM identity")
	}
	cfg["tags"] = addTag(before, tagProtected)
	if err := change("ATTACH_MEDIA"); err == nil || len(f.row.UsedBy) != 0 {
		t.Fatal("attached to protected VM")
	}
	cfg["tags"] = before
	if err := change("ATTACH_MEDIA"); err != nil {
		t.Fatal(err)
	}
	if err := change("BOOT_FROM_MEDIA"); err != nil {
		t.Fatal(err)
	}
	if len(f.row.UsedBy) != 1 || len(f.row.PendingAttach) != 0 || cfg.Str("boot") != "order=sata4;sata0" || bootSlot(cfg) != "sata0" {
		t.Fatalf("%v: %v", cfg, f.row.UsedBy)
	}
	if _, _, err := s.ProtectableDisks(ctx, &ClusterResource{}, cfg); err == nil {
		t.Fatal("allowed protection")
	}
	if err := s.MigrateServer(ctx, 500, "other"); err == nil || !strings.Contains(err.Error(), "Eject") {
		t.Fatalf("migration %v", err)
	}
	if _, err := s.CreateImage(ctx, "p1", "500", "image"); err == nil || !strings.Contains(err.Error(), "Eject") {
		t.Fatalf("image %v", err)
	}
	running = true
	if err := change("EJECT_MEDIA"); err == nil {
		t.Fatal("hot eject")
	}
	if err := s.SetPassword(ctx, "p1", "500", "u", "unused"); err == nil || !strings.Contains(err.Error(), "console") {
		t.Fatalf("agent guard %v", err)
	}
	running = false
	s.MediaOpen = func(context.Context) bool { return false }
	if _, err := s.PowerAction(ctx, "p1", "500", "START"); err == nil {
		t.Fatal("boot with closed offer")
	}
	if err := change("EJECT_MEDIA"); err != nil {
		t.Fatal(err)
	}
	if cfg.Str("sata4") != "" || len(f.row.UsedBy) != 0 || cfg.Str("boot") != "order=sata0" || cfg.Str("ide2") != mediaConfigFixture().Str("ide2") {
		t.Fatalf("eject %v claims %v", cfg, f.row.UsedBy)
	}
	if err := change("SET_GUEST_AGENT"); err != nil || cfg.Str("agent") != "1" {
		t.Fatalf("agent %v %v", err, cfg)
	}
}

// Exercise the qualification and configuration guards using a transport
// with no network fallback. The build tuple exists only in these tests.
func catalogMediaFake(t *testing.T, cfg VMConfig) (*Service, *discFake) {
	t.Helper()
	s, err := NewService(Config{APIURL: "https://fixture.invalid", TokenID: "test", Secret: "test"}, "provider", "tp-")
	if err != nil {
		t.Fatal(err)
	}
	build := MediaBuild{"test", "only", "fake"}
	builds, hw := mediaQualifiedBuilds, mediaQualifiedHardware
	mediaQualifiedBuilds = map[MediaBuild]bool{build: true}
	mediaQualifiedHardware = map[MediaBuild]map[MediaHardware]bool{build: {{MediaBIOS, true}: true, {MediaBIOS, false}: true}}
	t.Cleanup(func() { mediaQualifiedBuilds, mediaQualifiedHardware = builds, hw })
	sum := strings.Repeat("a", 64)
	s.C.http.Transport = observationRoundTrip(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.Method + " " + req.URL.Path {
		case "GET /api2/json/storage":
			body = `{"data":[{"storage":"media","content":"iso","type":"dir","nodes":"pve1","path":"/mnt/iso"}]}`
		case "GET /api2/json/nodes":
			body = `{"data":[{"node":"pve1","status":"online"}]}`
		case "GET /api2/json/nodes/pve1/version":
			body = `{"data":{"version":"test","release":"only","repoid":"fake"}}`
		case "GET /api2/json/nodes/pve1/apt/versions":
			body = mediaPackageRows
		case "GET /api2/json/nodes/pve1/storage":
			body = `{"data":[{"storage":"media","content":"iso","active":1,"enabled":1}]}`
		case "GET /api2/json/nodes/pve1/certificates/info":
			body = fmt.Sprintf(`{"data":[{"filename":"pve-root-ca.pem","fingerprint":%q}]}`, sum)
		case "GET /api2/json/nodes/pve1/storage/media/content":
			body = fmt.Sprintf(`{"data":[{"volid":%q,"content":"iso","size":65536,"ctime":1000}]}`, testDisc)
		case "GET /api2/json/cluster/ha/resources", "GET /api2/json/cluster/replication":
			body = `{"data":[]}`
		case "GET " + mediaVM + "/config":
			b, err := json.Marshal(map[string]any{"data": cfg})
			if err != nil {
				return nil, err
			}
			body = string(b)
		case "GET " + mediaVM + "/status/current":
			body = `{"data":{"status":"stopped"}}`
		case "POST " + mediaVM + "/config":
			if err := req.ParseForm(); err != nil || req.PostForm.Get("digest") != "current" || req.PostForm.Get("delete") != "sata4" {
				t.Fatalf("unexpected config write: %v %v", req.PostForm, err)
			}
			delete(cfg, "sata4")
			cfg["tags"], cfg["boot"] = req.PostForm.Get("tags"), req.PostForm.Get("boot")
			body = fmt.Sprintf(`{"data":%q}`, buildUPID)
		case "GET /api2/json/nodes/pve1/tasks/" + buildUPID + "/status":
			body = `{"data":{"status":"stopped","exitstatus":"OK"}}`
		default:
			return nil, fmt.Errorf("unexpected fixture request %s %s", req.Method, req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}, nil
	})
	backing, err := s.C.MediaBacking(t.Context(), "pve1", "media")
	if err != nil {
		t.Fatal(err)
	}
	f := &discFake{row: media.Row{ID: testDiscID, ServiceID: "provider", State: media.Ready, Size: 65536, SHA256: sum, Volume: testDisc, ClusterKey: sum,
		UsedBy: []string{testServerID}, Attempts: []media.Attempt{{Name: "pc-" + testDiscID + "-1.iso", Node: "pve1", Storage: "media", Size: 65536, CTime: 1000, Backing: backing, Settled: true}}}}
	s.Media, s.MediaStore, s.MediaOpen = f, "media", func(context.Context) bool { return true }
	s.MediaProfiles = MediaProfiles{BIOS: true}
	return s, f
}

func TestMediaCatalogPreservesVerifiedLegacyMountWithoutGrantingClaims(t *testing.T) {
	ctx := t.Context()
	cfg := mediaConfigFixture()
	s, f := catalogMediaFake(t, cfg)
	vm := &ClusterResource{VMID: 500, Node: "pve1", Tags: cfg.Str("tags"), Name: "server"}
	change := MediaChange{Action: "ATTACH_MEDIA", ServerID: testServerID, Slot: "sata4", MediaID: testDiscID}
	if err := s.reconcileMedia(ctx, "p1", vm, cfg, change); err == nil || cfg.Str("sata4") != "" {
		t.Fatal("attached a hidden catalog disc")
	}
	cfg["sata4"], cfg["boot"] = testDisc+",media=cdrom", "order=sata4;sata0"
	cfg["tags"] = addTag(cfg.Str("tags"), mediaAttachedTag)
	f.row.UsedBy = append(f.row.UsedBy, "another-project-server")
	claims := append([]string(nil), f.row.UsedBy...)
	vm.Tags = cfg.Str("tags")
	req := CreateServerReq{ProjectID: "p1", Name: "server", Storage: "disk", Install: &MediaInstall{Profile: MediaBIOS, Compatible: true,
		ServerID: testServerID, Discs: []InstallDisc{{ID: testDiscID, Volume: testDisc}}}}
	if err := s.installBootOK(ctx, req, vm.Node, vm.VMID, "known-uuid"); err != nil {
		t.Fatalf("resumed first boot cannot keep the exact mounted catalog disc: %v", err)
	}
	for _, recovery := range []bool{false, true} {
		if err := s.beforeMediaStart(ctx, "p1", vm, recovery); err != nil || cfg.Str("sata4") == "" || cfg.Str("boot") != "order=sata4;sata0" ||
			!reflect.DeepEqual(f.row.UsedBy, claims) {
			t.Fatalf("legacy mount changed: recovery=%v, cfg=%v, claims=%v, err=%v", recovery, cfg, f.row.UsedBy, err)
		}
	}
	cfg["boot"] = "order=sata0;sata4"
	if err := s.installBootOK(ctx, req, vm.Node, vm.VMID, "known-uuid"); err == nil {
		t.Fatal("first boot accepted with the blank disk before the installer")
	}
	cfg["boot"] = "order=sata4;sata0"
	f.row.UsedBy = []string{"only-another-server"}
	if err := s.installBootOK(ctx, req, vm.Node, vm.VMID, "known-uuid"); err == nil {
		t.Fatal("resumed installation boot used another server's claim")
	}
	if err := s.beforeMediaStart(ctx, "p1", vm, true); err == nil || cfg.Str("sata4") == "" || len(f.row.UsedBy) != 1 {
		t.Fatal("recovery repaired or claimed an unverified catalog reference")
	}
	f.row.UsedBy = append([]string(nil), claims...)
	change.Action = "EJECT_MEDIA"
	if err := s.reconcileMedia(ctx, "p1", vm, cfg, change); err != nil || cfg.Str("sata4") != "" || !reflect.DeepEqual(f.row.UsedBy, claims[1:]) {
		t.Fatalf("explicit eject did not release only its own claim: %v, cfg=%v, claims=%v", err, cfg, f.row.UsedBy)
	}
}

func TestMediaInstallRollbackCleansOnlyCustomerDisc(t *testing.T) {
	for _, refuse := range []int{0, 403} {
		b := &buildCluster{}
		cfg := mediaConfigFixture()
		running := true
		s, f := mediaLifecycleFake(t, b, cfg, &running, refuse)
		f.row.State = media.Deleting
		err := s.RollbackServerSnapshot(t.Context(), "p1", "500", "old", func(string) bool { return false }, func(context.Context, VMConfig, VMConfig) error { return nil })
		if refuse != 0 {
			if err == nil || b.started != 0 || len(f.row.UsedBy) != 1 {
				t.Fatalf("uncertain cleanup restarted or released: %v", err)
			}
		} else if err != nil || b.started != 1 || cfg.Str("sata4") != "" || cfg.Str("boot") != "order=sata0" || cfg.Str("ide2") != mediaConfigFixture().Str("ide2") || len(f.row.UsedBy) != 0 {
			t.Fatalf("err=%v starts=%d cfg=%v used=%v", err, b.started, cfg, f.row.UsedBy)
		}
	}
}

func TestMediaInstallRestoreCannotStartWithUnverifiedCD(t *testing.T) {
	b := newBackupCluster(t)
	b.s.Media = &discFake{}
	b.s.MediaStore = "media"
	b.afterCfg = fmt.Sprintf(`{"scsi0":"z:vm-101-disk-0,size=8G","net0":"virtio=AA:BB,bridge=v1,firewall=1","tags":"proxcloud;pc-iso-%s;pc-cd-attached","sata4":"%s,media=cdrom"}`, testServerID, testDisc)
	_, err := b.s.RestoreServerBackup(t.Context(), "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes)
	if err == nil || b.restored == nil || b.started != 0 {
		t.Fatalf("restore err=%v restored=%v starts=%d", err, b.restored, b.started)
	}
}

func TestRescueAttachRechecksStoppedBeforeClaim(t *testing.T) {
	cfg := mediaConfigFixture()
	cfg["tags"] = TagManaged
	running := true // started between admission and the final status read
	s, f := mediaLifecycleFake(t, &buildCluster{}, cfg, &running, 0)
	f.row.UsedBy = nil
	vm := &ClusterResource{Node: "pve1", VMID: 500}
	err := s.reconcileMedia(t.Context(), "p1", vm, cfg, MediaChange{Action: "ATTACH_MEDIA", ServerID: testServerID, Slot: "sata4", MediaID: testDiscID})
	if err == nil || !strings.Contains(err.Error(), "Stop the server") || f.row.HasClaims() || cfg.Str("sata4") != "" {
		t.Fatalf("failed precheck: err=%v claims=%v pending=%v", err, f.row.UsedBy, f.row.PendingAttach)
	}
}

func TestMediaInstallClaimsSurviveUnknownAttach(t *testing.T) {
	cfg := mediaConfigFixture()
	running := false
	s, f := mediaLifecycleFake(t, &buildCluster{}, cfg, &running, 502)
	f.row.UsedBy = nil
	err := s.ChangeMedia(t.Context(), "p1", "500", MediaChange{Action: "ATTACH_MEDIA", ServerID: testServerID, Slot: "sata4", MediaID: testDiscID})
	if err == nil || len(f.row.UsedBy) != 1 || f.row.PendingAttach[testServerID] == "" || cfg.Str("sata4") != "" {
		t.Fatalf("lost claim or changed config: %v %+v", err, cfg)
	}
	cfg["sata4"] = testDisc + ",media=disk"
	if err := refuseAttachedMedia(cfg); err == nil {
		t.Fatal("ambiguous drive allowed")
	}
}

// A refused attach reserves nothing. One without a clear answer keeps the disc until an eject reads the server without
// it, also on a server that never got the tag of a rescue disc, and also when the attach did land.
func TestMediaUnconfirmedAttachIsFreedByEject(t *testing.T) {
	installed := mediaConfigFixture().Str("tags")
	for _, tc := range []struct {
		name, tags string
		status     int
		landed     bool
	}{
		{"refused", installed, 403, false},
		{"unknown, installed from an ISO", installed, 502, false},
		{"unknown, another server", TagManaged, 502, false},
		{"unknown but landed", TagManaged, 502, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, running := mediaConfigFixture(), false
			cfg["tags"] = tc.tags
			s, f := mediaLifecycleFake(t, &buildCluster{}, cfg, &running, tc.status)
			f.row.UsedBy = nil
			change := MediaChange{Action: "ATTACH_MEDIA", ServerID: testServerID, Slot: "sata4", MediaID: testDiscID, ExpectedUUID: "known-uuid"}
			if err := s.ChangeMedia(t.Context(), "p1", "500", change); err == nil || f.row.HasClaims() == (tc.status == 403) {
				t.Fatalf("attach: %v, claims %v, pending %v", err, f.row.UsedBy, f.row.PendingAttach)
			}
			if tc.landed {
				cfg["sata4"], cfg["tags"] = testDisc+",media=cdrom", JoinTags(TagManaged, rescuePrefix+testServerID, mediaAttachedTag)
			}
			row := f.row
			s, f = mediaLifecycleFake(t, &buildCluster{}, cfg, &running, 0)
			f.row = row
			change = MediaChange{Action: "EJECT_MEDIA", ServerID: testServerID, ExpectedUUID: "known-uuid"}
			running = true
			if err := s.ChangeMedia(t.Context(), "p1", "500", change); err == nil || f.row.HasClaims() != row.HasClaims() {
				t.Fatalf("a running server freed the disc: %v", err)
			}
			running = false
			if err := s.ChangeMedia(t.Context(), "p1", "500", change); err != nil || f.row.HasClaims() || cfg.Str("sata4") != "" {
				t.Fatalf("eject: %v, claims %v, pending %v, config %v", err, f.row.UsedBy, f.row.PendingAttach, cfg)
			}
			if err := f.row.BeginDelete(); err != nil {
				t.Fatalf("the ISO cannot be deleted: %v", err)
			}
		})
	}
}

func TestMediaRebuildReason(t *testing.T) {
	for tags, want := range map[string]string{
		rescuePrefix + "0123456789abcdef01234567;" + mediaAttachedTag: "Eject the installation media first",
		mediaServerPrefix + "0123456789abcdef01234567":                "Use installation media to reinstall this server",
	} {
		server := map[string]any{"addresses": map[string]any{}}
		mediaServerData(server, ClusterResource{Tags: tags, Status: "stopped"})
		caps := server["capabilities"].(map[string]any)
		if got := caps["rebuild"].(map[string]any)["reason"]; got != want {
			t.Errorf("%s: %v, want %q", tags, got, want)
		}
	}
}
