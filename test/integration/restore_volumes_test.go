//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// restoreSite is server 101 with the disks of vm, each written with its own volid's label (labels, by volid). The rows
// are two hours old and carry the labels as names, and a backup was taken an hour ago.
type restoreSite struct {
	t    *testing.T
	f    *rowsPVE
	repo *cloud.Repo
	ps   *pve.Service
	ids  map[string]string // label to row id, and "101" to the server's
	post func(path, body string) (int, string)
	// address is the sync's check of a restored server's public address (nil = none).
	address func(context.Context, *pve.Service, *pve.ClusterResource) error
}

func newRestoreSite(t *testing.T, vm, labels map[string]string) *restoreSite {
	t.Helper()
	f := &rowsPVE{backup: map[string]string{}, holds: maps.Clone(labels)}
	s := &restoreSite{t: t, f: f}
	repo, byDisk, post := rowsSite(t, f, map[int]map[string]string{101: vm})
	s.repo, s.post, s.ids, s.ps = repo, post, map[string]string{"101": byDisk["101"]}, f.service(t)
	for volid, label := range labels {
		if _, err := repo.DB().C("cloudResource").SetByID(t.Context(), byDisk[volid], pgdoc.M{"createdAt": time.Now().UTC().Add(-2 * time.Hour),
			"data.volume." + pve.VolumeLabel: label, "data.volume.name": label}, nil); err != nil {
			t.Fatal(err)
		}
		s.ids[label] = byDisk[volid]
	}
	f.takeBackup(time.Now().Add(-time.Hour))
	return s
}

func (s *restoreSite) restore(status int, message string) {
	s.t.Helper()
	code, body := s.post("/cloud/"+s.ids["101"]+"/action", `{"action":"RESTORE_BACKUP","data":{"id":"nas:backup/a"}}`)
	if code != status || !strings.Contains(body, message) {
		s.t.Fatalf("restore: %d %s, want %d with %q", code, body, status, message)
	}
}

func (s *restoreSite) sync() {
	s.t.Helper()
	services := externalservice.NewService(externalservice.NewRepo(s.repo.DB()), textcrypt.New("k"))
	job := syncjob.New(project.NewRepo(s.repo.DB()), services, s.repo, slog.Default()).
		WithProxmoxFactory(func(*externalservice.ExternalService) (*pve.Service, error) { return s.ps, nil }).
		WithStoppedServers(s.f.h.StartStoppedServers).
		WithRestoredAddresses(s.address)
	if _, _, err := job.RunWithResult(context.Background(), "svc"); err != nil {
		s.t.Fatal(err)
	}
}

