//go:build integration

package integration

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func movedSite(t *testing.T, disks ...string) *restoreSite {
	t.Helper()
	vm, labels := disksOf(disks...)
	return newRestoreSite(t, vm, labels)
}

var crossedDisks = []string{"scsi0", rootDisk, "root", "scsi1", twoDisk, "beta", "scsi2", oneDisk, "alpha"}

// migrate is a move in Proxmox itself: the portal is not told.
func (s *restoreSite) migrate(to string) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	s.f.migrate(to)
}

// written has the rows of these volumes last written so long ago.
func (s *restoreSite) written(ago time.Duration, labels ...string) {
	s.t.Helper()
	for _, label := range labels {
		if _, err := s.repo.DB().C("cloudResource").SetByID(s.t.Context(), s.ids[label], pgdoc.M{"updatedAt": time.Now().UTC().Add(-ago)}, nil); err != nil {
			s.t.Fatal(err)
		}
	}
}

// migratedAgo is migrate at an earlier time.
func (s *restoreSite) migratedAgo(to string, ago time.Duration) {
	s.migrate(to)
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	s.f.left[len(s.f.left)-1].at = time.Now().Add(-ago)
}

func (s *restoreSite) act(label, body string) (int, string) {
	return s.post("/cloud/"+s.ids[label]+"/action", body)
}

// left are the labels of the data that VM 101 still has.
func (s *restoreSite) left() string {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	out := ""
	for _, slot := range []string{"scsi0", "scsi1", "scsi2", "scsi10", "unused0"} {
		if v := s.f.vms[101][slot]; v != "" {
			id, _, _ := strings.Cut(v, ",")
			out += slot + "=" + s.f.holds[id] + " "
		}
	}
	return strings.TrimSpace(out)
}

// destroy detaches and deletes a volume, as a customer does.
func (s *restoreSite) destroy(label string) {
	s.t.Helper()
	if code, body := s.act(label, `{"action":"DETACH","data":{}}`); code != http.StatusOK {
		s.t.Fatalf("detach %s: %d %s", label, code, body)
	}
	if code, body := s.post("/cloud/"+s.ids[label], ""); code >= 300 {
		s.t.Fatalf("delete %s: %d %s", label, code, body)
	}
}

// A move to another node renames local disks in the order of their slots. Two volumes that were attached in the other
// order than they were made then had each other's name, and a delete of one destroyed the other.
func TestMoveKeepsEachVolumeOnItsData(t *testing.T) {
	moves := map[string]func(s *restoreSite){
		"through the portal": func(s *restoreSite) {
			if err := s.ps.MigrateServer(s.t.Context(), 101, "pve2"); err != nil {
				s.t.Fatal(err)
			}
		},
		"in Proxmox, then a sync": func(s *restoreSite) { s.migrate("pve2"); s.sync() },
		"through the portal, whose API ends on the way": func(s *restoreSite) {
			s.f.taskFails = true
			if err := s.ps.MigrateServer(s.t.Context(), 101, "pve2"); err == nil {
				s.t.Fatal("the move was not cut")
			}
			s.f.taskFails = false
			s.sync()
		},
	}
	for how, move := range moves {
		for name, disks := range map[string][]string{
			"attached in the other order": crossedDisks,
			"three in a circle":           {"scsi0", twoDisk, "root", "scsi1", rootDisk, "alpha", "scsi2", oneDisk, "beta"},
			"a gap in the numbers":        {"scsi0", rootDisk, "root", "scsi2", twoDisk, "beta"},
			"in order":                    {"scsi0", rootDisk, "root", "scsi1", oneDisk, "alpha", "scsi2", twoDisk, "beta"},
		} {
			t.Run(how+"/"+name, func(t *testing.T) {
				s := movedSite(t, disks...)
				s.matched("before")
				move(s)
				s.matched("after the move")
				s.sync()
				s.matched("after the next sync")
				s.destroy("beta")
				if left := s.left(); strings.Contains(left, "beta") || !strings.Contains(left, "root") || strings.Contains(strings.Join(disks, " "), "alpha") != strings.Contains(left, "alpha") {
					t.Fatalf("after the delete of beta the server has %s", left)
				}
			})
		}
	}
}

