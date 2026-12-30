package pve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

func mediaLifecycleFake(t *testing.T, b *buildCluster, cfg VMConfig, running *bool, refuse bool) (*Service, *discFake) {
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
			if refuse {
				w.WriteHeader(403)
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
	s.FirewallLock = func(_ context.Context, key string, _, _ time.Duration) (func(), bool, error) {
		if key != "pve-rebuild-admission/provider/500" {
			t.Errorf("wrong lock %s", key)
		}
		return func() {}, true, nil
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
	s, f := mediaLifecycleFake(t, &buildCluster{}, cfg, &running, false)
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

func TestMediaInstallRollbackCleansOnlyCustomerDisc(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		b := &buildCluster{}
		cfg := mediaConfigFixture()
		running := true
		s, f := mediaLifecycleFake(t, b, cfg, &running, refuse)
		f.row.State = media.Deleting
		err := s.RollbackServerSnapshot(t.Context(), "p1", "500", "old", func(string) bool { return false }, func(context.Context, VMConfig, VMConfig) error { return nil })
		if refuse {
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

func TestMediaInstallClaimsSurviveUnknownAttach(t *testing.T) {
	cfg := mediaConfigFixture()
	running := false
	s, f := mediaLifecycleFake(t, &buildCluster{}, cfg, &running, true)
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