// matched fails unless every volume's row is the one it had, is called what it was called and is on the disk that has
// its data, and no other row is there.
func (s *restoreSite) matched(when string) {
	s.t.Helper()
	rows, err := s.repo.FindByServiceProjectAndType(context.Background(), "svc", "p1", cloud.TypeVolume)
	if err != nil {
		s.t.Fatal(err)
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	rows = slices.DeleteFunc(rows, func(r cloud.CloudResource) bool {
		vol, _ := r.Data["volume"].(map[string]any)
		return fmt.Sprint(vol["vmid"]) != "101"
	})
	for _, r := range rows {
		vol, _ := r.Data["volume"].(map[string]any)
		has := s.f.holds[r.ExternalID]
		if vol["name"] != has || s.ids[has] != r.ID || r.RestoringSince != nil || !strings.HasPrefix(s.f.vms[101][fmt.Sprint(vol["slot"])], r.ExternalID) {
			s.t.Errorf("%s: row %s, named %v in slot %v, is on %s, which holds the data of %q (row %s)", when, r.ID, vol["name"], vol["slot"], r.ExternalID, has, s.ids[has])
		}
	}
	if len(rows) != len(s.ids)-1 {
		s.t.Errorf("%s: %d volume rows, want %d", when, len(rows), len(s.ids)-1)
	}
}

const rootDisk, oneDisk, twoDisk = "local-zfs:vm-101-disk-0", "local-zfs:vm-101-disk-1", "local-zfs:vm-101-disk-2"

func disksOf(v ...string) (vm, labels map[string]string) {
	vm, labels = map[string]string{"vmgenid": "11111111-2222-4222-8222-000000000000"}, map[string]string{}
	for i := 0; i < len(v); i += 3 {
		vm[v[i]], labels[v[i+1]] = v[i+1]+",size=10G", v[i+2]
	}
	return vm, labels
}

// Two volumes attached in the other order than they were made swap their disk names in a restore. The name a customer
// gave a volume stayed on the disk name, so it pointed to the other volume's data, and its delete destroyed that.
func TestRestoreKeepsEachVolumeOnItsData(t *testing.T) {
	for name, disks := range map[string][]string{
		"attached in the other order": {"scsi0", rootDisk, "root", "scsi1", twoDisk, "beta", "scsi2", oneDisk, "alpha"},
		"a slot above nine":           {"scsi0", rootDisk, "root", "scsi2", oneDisk, "alpha", "scsi10", twoDisk, "beta"},
		"three in a circle":           {"scsi0", twoDisk, "root", "scsi1", rootDisk, "alpha", "scsi2", oneDisk, "beta"},
		"a gap in the numbers":        {"scsi0", rootDisk, "root", "scsi2", twoDisk, "beta"},
	} {
		t.Run(name, func(t *testing.T) {
			vm, labels := disksOf(disks...)
			s := newRestoreSite(t, vm, labels)
			s.matched("before")
			s.restore(http.StatusOK, "")
			s.matched("after the restore")
			// The backup names the disks as they were called then. It is still a backup of these volumes.
			s.restore(http.StatusOK, "")
			s.matched("after the second restore of the same backup")
			s.f.takeBackup(time.Now().Add(2 * time.Second)) // later than the restore, which clocks compare by the second
			s.restore(http.StatusOK, "")
			s.matched("after the restore of a newer backup")
		})
	}
}

// A restore by an earlier version left the rows on their disk names and recorded nothing. The upgrade notes say to have the
// swapped names corrected and take a new backup, and to check the names again after a restore of a backup from before that.
// Without a correction, a restore of that older backup puts each name back on its own data.
func TestRenamedVolumesAfterARestoreByAnEarlierVersion(t *testing.T) {
	swapped := func(t *testing.T) *restoreSite {
		vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", twoDisk, "beta", "scsi2", oneDisk, "alpha")
		s := newRestoreSite(t, vm, labels)
		s.f.mu.Lock()
		s.f.restore()
		s.f.mu.Unlock()
		s.sync()
		return s
	}
	renamed := func(t *testing.T) *restoreSite {
		s := swapped(t)
		s.swapNames()
		s.matched("after the rename")
		return s
	}
	t.Run("the backup from before, names not corrected", func(t *testing.T) {
		s := swapped(t)
		s.restore(http.StatusOK, "")
		s.matched("after the restore of that backup")
	})
	t.Run("a new backup", func(t *testing.T) {
		s := renamed(t)
		s.f.takeBackup(time.Now())
		s.restore(http.StatusOK, "")
		s.matched("after the restore of the new backup")
	})
	t.Run("the backup from before", func(t *testing.T) {
		s := renamed(t)
		s.restore(http.StatusOK, "")
		s.swapNames()
		s.matched("after the second rename")
		s.restore(http.StatusOK, "")
		s.matched("after another restore of that backup")
	})
}

// swapNames renames alpha to beta and beta to alpha, as an operator does in the database: the portal has no such route.
func (s *restoreSite) swapNames() {
	s.t.Helper()
	s.ids["alpha"], s.ids["beta"] = s.ids["beta"], s.ids["alpha"]
	rows, err := s.repo.FindByServiceProjectAndType(s.t.Context(), "svc", "p1", cloud.TypeVolume)
	if err != nil {
		s.t.Fatal(err)
	}
	for i := range rows {
		for _, name := range []string{"alpha", "beta"} {
			if rows[i].ID != s.ids[name] {
				continue
			}
			if _, err := s.repo.SetVolumeName(s.t.Context(), &rows[i], pve.VolumeLabel, name); err != nil {
				s.t.Fatal(err)
			}
		}
	}
}

// A volume that only the backup has comes back as a new row. The next restore of that backup must know it. A backup from
// between that one and the restore does not hold it: what has its name there was another volume, deleted since.
func TestRestoreTwiceBringsBackADeletedVolume(t *testing.T) {
	for name, disks := range map[string][]string{
		"under another name":  {"scsi0", twoDisk, "root", "scsi1", rootDisk, "alpha"},
		"under the same name": {"scsi0", rootDisk, "root", "scsi1", oneDisk, "alpha"},
	} {
		t.Run(name, func(t *testing.T) {
			vm, labels := disksOf(disks...)
			s := newRestoreSite(t, vm, labels)
			s.f.mu.Lock()
			delete(s.f.vms[101], "scsi1")
			s.f.mu.Unlock()
			if err := s.repo.DeleteAndArchive(t.Context(), &cloud.CloudResource{ID: s.ids["alpha"], Type: cloud.TypeVolume, ServiceID: "svc", ProjectID: "p1", ExternalID: disks[4]}, time.Now().UTC().Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			s.restore(http.StatusOK, "")
			s.restore(http.StatusOK, "")
			s.f.mu.Lock()
			s.f.backupAt, s.f.backupHolds["scsi1"] = s.f.backupAt.Add(30*time.Minute), "beta"
			s.f.mu.Unlock()
			s.restore(http.StatusConflict, "is not in this backup and would be lost")
			s.f.mu.Lock()
			defer s.f.mu.Unlock()
			if id, _, _ := strings.Cut(s.f.vms[101]["scsi1"], ","); s.f.holds[id] != "alpha" {
				t.Fatalf("the volume's disk holds %q", s.f.holds[id])
			}
		})
	}
}

// For some seconds after a restore the cluster list shows the server's former name, and no disk can be listed. The row of a
// volume that only the backup has came with the next sync, without its date.
func TestRestoredVolumeIsThereWhileTheListLags(t *testing.T) {
	vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", oneDisk, "alpha")
	s := newRestoreSite(t, vm, labels)
	s.f.mu.Lock()
	delete(s.f.vms[101], "scsi1")
	s.f.restoreLag = 3
	s.f.mu.Unlock()
	if err := s.repo.DeleteAndArchive(t.Context(), &cloud.CloudResource{ID: s.ids["alpha"], Type: cloud.TypeVolume, ServiceID: "svc", ProjectID: "p1", ExternalID: oneDisk}, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	s.restore(http.StatusOK, "")
	rows, err := s.repo.FindByServiceProjectAndType(t.Context(), "svc", "p1", cloud.TypeVolume)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(rows, func(r cloud.CloudResource) bool { return r.ExternalID == oneDisk })
	if len(rows) != 2 || i < 0 || rows[i].DataSince == nil {
		t.Fatalf("volume rows after the restore: %+v", rows)
	}
}

// After a restore that lost the disks the server has no vmgenid, and the portal says to restore again. When nobody saw
// how that one ended, the disks the server has now say it.
func TestLostRetryAfterAFailedRestoreIsSettled(t *testing.T) {
	for _, genID := range []bool{true, false} {
		t.Run(fmt.Sprintf("vmgenid in the backup %v", genID), func(t *testing.T) {
			vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", oneDisk, "alpha")
			if !genID {
				delete(vm, "vmgenid")
			}
			s := newRestoreSite(t, vm, labels)
			s.f.mu.Lock()
			s.f.vms[101], s.f.holds, s.f.restoreLost = map[string]string{"memory": "128"}, map[string]string{}, true
			s.f.mu.Unlock()
			s.restore(http.StatusConflict, "does not know how the restore")
			s.sync()
			if held, err := s.repo.ServersWithVolumeRestore(t.Context(), "svc", "p1"); err != nil || len(held) != 1 {
				t.Fatalf("settled without an answer from Proxmox: %+v, %v", held, err)
			}
			s.f.mu.Lock()
			s.f.restoreLost = false
			s.f.mu.Unlock()
			s.sync()
			if held, err := s.repo.ServersWithVolumeRestore(t.Context(), "svc", "p1"); err != nil || len(held) != 0 {
				t.Fatalf("the record stays: %+v, %v", held, err)
			}
			s.sync() // a sync does not make a row under a name whose row went during its own run
			rows, err := s.repo.FindByServiceProjectAndType(t.Context(), "svc", "p1", cloud.TypeVolume)
			if err != nil || len(rows) != 2 || rows[0].RestoringSince != nil || rows[1].RestoringSince != nil {
				t.Fatalf("rows %+v, %v", rows, err)
			}
			s.f.takeBackup(time.Now().Add(2 * time.Second))
			s.restore(http.StatusOK, "")
		})
	}
}

// The sync that settles a retry nobody saw end checks the server's public address too, and until it has the record stays,
// which refuses every start.
func TestLostRetryWaitsForTheAddressCheck(t *testing.T) {
	vm, labels := disksOf("scsi0", rootDisk, "root")
	s := newRestoreSite(t, vm, labels)
	s.f.mu.Lock()
	s.f.vms[101], s.f.holds, s.f.restoreLost = map[string]string{"memory": "128"}, map[string]string{}, true
	s.f.mu.Unlock()
	s.restore(http.StatusConflict, "does not know how the restore")
	s.f.mu.Lock()
	s.f.restoreLost = false
	s.f.mu.Unlock()
	checked, answer := 0, errors.New("no answer")
	s.address = func(_ context.Context, _ *pve.Service, vm *pve.ClusterResource) error {
		if checked++; vm.VMID != 101 {
			t.Errorf("checked VM %d", vm.VMID)
		}
		return answer
	}
	for i, left := range []int{1, 0} {
		s.sync()
		if held, err := s.repo.ServersWithVolumeRestore(t.Context(), "svc", "p1"); err != nil || len(held) != left || checked != i+1 {
			t.Fatalf("sync %d: %d records, want %d, %d checks, %v", i, len(held), left, checked, err)
		}
		if code, body := s.post("/cloud/"+s.ids["101"]+"/action", `{"action":"START"}`); left == 1 && (code != http.StatusConflict || !strings.Contains(body, "not settled")) {
			t.Fatalf("start before the check: %d %s", code, body)
		}
		answer = nil
	}
}

// A restore that fails before Proxmox touches a disk leaves the server and its volumes as they were.
func TestFailedRestoreLeavesTheVolumes(t *testing.T) {
	vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", twoDisk, "beta", "scsi2", oneDisk, "alpha")
	s := newRestoreSite(t, vm, labels)
	s.f.restoreFails = true
	s.restore(http.StatusConflict, "failed before it changed anything")
	s.matched("after the failed restore")
}

// When nobody saw how a restore ended, the volumes are held: no detach, no other type, no delete, and no sync writes
// them. Once Proxmox answers again the server itself says that it was restored, and each row goes to its own disk.
func TestVolumesAreHeldWhileARestoreIsUnknown(t *testing.T) {
	vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", twoDisk, "beta", "scsi2", oneDisk, "alpha")
	s := newRestoreSite(t, vm, labels)
	s.f.restoreLost = true
	s.restore(http.StatusConflict, "does not know how the restore")
	held := func() {
		t.Helper()
		rows, err := s.repo.FindByServiceProjectAndType(t.Context(), "svc", "p1", cloud.TypeVolume)
		if err != nil || len(rows) != 3 {
			t.Fatalf("rows %+v, %v", rows, err)
		}
		for _, r := range rows {
			vol, _ := r.Data["volume"].(map[string]any)
			if r.RestoringSince == nil || s.ids[fmt.Sprint(vol["name"])] != r.ID || labels[r.ExternalID] != vol["name"] {
				t.Fatalf("a held row was written: %+v", r)
			}
		}
	}
	held()
	for _, body := range []string{`{"action":"DETACH","data":{}}`, `{"action":"EXTEND","data":{"size":20}}`, `{"action":"RETYPE","data":{"newType":"bulk"}}`} {
		if code, got := s.post("/cloud/"+s.ids["alpha"]+"/action", body); code != http.StatusConflict || !strings.Contains(got, "does not know yet which disk") {
			t.Fatalf("%s on a held volume: %d %s", body, code, got)
		}
	}
	if _, err := s.repo.SetVolumeName(t.Context(), &cloud.CloudResource{ID: s.ids["alpha"], ServiceID: "svc", ProjectID: "p1", ExternalID: oneDisk}, pve.VolumeLabel, "other"); err == nil {
		t.Fatal("a held volume got a new name")
	}
	s.sync()
	held()

	s.f.mu.Lock()
	s.f.restoreLost = false
	s.f.mu.Unlock()
	s.sync()
	s.matched("once the end is known")
	if again, err := s.repo.ServersWithVolumeRestore(t.Context(), "svc", "p1"); err != nil || len(again) != 0 {
		t.Fatalf("the record stays: %+v, %v", again, err)
	}
}

func TestConfirmedRestoreSettlesDisksWhileFirewallRepairRetries(t *testing.T) {
	for _, name := range []string{"volume UID", "no vmgenid"} {
		t.Run(name, func(t *testing.T) {
			vm, labels := disksOf("scsi0", rootDisk, "root")
			if name == "no vmgenid" {
				delete(vm, "vmgenid")
			}
			s := newRestoreSite(t, vm, labels)
			ctx, db := t.Context(), s.repo.DB()
			if name == "volume UID" {
				const uuid = "11111111-1111-4111-8111-000000000101"
				if _, err := db.C("cloudResource").SetByID(ctx, s.ids["101"], pgdoc.M{"data.pveUUID": uuid}, nil); err != nil {
					t.Fatal(err)
				}
				if _, err := db.C("cloudResource").SetByID(ctx, s.ids["root"], pgdoc.M{"uid": pgdoc.NewID(), "data.volume.pveUUID": uuid}, nil); err != nil {
					t.Fatal(err)
				}
			}
			trusted := pve.FirewallRule{Type: "group", Action: "gtrusted", Enable: 1}
			s.f.fwGroups = []string{trusted.Action}
			s.f.fw = &egVM{rules: []pve.FirewallRule{trusted}}
			s.f.backupFW, s.f.fwWriteFails = &egVM{}, true
			s.f.on = map[int]bool{101: true}
			s.restore(http.StatusConflict, "security groups could not be set")
			old, err := s.repo.FindByID(ctx, s.ids["root"])
			if err != nil || (name == "volume UID" && old != nil) || (name == "no vmgenid" && (old == nil || old.RestoringSince != nil)) {
				t.Fatalf("old volume row after confirmed restore: %+v, %v", old, err)
			}
			path := "/cloud/" + s.ids["101"] + "/action"
			if code, body := s.post(path, `{"action":"START"}`); code != http.StatusConflict || !strings.Contains(body, "backup restore is not settled") {
				t.Fatalf("start before repair: %d %s", code, body)
			}
			s.f.mu.Lock()
			if s.f.on[101] {
				t.Error("server restarted before firewall repair")
			}
			s.f.fwWriteFails = false
			s.f.mu.Unlock()
			s.sync()
			if code, body := s.post(path, `{"action":"START"}`); code != http.StatusOK {
				t.Fatalf("start after repair: %d %s", code, body)
			}
			s.f.mu.Lock()
			defer s.f.mu.Unlock()
			if s.f.startFW == nil || !slices.Equal(s.f.startFW.rules, []pve.FirewallRule{trusted}) {
				t.Fatalf("start saw wrong firewall: %+v", s.f.startFW)
			}
		})
	}
}

func TestUnsettledRestoreDoesNotReinstateProtection(t *testing.T) {
	vm, labels := disksOf("scsi0", "nas:vm-101-disk-0", "root")
	vm["tags"] = "proxcloud;pc-protected;pc-p-1794000000"
	s := newRestoreSite(t, vm, labels)
	s.f.mu.Lock()
	s.f.sharedStorage, s.f.restoreLost = true, true
	s.f.vms[101]["tags"] = "proxcloud"
	s.f.mu.Unlock()
	s.restore(http.StatusConflict, "does not know how the restore")
	path := "/cloud/" + s.ids["101"] + "/action"
	if code, body := s.post(path, `{"action":"ENABLE_PROTECTION"}`); code != http.StatusConflict || !strings.Contains(body, "backup restore is not settled") {
		t.Fatalf("enable protection before repair: %d %s", code, body)
	}
	if code, body := s.post(path, `{"action":"GET_PROTECTION"}`); code != http.StatusOK || !strings.Contains(body, `"protection":null`) {
		t.Fatalf("read protection before repair: %d %s", code, body)
	}
	s.sync()
	s.f.mu.Lock()
	s.f.restoreLost = false
	s.f.mu.Unlock()
	s.sync()
	s.f.mu.Lock()
	on, tags := s.f.haState != "", s.f.vms[101]["tags"]
	s.f.mu.Unlock()
	if on || tags != "proxcloud" {
		t.Fatalf("restore reinstated protection: HA=%v tags=%q", on, tags)
	}
	server, err := s.repo.FindByID(t.Context(), s.ids["101"])
	if err != nil || server == nil {
		t.Fatalf("server row: %+v, %v", server, err)
	}
	if pending, err := s.repo.PendingVolumeRestore(t.Context(), server); err != nil || pending != nil {
		t.Fatalf("the record stays: %+v, %v", pending, err)
	}
	if data, _ := server.Data["server"].(map[string]any); data["protection"] != nil {
		t.Fatalf("restored protection was put on the billing row: %+v", data["protection"])
	}
}

// The task ended well and then Proxmox did not answer for the config: the old volumes end, and the sync needs no vmgenid.
func TestConfirmedRestoreOutlivesAnUnreadConfig(t *testing.T) {
	for _, uid := range []bool{true, false} {
		t.Run(fmt.Sprintf("volume UID %v", uid), func(t *testing.T) {
			vm, labels := disksOf("scsi0", rootDisk, "root")
			delete(vm, "vmgenid")
			s := newRestoreSite(t, vm, labels)
			if uid {
				const uuid = "11111111-1111-4111-8111-000000000101"
				for id, set := range map[string]pgdoc.M{s.ids["101"]: {"data.pveUUID": uuid}, s.ids["root"]: {"uid": pgdoc.NewID(), "data.volume.pveUUID": uuid}} {
					if _, err := s.repo.DB().C("cloudResource").SetByID(t.Context(), id, set, nil); err != nil {
						t.Fatal(err)
					}
				}
			}
			s.f.unreadAfter = 2 // the outbound policy reads it first, then the restore's end
			s.restore(http.StatusConflict, "outbound filter could not be set")
			s.f.mu.Lock()
			if s.f.unread != 0 {
				t.Errorf("%d reads of the config did not fail", s.f.unread)
			}
			s.f.mu.Unlock()
			old, err := s.repo.FindByID(t.Context(), s.ids["root"])
			if err != nil || (old == nil) != uid {
				t.Fatalf("the old volume's row: %+v, %v", old, err)
			}
			s.sync()
			if held, err := s.repo.ServersWithVolumeRestore(t.Context(), "svc", "p1"); err != nil || len(held) != 0 {
				t.Fatalf("the record stays: %+v, %v", held, err)
			}
			if !uid {
				s.matched("after the sync")
			}
		})
	}
}

// A restore that fails half-way leaves the archive's firewall file on a VM without disks. The retry still gives the server
// the groups it had before the first one, and nothing is written to the VM by the sync in between.
func TestRetryOfAFailedRestoreKeepsTheGroups(t *testing.T) {
	for _, lost := range []bool{true, false} {
		t.Run(fmt.Sprintf("interrupted %v", lost), func(t *testing.T) {
			vm, labels := disksOf("scsi0", rootDisk, "root")
			s := newRestoreSite(t, vm, labels)
			own := pve.FirewallRule{Type: "group", Action: "gtrusted", Enable: 1}
			archived := pve.FirewallRule{Type: "group", Action: "garchive", Enable: 1}
			s.f.fwGroups = []string{own.Action, archived.Action}
			s.f.fw, s.f.backupFW = &egVM{rules: []pve.FirewallRule{own}}, &egVM{rules: []pve.FirewallRule{archived}}
			s.f.on, s.f.restoreCuts, s.f.restoreLost, s.f.fwWriteFails = map[int]bool{101: true}, true, lost, true
			if lost {
				s.restore(http.StatusConflict, "does not know how the restore")
			} else {
				s.restore(http.StatusConflict, "its disks are gone")
			}
			s.f.mu.Lock()
			s.f.restoreLost, s.f.fwWriteFails, s.f.writes = false, false, nil
			s.f.mu.Unlock()
			s.sync()
			s.sync()
			s.f.mu.Lock()
			if len(s.f.writes) != 0 || s.f.on[101] {
				t.Errorf("the sync changed a VM without disks: %v", s.f.writes)
			}
			s.f.mu.Unlock()
			if code, body := s.post("/cloud/"+s.ids["101"]+"/action", `{"action":"START"}`); code != http.StatusConflict || !strings.Contains(body, "Restore a backup again") {
				t.Fatalf("start without disks: %d %s", code, body)
			}
			// A retry that Proxmox ends the same way loses nothing either.
			s.restore(http.StatusConflict, "its disks are gone")
			s.f.mu.Lock()
			s.f.restoreCuts, s.f.fw = false, s.f.backupFW.fwCopy()
			s.f.mu.Unlock()
			s.restore(http.StatusOK, "")
			s.f.mu.Lock()
			got := slices.Clone(s.f.fw.rules)
			s.f.mu.Unlock()
			if !slices.Equal(got, []pve.FirewallRule{own}) {
				t.Fatalf("after the retry the rules are %+v, want %+v", got, own)
			}
			if held, err := s.repo.ServersWithVolumeRestore(t.Context(), "svc", "p1"); err != nil || len(held) != 0 {
				t.Fatalf("the record stays: %+v, %v", held, err)
			}
		})
	}
}

// An enable on shared storage that ended after the tag left no HA resource. A stop of that server, and the syncs after it,
// put it under HA without starting it.
func TestStopKeepsAServerOffWhoseProtectionIsHalfDone(t *testing.T) {
	vm, labels := disksOf("scsi0", "nas:vm-101-disk-0", "root")
	vm["tags"] = "proxcloud;pc-protected"
	s := newRestoreSite(t, vm, labels)
	s.f.sharedStorage = true
	if code, body := s.post("/cloud/"+s.ids["101"]+"/action", `{"action":"STOP"}`); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	s.sync()
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if s.f.on[101] || s.f.haState != "stopped" {
		t.Fatalf("after the stop: runs %v, HA state %q", s.f.on[101], s.f.haState)
	}
}

// A running server whose restore no request saw end is started by the sync, once the restore is settled and no action holds
// the server. One that the customer stopped or started meanwhile is theirs.
func TestServerRunsAgainAfterALostRestore(t *testing.T) {
	for _, power := range []string{"", "STOP"} {
		t.Run("then "+power, func(t *testing.T) {
			vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", oneDisk, "alpha")
			s := newRestoreSite(t, vm, labels)
			db, locks := s.repo.DB(), lock.New(s.repo.DB())
			jobs := durablejobs.New(db)
			if err := jobs.Ensure(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := s.f.h.SetServerJobs(t.Context(), jobs, db); err != nil {
				t.Fatal(err)
			}
			s.f.h.SetSDNLock(locks)
			on := func() bool {
				s.f.mu.Lock()
				defer s.f.mu.Unlock()
				return s.f.on[101]
			}
			first := pve.FirewallRule{Type: "group", Action: "gtrusted", Enable: 1}
			second := pve.FirewallRule{Type: "group", Action: "gappteam", Enable: 1}
			archived := pve.FirewallRule{Type: "group", Action: "garchive", Enable: 1}
			local := pve.FirewallRule{Type: "in", Action: "DROP", Enable: 1}
			s.f.fwGroups = []string{first.Action, second.Action, archived.Action}
			s.f.fw = &egVM{rules: []pve.FirewallRule{first, second}}
			s.f.backupFW = &egVM{rules: []pve.FirewallRule{second, archived, local}}
			s.f.on, s.f.restoreLost = map[int]bool{101: true}, true
			s.restore(http.StatusConflict, "does not know how the restore")
			// The API stopped before its final firewall repair. The archive's rules are still on the VM.
			s.f.mu.Lock()
			s.f.fw = s.f.backupFW.fwCopy()
			s.f.mu.Unlock()
			s.sync()
			if on() {
				t.Fatal("started while the end of the restore is unknown")
			}
			if power != "" {
				// Before the upgrade, only startAgain had the rules. The server row still identifies the VM.
				if _, err := db.C("cloudResource").SetByID(t.Context(), s.ids["101"], pgdoc.M{"data.pveUUID": "11111111-1111-4111-8111-000000000101"}, []string{"volumeRestore.groups", "volumeRestore.vmUUID"}); err != nil {
					t.Fatal(err)
				}
				path := "/cloud/" + s.ids["101"] + "/action"
				body := `{"action":"` + power + `"}`
				release, held, err := locks.Hold(t.Context(), "pve-rebuild-admission/svc/101", time.Minute, 0)
				if err != nil || !held {
					t.Fatalf("recovery admission: %v %v", held, err)
				}
				code, reply := s.post(path, body)
				release()
				if code != http.StatusConflict {
					t.Fatalf("%s while recovery has admission: %d %s", power, code, reply)
				}
				if code, reply := s.post(path, body); code != http.StatusOK {
					t.Fatalf("%s after recovery releases admission: %d %s", power, code, reply)
				}
			}
			s.f.mu.Lock()
			s.f.restoreLost = false
			s.f.mu.Unlock()
			release, held, err := locks.Hold(t.Context(), "pve-rebuild-admission/svc/101", time.Minute, 0)
			if err != nil || !held {
				t.Fatalf("admission: %v, %v", held, err)
			}
			s.sync()
			release()
			if on() {
				t.Fatal("started while another action holds the server")
			}
			s.sync()
			if on() != (power == "") {
				t.Fatalf("after the sync the server runs: %v", on())
			}
			s.f.mu.Lock()
			got := slices.Clone(s.f.fw.rules)
			s.f.mu.Unlock()
			if want := []pve.FirewallRule{first, second, local}; !slices.Equal(got, want) {
				t.Fatalf("after the sync the firewall rules are %+v, want %+v", got, want)
			}
			if left, err := s.repo.ServersToStartAgain(t.Context(), "svc", "p1"); err != nil || len(left) != 0 {
				t.Fatalf("the record stays: %+v, %v", left, err)
			}
			if power == "STOP" {
				if code, reply := s.post("/cloud/"+s.ids["101"]+"/action", `{"action":"START"}`); code != http.StatusOK || !on() {
					t.Fatalf("manual start after repair: %d %s", code, reply)
				}
			}
		})
	}
}

// failOnce is the job store whose first Enqueue fails.
type failOnce struct {
	*durablejobs.Store
	failed bool
}

func (q *failOnce) Enqueue(ctx context.Context, kind, key string, payload []byte, maxAttempts int) (string, error) {
	if !q.failed {
		q.failed = true
		return "", errors.New("no database")
	}
	return q.Store.Enqueue(ctx, kind, key, payload, maxAttempts)
}

// The record of a start ends only together with the job that follows the start: without one a failed start would leave the
// server off, with no reason on its row and no later try.
func TestStartAgainStaysUntilItsTaskIsFollowed(t *testing.T) {
	for _, started := range []bool{true, false} {
		t.Run(fmt.Sprintf("first start worked: %v", started), func(t *testing.T) {
			vm, labels := disksOf("scsi0", rootDisk, "root")
			s := newRestoreSite(t, vm, labels)
			ctx, db := t.Context(), s.repo.DB()
			jobs := durablejobs.New(db)
			if err := jobs.Ensure(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.f.h.SetServerJobs(ctx, jobs, db); err != nil {
				t.Fatal(err)
			}
			s.f.h.SetSDNLock(lock.New(db))
			s.f.h.SetServerPowerJobs(&failOnce{Store: jobs})
			row, err := s.repo.FindByID(ctx, s.ids["101"])
			if err != nil {
				t.Fatal(err)
			}
			if err := s.repo.SetStartAgain(ctx, row, &cloud.StartAgain{}); err != nil {
				t.Fatal(err)
			}
			pass := func() error {
				return s.f.h.StartStoppedServers(ctx, s.ps, &externalservice.ExternalService{ID: "svc"}, "p1")
			}
			left := func(want int) {
				t.Helper()
				if rows, err := s.repo.ServersToStartAgain(ctx, "svc", "p1"); err != nil || len(rows) != want {
					t.Fatalf("%d records, %v; want %d", len(rows), err, want)
				}
			}
			if err := pass(); err == nil {
				t.Fatal("a start that nothing follows is no error")
			}
			left(1)
			s.f.mu.Lock()
			s.f.on[101] = started
			s.f.mu.Unlock()
			if err := pass(); err != nil {
				t.Fatal(err)
			}
			left(0)
			var queued int
			if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM durable_job WHERE kind=$1`, durablejobs.ServerPower).Scan(&queued); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]int{true: 0, false: 1}[started]; queued != want {
				t.Fatalf("%d jobs follow a start, want %d", queued, want)
			}
		})
	}
}

// newUIDSite is a restoreSite of a service that issues volume UIDs. Its two volumes have none yet.
func newUIDSite(t *testing.T) *restoreSite {
	t.Helper()
	vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", oneDisk, "alpha")
	s := newRestoreSite(t, vm, labels)
	s.ps.VolumeIdentity = true
	s.f.h.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) { return s.ps, nil })
	const id = "11111111-1111-4111-8111-000000000101"
	for label, row := range s.ids {
		set := pgdoc.M{"data.volume.pveUUID": id}
		if label == "101" {
			set = pgdoc.M{"data.pveUUID": id}
		}
		if _, err := s.repo.DB().C("cloudResource").SetByID(t.Context(), row, set, nil); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// A service that issues volume UIDs restores a server whose volumes have none yet as any other service does.
func TestRestoreOfVolumesWithoutAUID(t *testing.T) {
	s := newUIDSite(t)
	s.restore(http.StatusOK, "")
	rows, err := s.repo.FindByServiceProjectAndType(t.Context(), "svc", "p1", cloud.TypeVolume)
	if err != nil || len(rows) != 2 {
		t.Fatalf("%d volume rows, %v", len(rows), err)
	}
	for _, r := range rows {
		if r.MovingSince != nil || r.RestoringSince != nil {
			t.Errorf("%s is still held: moving %v, restoring %v", r.ID, r.MovingSince, r.RestoringSince)
		}
	}
}

// A volume that gets its first UID while the restore begins is a volume with a UID: the restored disk does not get it.
func TestRestoreWhileAVolumeGetsItsUID(t *testing.T) {
	s := newUIDSite(t)
	ctx, db := t.Context(), s.repo.DB()
	if err := s.repo.EnsureVolumeIdentities(ctx); err != nil {
		t.Fatal(err)
	}
	row, err := s.repo.FindByID(ctx, s.ids["alpha"])
	if err != nil {
		t.Fatal(err)
	}
	fresh := *row
	fresh.VerifiedVolume = true
	var got *cloud.CloudResource
	answer := make(chan string, 1)
	if err := db.WithTx(ctx, func(tc context.Context) error {
		if got, err = s.repo.TouchVolumeUID(tc, row, &fresh); err != nil {
			return err
		}
		go func() {
			code, body := s.post("/cloud/"+s.ids["101"]+"/action", `{"action":"RESTORE_BACKUP","data":{"id":"nas:backup/a"}}`)
			answer <- fmt.Sprint(code, " ", body)
		}()
		for n, end := 0, time.Now().Add(20*time.Second); n == 0; time.Sleep(10 * time.Millisecond) {
			if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&n); err != nil || time.Now().After(end) {
				return fmt.Errorf("the restore does not wait for the row: %v", err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if a := <-answer; !strings.HasPrefix(a, "200 ") {
		t.Fatal(a)
	}
	rows, err := s.repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.UID == got.UID || r.ID == got.ID {
			t.Errorf("the restored disk %s has the row %s with UID %q of the one before", r.ExternalID, r.ID, r.UID)
		}
	}
	if n, err := db.C("cloudResourceHistory").Count(ctx, pgdoc.M{"uid": got.UID}); err != nil || n != 1 {
		t.Errorf("%d ended rows with the UID, %v; want 1", n, err)
	}
}

// A restore that is known to have failed holds no volume with a UID: one that changed nothing leaves each as it was, one
// that lost the disks ends it. The next restore works either way.
func TestRestoreAfterAFailedOneOfVolumesWithAUID(t *testing.T) {
	for _, cut := range []bool{false, true} {
		t.Run(fmt.Sprintf("disks lost %v", cut), func(t *testing.T) {
			s := newUIDSite(t)
			ctx := t.Context()
			if err := s.repo.EnsureVolumeIdentities(ctx); err != nil {
				t.Fatal(err)
			}
			row, err := s.repo.FindByID(ctx, s.ids["alpha"]) // "root" stays without one
			if err != nil {
				t.Fatal(err)
			}
			fresh := *row
			fresh.VerifiedVolume = true
			had, err := s.repo.TouchVolumeUID(ctx, row, &fresh)
			if err != nil {
				t.Fatal(err)
			}
			ended := func(want int64) {
				t.Helper()
				if n, err := s.repo.DB().C("cloudResourceHistory").Count(ctx, pgdoc.M{"uid": had.UID}); err != nil || int64(n) != want {
					t.Fatalf("%d ended rows with the UID, %v; want %d", n, err, want)
				}
			}
			s.f.restoreFails, s.f.restoreCuts = !cut, cut
			if cut {
				s.f.fw, s.f.backupFW = &egVM{}, &egVM{}
				s.restore(http.StatusConflict, "its disks are gone")
				ended(1)
			} else {
				s.restore(http.StatusConflict, "failed before it changed anything")
				s.matched("after the failed restore")
				now, err := s.repo.FindByID(ctx, had.ID)
				if err != nil || now == nil || now.UID != had.UID || now.VolumeBillingID != had.VolumeBillingID || now.MovingSince != nil {
					t.Fatalf("the volume after the failed restore: %+v, %v", now, err)
				}
				ended(0)
			}
			s.f.mu.Lock()
			s.f.restoreFails, s.f.restoreCuts = false, false
			s.f.mu.Unlock()
			s.restore(http.StatusOK, "")
			ended(1)
			rows, err := s.repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume)
			if err != nil || len(rows) != 2 {
				t.Fatalf("%d volume rows, %v", len(rows), err)
			}
			for _, r := range rows {
				if r.UID == had.UID || r.MovingSince != nil || r.RestoringSince != nil {
					t.Errorf("after the restore: %+v", r)
				}
			}
		})
	}
}

// A disk of a tenant's Kubernetes cluster is its PersistentVolume's: no action of the portal may detach, grow or move it.
func TestActionsLeaveADiskOfAClusterAlone(t *testing.T) {
	vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", oneDisk, "alpha")
	s := newRestoreSite(t, vm, labels)
	if _, err := s.repo.DB().C("cloudResource").SetByID(t.Context(), s.ids["alpha"], pgdoc.M{"data.volume.k8sCluster": "pc-c-1"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"action":"DETACH","data":{}}`, `{"action":"EXTEND","data":{"size":20}}`, `{"action":"RETYPE","data":{"newType":"bulk"}}`, `{"action":"ATTACH","data":{"serverId":"101"}}`} {
		if code, got := s.post("/cloud/"+s.ids["alpha"]+"/action", body); code != http.StatusConflict || !strings.Contains(got, "belongs to Kubernetes cluster pc-c-1") {
			t.Errorf("%s: %d %s", body, code, got)
		}
	}
}