// Between a move in Proxmox and the next sync a customer acts on a row with the old name. Nothing is sent to Proxmox for
// it; the row then has its own disk's name.
func TestActionRightAfterAMoveDoesNotHitAnotherDisk(t *testing.T) {
	for name, body := range map[string]string{"detach": `{"action":"DETACH","data":{}}`, "extend": `{"action":"EXTEND","data":{"size":20}}`, "retype": `{"action":"RETYPE","data":{"newType":"bulk"}}`} {
		t.Run(name, func(t *testing.T) {
			s := movedSite(t, crossedDisks...)
			s.migrate("pve2")
			s.f.writes = nil
			if code, got := s.act("alpha", body); code != http.StatusConflict || !strings.Contains(got, "moved meanwhile") {
				t.Fatalf("%d %s", code, got)
			}
			if len(s.f.writes) != 0 {
				t.Fatalf("sent %v", s.f.writes)
			}
			s.matched("after the refusal")
		})
	}
	detached := func(t *testing.T) *restoreSite { // alpha is detached, and the server was moved since
		s := movedSite(t, crossedDisks...)
		s.f.mu.Lock()
		s.f.node = "pve1"
		s.f.vms[101]["unused0"] = oneDisk
		delete(s.f.vms[101], "scsi2")
		s.f.mu.Unlock()
		s.sync()
		return s
	}
	t.Run("delete", func(t *testing.T) {
		s := detached(t)
		s.migrate("pve2")
		if code, got := s.post("/cloud/"+s.ids["alpha"], ""); code != http.StatusConflict || !strings.Contains(got, "moved meanwhile") || s.left() != "scsi0=root scsi1=beta unused0=alpha" {
			t.Fatalf("first delete: %d %s, the server has %s", code, got, s.left())
		}
		if code, got := s.post("/cloud/"+s.ids["alpha"], ""); code >= 300 || s.left() != "scsi0=root scsi1=beta" {
			t.Fatalf("second delete: %d %s, the server has %s", code, got, s.left())
		}
	})
	// A request that read its row before another one matched the disks: the name it has is another volume's now.
	t.Run("delete with a row from before", func(t *testing.T) {
		s := detached(t)
		stale, err := s.repo.FindByID(t.Context(), s.ids["alpha"])
		if err != nil {
			t.Fatal(err)
		}
		s.migrate("pve2")
		if err := s.ps.DeleteVolume(pve.WithVolumeMoves(t.Context(), pve.VolumeMoves{oneDisk: stale}), "p1", 101, oneDisk); err == nil || !strings.Contains(err.Error(), "moved meanwhile") {
			t.Fatalf("%v", err)
		}
		if left := s.left(); left != "scsi0=root scsi1=beta unused0=alpha" {
			t.Fatalf("the server has %s", left)
		}
	})
}

// With the same size on both, a server that went away and came back between two syncs leaves nothing that says which name
// moved. Its volumes are held, and those only. Other sizes tell it.
func TestMoveThereAndBackBetweenSyncs(t *testing.T) {
	t.Run("the sizes tell", func(t *testing.T) {
		s := movedSite(t, crossedDisks...)
		s.f.resize(101, "scsi1", twoDisk+",size=20G")
		s.sync()
		s.migrate("pve2")
		s.migrate("pve1")
		s.sync()
		s.matched("back again")
	})
	t.Run("the sizes do not", func(t *testing.T) {
		s := movedSite(t, crossedDisks...)
		s.migrate("pve2")
		s.migrate("pve1")
		s.sync()
		s.held()
	})
	// An attach writes the row of its volume at once. That says nothing about the other rows.
	t.Run("one row was written since", func(t *testing.T) {
		s := movedSite(t, crossedDisks...)
		s.written(time.Hour, "root", "alpha", "beta")
		s.migratedAgo("pve2", 10*time.Minute)
		s.migratedAgo("pve1", 9*time.Minute)
		if _, err := s.repo.DB().C("cloudResource").SetByID(t.Context(), s.ids["root"], pgdoc.M{"updatedAt": time.Now().UTC(), "externalIdSince": time.Now().UTC()}, nil); err != nil {
			t.Fatal(err)
		}
		s.sync()
		s.held()
	})
	t.Run("the move there was aborted", func(t *testing.T) {
		s := movedSite(t, crossedDisks...)
		s.f.left = []rowsMove{{node: "pve1", status: "migration aborted", at: time.Now()}}
		s.f.resize(101, "scsi1", oneDisk+",size=10G")
		s.f.resize(101, "scsi2", twoDisk+",size=10G")
		s.sync()
		s.matched("the names did not change")
	})
	t.Run("no move, disks swapped in Proxmox", func(t *testing.T) {
		s := movedSite(t, crossedDisks...)
		s.f.resize(101, "scsi1", oneDisk+",size=10G")
		s.f.resize(101, "scsi2", twoDisk+",size=10G")
		s.sync()
		s.matched("the names did not change")
	})
}

func (s *restoreSite) held() {
	s.t.Helper()
	for _, body := range []string{`{"action":"DETACH","data":{}}`, `{"action":"EXTEND","data":{"size":30}}`} {
		if code, got := s.act("alpha", body); code != http.StatusConflict || !strings.Contains(got, "does not know yet which disk") {
			s.t.Fatalf("%s on a held volume: %d %s", body, code, got)
		}
	}
	rows, err := s.repo.FindByServiceProjectAndType(s.t.Context(), "svc", "p1", cloud.TypeVolume)
	if err != nil {
		s.t.Fatal(err)
	}
	was := map[string]string{"root": rootDisk, "alpha": oneDisk, "beta": twoDisk}
	n := 0
	for _, r := range rows {
		vol, _ := r.Data["volume"].(map[string]any)
		if fmt.Sprint(vol["vmid"]) != "101" {
			continue
		}
		if n++; was[fmt.Sprint(vol["name"])] != r.ExternalID || vol["availability_zone"] != "pve1" {
			s.t.Errorf("a held row was written: %+v", r)
		}
	}
	if n != 3 {
		s.t.Errorf("%d rows of the server, want 3", n)
	}
}

// Disks that were put in other slots in Proxmox and then moved cannot be told apart by their slots. The volumes wait until
// an operator has put each disk back in the slot of its volume. Volumes of other servers do not wait.
func TestUncertainVolumesAreHeldUntilTheDisksAreBack(t *testing.T) {
	s := movedSite(t, crossedDisks...)
	s.f.resize(101, "scsi1", twoDisk+",size=20G")
	s.sync()
	s.f.mu.Lock()
	vm := s.f.vms[101]
	vm["scsi1"], vm["scsi2"] = vm["scsi2"], vm["scsi1"]
	s.f.vms[102] = map[string]string{"scsi0": "local-zfs:vm-102-disk-0,size=10G", "unused0": "local-zfs:vm-102-disk-1"}
	s.f.migrate("pve2")
	s.f.mu.Unlock()
	if _, err := s.repo.Insert(t.Context(), &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Region: "r", Type: cloud.TypeServer, ExternalID: "102",
		Data: map[string]any{"server": map[string]any{"name": "srv102"}}}); err != nil {
		t.Fatal(err)
	}
	s.sync()
	s.held()
	if other, err := s.repo.FindByServiceIDAndExternalID(t.Context(), "svc", "local-zfs:vm-102-disk-0"); err != nil || other == nil {
		t.Fatalf("the other server's volume waits too: %v %v", other, err)
	}
	loose, err := s.repo.FindByServiceIDAndExternalID(t.Context(), "svc", "local-zfs:vm-102-disk-1")
	if err != nil || loose == nil {
		t.Fatalf("the detached volume of the other server: %v %v", loose, err)
	}
	s.f.mu.Lock()
	s.f.writes = nil
	s.f.mu.Unlock()
	if code, got := s.post("/cloud/"+loose.ID+"/action", `{"action":"ATTACH","data":{"serverId":"`+s.ids["101"]+`"}}`); code != http.StatusConflict || !strings.Contains(got, "does not know yet which disk") || len(s.f.writes) != 0 {
		t.Fatalf("attach to a server whose volumes are held: %d %s, sent %v", code, got, s.f.writes)
	}
	s.f.mu.Lock()
	vm["scsi1"], vm["scsi2"] = vm["scsi2"], vm["scsi1"]
	s.f.mu.Unlock()
	s.sync()
	s.matched("once the disks are back")
}

// While Proxmox moves the server its config can already have the new names. Nothing is decided on it.
func TestVolumesWaitForARunningMove(t *testing.T) {
	s := movedSite(t, crossedDisks...)
	s.migrate("pve2")
	s.f.mu.Lock()
	s.f.locked = "migrate"
	s.f.mu.Unlock()
	if code, got := s.act("alpha", `{"action":"DETACH","data":{}}`); code != http.StatusConflict || !strings.Contains(got, "busy") {
		t.Fatalf("detach during the move: %d %s", code, got)
	}
	s.sync()
	s.f.mu.Lock()
	s.f.locked = ""
	s.f.mu.Unlock()
	s.sync()
	s.matched("after the move")
}

// A volume that another step of the portal is moving has no known place: a server with one is not moved.
func TestServerWithAMovingVolumeIsNotMoved(t *testing.T) {
	s := movedSite(t, crossedDisks...)
	if _, err := s.repo.DB().C("cloudResource").SetByID(t.Context(), s.ids["alpha"], pgdoc.M{"movingSince": s.f.backupAt}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.ps.MigrateServer(t.Context(), 101, "pve2"); err == nil || !strings.Contains(err.Error(), "still being moved") || s.f.node != "" {
		t.Fatalf("%v, on %q", err, s.f.node)
	}
}

// No writer but the one that goes by the slot takes a row to another node: there its disk name can be another volume's.
func TestARefreshByNameDoesNotFollowToAnotherNode(t *testing.T) {
	s := movedSite(t, crossedDisks...)
	row, err := s.repo.FindByID(t.Context(), s.ids["alpha"])
	if err != nil {
		t.Fatal(err)
	}
	row.Data["volume"].(map[string]any)["availability_zone"] = "pve2"
	if _, err := s.repo.UpsertOwn(t.Context(), row, nil); !errors.Is(err, cloud.ErrRowGone) {
		t.Fatalf("written: %v", err)
	}
}

// Proxmox renamed the disks before the portal matched the rows. A backup from between has the new names and is older than
// the match, so a restore by name gave two volumes each other's data. It is refused; backups from before and after are not.
func TestBackupFromBetweenAMoveAndItsMatch(t *testing.T) {
	const unknown = "cannot tell which disk of the backup"
	later := func(s *restoreSite) { s.f.takeBackup(time.Now().Add(2 * time.Second)) }
	for name, c := range map[string]struct {
		do     func(s *restoreSite)
		status int
	}{
		"before the move": {func(s *restoreSite) {
			s.f.takeBackup(time.Now().Add(-30 * time.Minute))
			s.migratedAgo("pve2", 20*time.Minute)
			s.sync()
		}, http.StatusOK},
		"before the move, after an aborted one": {func(s *restoreSite) {
			s.f.left = []rowsMove{{node: "pve1", status: "migration aborted", at: time.Now().Add(-40 * time.Minute)}}
			s.f.takeBackup(time.Now().Add(-30 * time.Minute))
			s.migratedAgo("pve2", 20*time.Minute)
			s.sync()
		}, http.StatusOK},
		"between": {func(s *restoreSite) {
			s.migratedAgo("pve2", 20*time.Minute)
			s.f.takeBackup(time.Now().Add(-10 * time.Minute))
			s.sync()
		}, http.StatusConflict},
		"after the match": {func(s *restoreSite) {
			s.migratedAgo("pve2", 20*time.Minute)
			s.sync()
			later(s)
		}, http.StatusOK},
		"while the volumes were held": {func(s *restoreSite) {
			s.migratedAgo("pve2", 20*time.Minute)
			s.migratedAgo("pve1", 19*time.Minute)
			s.sync()
			s.held()
			s.f.takeBackup(time.Now().Add(-10 * time.Minute))
			s.migrate("pve2") // there the slots decide
			s.sync()
		}, http.StatusConflict},
		"before the move, whose task is gone": {func(s *restoreSite) {
			s.f.takeBackup(time.Now().Add(-30 * time.Minute))
			s.migratedAgo("pve2", 20*time.Minute)
			s.f.left = nil
			s.sync()
		}, http.StatusConflict},
		"before the rows were last written": {func(s *restoreSite) {
			s.f.takeBackup(time.Now().Add(-90 * time.Minute))
			s.migratedAgo("pve2", 20*time.Minute)
			s.f.left = nil
			s.sync()
		}, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			s := movedSite(t, crossedDisks...)
			s.written(time.Hour, "root", "alpha", "beta")
			c.do(s)
			s.matched("after the move")
			want := ""
			if c.status != http.StatusOK {
				want = unknown
			}
			s.restore(c.status, want)
			s.matched("after the restore")
		})
	}
	// A restore renames disks as well, and its end can stay unknown for a while.
	t.Run("between a restore and its end", func(t *testing.T) {
		s := movedSite(t, crossedDisks...)
		s.f.restoreLost = true
		s.restore(http.StatusConflict, "does not know how the restore")
		time.Sleep(1100 * time.Millisecond)
		s.f.takeBackup(time.Now())
		time.Sleep(1100 * time.Millisecond)
		s.f.mu.Lock()
		s.f.restoreLost = false
		s.f.mu.Unlock()
		s.sync()
		s.matched("once the end is known")
		s.restore(http.StatusConflict, unknown)
	})
}
