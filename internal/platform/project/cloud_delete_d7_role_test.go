package project

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

const (
	d7OtherVol = "z:vm-101-disk-2"
	d7TagsUPID = "UPID:pve1:00000004:00000004:00000004:qmconfig:101:fake:"
)

// Used only under the loopback fake's mutex. Drive drift from committed
// marks and journal transitions, never from a fragile config-read count.
type d7RoleFixture struct {
	protected, mixed       bool
	stamp, detached, moved string
	slots                  map[string]string
	phase                  string
	proofReads             int
	swapped                bool
}

func newD7RoleFixture(t *testing.T, f *d7RecoveryPVE, vol *cloud.CloudResource) *d7RoleFixture {
	x := &d7RoleFixture{protected: slices.Contains([]string{"role-protected", "role-late", "role-unreadable", "role-once"}, f.fault), mixed: strings.HasPrefix(f.fault, "role-mixed"), slots: map[string]string{"scsi1": d7OldVol}}
	if x.mixed || strings.HasPrefix(f.fault, "role-slot-unused") {
		x.slots["scsi2"] = d7OtherVol
		other := *vol
		other.ID, other.ExternalID = "other-row", d7OtherVol
		other.Data = map[string]any{"volume": map[string]any{"vmid": 101, "slot": "scsi2", "storage": "z", "size": 4, "pveUUID": d7VMUUID, "name": "other", pve.VolumeLabel: "other"}}
		if !x.mixed {
			x.slots = map[string]string{"unused0": d7OldVol, "unused1": d7OtherVol}
			other.Data["volume"].(map[string]any)["slot"] = "unused1"
			vol.Data["volume"].(map[string]any)["slot"] = "unused0"
			if err := f.db.C("cloudResource").Upsert(t.Context(), vol.ID, vol); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.db.C("cloudResource").Upsert(t.Context(), other.ID, &other); err != nil {
			t.Fatal(err)
		}
	}
	return x
}

func (x *d7RoleFixture) serve(f *d7RecoveryPVE, key string, w http.ResponseWriter, r *http.Request, data func(string)) bool {
	has := func(name string) bool { return slices.Contains(f.writes, name) }
	if strings.HasPrefix(f.fault, "role-slot-") && x.stamp != "" && !f.injected {
		// An empty HA inventory marks the end of the unprotected path;
		// the next VM census resolves the mover, not the initial admission.
		switch key {
		case "GET /api2/json/cluster/ha/resources":
			x.phase = "resolve"
		case "GET /api2/json/cluster/resources":
			if x.phase == "resolve" && r.URL.Query().Get("type") == "vm" {
				x.phase = "selection"
				if f.fault == "role-slot-list" {
					f.injected = true
					data(`[{"id":"qemu/201","type":"qemu","vmid":201,"node":"pve1","pool":"tp-p1","tags":"pc-holder","status":"stopped"}]`)
					return true
				}
			}
		case "GET " + p8VMPath + "/config":
			if x.phase == "selection" && !r.URL.Query().Has("current") {
				x.phase = "selected"
			} else if x.phase == "selected" && r.URL.Query().Get("current") == "1" {
				x.phase = "proof"
			}
		case "GET " + p8VMPath + "/pending":
			if x.phase == "proof" {
				x.proofReads++
				if x.proofReads == 2 {
					f.injected = true
				}
			}
		}
	}
	if x.protected {
		const cluster = "/api2/json/cluster/"
		for _, op := range []struct{ path, id, name, row string }{
			{"replication", "101-0", "replica", `{"id":"101-0","guest":101,"target":"pve2"}`},
			{"ha/rules", "pc-vm-101", "rule", `{"rule":"pc-vm-101"}`},
			{"ha/resources", "vm:101", "ha", `{"sid":"vm:101"}`},
		} {
			switch key {
			case "GET " + cluster + op.path:
				if has(op.name) {
					data(`[]`)
				} else {
					data(`[` + op.row + `]`)
				}
				return true
			case "DELETE " + cluster + op.path + "/" + op.id:
				f.writes = append(f.writes, op.name)
				data(`null`)
				return true
			}
		}
		switch key {
		case "GET " + p8VMPath + "/status/current":
			data(`{"status":"running","name":"web"}`)
			return true
		case "GET /api2/json/nodes/pve1/tasks/" + d7TagsUPID + "/status":
			data(`{"status":"stopped","exitstatus":"OK"}`)
			return true
		case "POST " + p8VMPath + "/config":
			_ = r.ParseForm()
			if r.Form.Has("tags") && r.Form.Get("delete") == "" {
				f.writes = append(f.writes, "tags")
				data(fmt.Sprintf(`%q`, d7TagsUPID))
				return true
			}
		}
	}
	switch key {
	case "GET " + p8VMPath + "/config":
		if f.destroyed {
			return false
		}
		if x.stamp == "" {
			if err := f.db.Pool.QueryRow(r.Context(), `SELECT coalesce(doc->>'movingSince','') FROM "cloudResource" WHERE id='volume-row'`).Scan(&x.stamp); err != nil {
				f.t.Error(err)
			}
		}
		cfg := map[string]string{"name": "web", "boot": "order=net0", "smbios1": "uuid=" + d7VMUUID}
		if x.protected {
			cfg["tags"] = "tenant"
			if !has("tags") {
				cfg["tags"] += ";pc-protected"
			}
		}
		for slot, id := range x.slots {
			if id == x.moved {
				continue
			}
			if id == x.detached {
				slot = "unused0"
			}
			cfg[slot] = id + ",size=4G"
		}
		if x.stamp != "" {
			switch f.fault {
			case "role-boot", "role-boot-cascade":
				cfg["boot"] = "order=scsi1"
			case "role-replace":
				cfg["scsi1"] = d7OtherVol + ",size=4G"
			case "role-add", "role-protected":
				cfg["scsi2"] = d7OtherVol + ",size=4G"
			case "role-missing":
				delete(cfg, "scsi1")
			case "role-unknown":
				cfg["scsi1"] += ",media=unknown"
			case "role-late":
				if has("ha") {
					cfg["scsi1"] = d7OtherVol + ",size=4G"
				}
			case "role-once", "role-unreadable":
				if has("ha") && !f.injected {
					var settled bool
					if err := f.db.Pool.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM "pveHolderOperation" WHERE proof->>'kind'='ha-delete' AND state='SUCCEEDED' AND settled_at IS NOT NULL)`).Scan(&settled); err != nil {
						f.t.Error(err)
					}
					if settled && !r.URL.Query().Has("current") {
						f.injected = true
						if f.fault == "role-unreadable" {
							data(`null`)
							return true
						}
						cfg["scsi1"] = d7OtherVol + ",size=4G"
					}
				}
			case "role-mixed-boot", "role-mixed-missing":
				if x.moved != "" {
					var settled bool
					if err := f.db.Pool.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM "pveHolderOperation" WHERE upid=$1 AND state='SUCCEEDED' AND settled_at IS NOT NULL)`, d7MoveUPID).Scan(&settled); err != nil {
						f.t.Error(err)
					}
					if settled {
						for slot, id := range x.slots {
							if id != x.moved {
								if f.fault == "role-mixed-boot" {
									cfg["boot"] = "order=" + slot
								} else {
									delete(cfg, slot)
								}
							}
						}
					}
				}
			}
		}
		if strings.HasPrefix(f.fault, "role-slot-boot") {
			cfg["boot"], cfg["scsi0"] = "order=scsi0", "z:vm-101-disk-0,size=8G"
		}
		if f.fault == "role-slot-uuid" && x.phase == "selection" && !f.injected {
			f.injected = true
			cfg["smbios1"] = "uuid=" + d7HolderUUID
		}
		if x.phase == "proof" && !f.injected && (x.proofReads > 0 || !strings.HasSuffix(f.fault, "-second")) {
			// Return the same boot and data IDs and roles in a new layout.
			// After both proofs revert to the original layout on cleanup.
			x.swapped = true
			if strings.HasPrefix(f.fault, "role-slot-boot") {
				cfg["boot"], cfg["scsi1"], cfg["scsi2"] = "order=scsi1", cfg["scsi0"], cfg["scsi1"]
				delete(cfg, "scsi0")
			} else {
				cfg["unused0"], cfg["unused1"] = cfg["unused1"], cfg["unused0"]
			}
		}
		b, _ := json.Marshal(cfg)
		data(string(b))
		return true
	case "POST " + p8VMPath + "/config":
		_ = r.ParseForm()
		if strings.HasPrefix(f.fault, "role-slot-") {
			f.writes = append(f.writes, "detach-refused:"+r.Form.Get("delete"))
			http.Error(w, "synthetic refusal", http.StatusForbidden)
			return true
		}
		if x.mixed && x.moved == "" && x.detached == "" {
			x.detached = x.slots[r.Form.Get("delete")]
			if x.detached == "" {
				f.t.Errorf("unknown detach: %v", r.Form)
			}
			f.writes = append(f.writes, "detach")
			data(fmt.Sprintf(`%q`, d7DetachUPID))
			return true
		}
		f.writes = append(f.writes, "detach-refused")
		http.Error(w, "synthetic refusal", http.StatusForbidden)
		return true
	case "POST " + p8VMPath + "/move_disk":
		if strings.HasPrefix(f.fault, "role-slot-") {
			_ = r.ParseForm()
			f.writes = append(f.writes, "move-refused:"+r.Form.Get("disk"))
			http.Error(w, "synthetic refusal", http.StatusForbidden)
			return true
		}
		if !x.mixed || x.detached == "" || x.moved != "" {
			f.t.Error("unexpected move")
		}
		x.moved, f.detached = x.detached, true
		return false
	case "POST " + p8VMPath + "/status/stop":
		f.writes = append(f.writes, "stop-refused")
		http.Error(w, "unexpected stop", http.StatusForbidden)
		return true
	}
	return false
}

func (x *d7RoleFixture) check(t *testing.T, f *d7RecoveryPVE, repo *cloud.Repo, vol *cloud.CloudResource, attempt func(bool) error) {
	ctx := t.Context()
	err := attempt(false)
	f.mu.Lock()
	stamp, moved, injected, reads, swapped := x.stamp, x.moved, f.injected, x.proofReads, x.swapped
	if swapped {
		// A first-read refusal may short-circuit the second proof. Restore the
		// original layout on the separate retry, never the database mark.
		x.phase = "done"
	}
	f.mu.Unlock()
	if strings.HasPrefix(f.fault, "role-slot-") {
		if f.fault == "role-slot-list" || f.fault == "role-slot-uuid" {
			if !injected || reads != 0 {
				t.Fatal("one-shot mover injection not reached before dispatch proof")
			}
		} else {
			want := 1
			if strings.HasSuffix(f.fault, "-second") {
				want = 2
			}
			if !swapped || reads != want {
				t.Fatalf("slot drift=%t proof reads=%d, want %d", swapped, reads, want)
			}
		}
		t.Logf("injected %s, source proof pairs=%d, observed mark=%s", f.fault, reads, stamp)
	}
	if (f.fault == "role-unreadable" || f.fault == "role-once") && !injected {
		t.Error("did not exercise mover read")
	}
	var writes []string
	if x.protected && f.fault != "role-protected" {
		writes = []string{"replica", "tags", "rule", "ha"}
	}
	safe := f.fault == "role-mixed-safe"
	if x.mixed {
		writes = []string{"detach", "move"}
		if safe {
			writes = append(writes, "detach-refused")
		}
	}
	if err == nil || stamp == "" {
		t.Fatalf("unproved first attempt: stamp=%q, err=%v", stamp, err)
	}
	t.Logf("first attempt: %v, provider effects=%v", err, f.snapshot())
	if !safe && (pveVolumeErr(err).Status != http.StatusConflict || pveVolumeErr(err).RetryAfter != 0 || strings.Contains(pveVolumeErr(err).Msg, "Nothing was deleted")) {
		t.Errorf("wrong public refusal: %v", pveVolumeErr(err))
	}
	ids := map[string]string{"volume-row": d7OldVol}
	if x.mixed || strings.HasPrefix(f.fault, "role-slot-unused") {
		ids["other-row"] = d7OtherVol
	}
	check := func() {
		t.Helper()
		if got := f.snapshot(); !slices.Equal(got, writes) {
			t.Errorf("mutations=%v want=%v", got, writes)
		}
		for id, old := range ids {
			row, err := repo.FindByID(ctx, id)
			if err != nil || row == nil {
				t.Fatalf("missing original row %s: %v", id, err)
			}
			name := map[string]string{"volume-row": "named-volume", "other-row": "other"}[id]
			v := row.Data["volume"].(map[string]any)
			if !row.CreatedAt.Equal(*vol.CreatedAt) || v[pve.VolumeLabel] != name || v["name"] != name {
				t.Errorf("lost billing or label continuity: %+v", row)
			}
			if old == moved {
				if row.ExternalID != d7NewVol || row.MovingSince != nil || v["pveUUID"] != d7HolderUUID || v["status"] != "available" {
					t.Errorf("proved sibling did not follow: %+v", row)
				}
			} else if row.ExternalID != old || (safe && row.MovingSince != nil) || (!safe && (row.MovingSince == nil || row.MovingSince.Format(time.RFC3339Nano) != stamp)) {
				t.Errorf("unresolved mark changed or safe clear failed: id=%s disk=%s stamp=%v want=%s", id, row.ExternalID, row.MovingSince, stamp)
			}
		}
		var count int
		if strings.HasPrefix(f.fault, "role-slot-") {
			if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM "pveHolderOperation"`).Scan(&count); err != nil || count != 0 {
				t.Errorf("unexpected dispatch intent count=%d err=%v", count, err)
			}
		}
		if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM "cloudResourceHistory"`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("history=%d err=%v", count, err)
		}
		if row, err := repo.FindByID(ctx, "server-row"); err != nil || row == nil {
			t.Fatalf("server gone: %v", err)
		}
	}
	check()
	if safe {
		return
	}
	for _, cascade := range []bool{f.fault == "role-boot-cascade", f.fault != "role-boot-cascade"} {
		err := attempt(cascade)
		if err == nil || f.fault != "role-unknown" && (pveVolumeErr(err).Status != http.StatusConflict || !strings.Contains(pveVolumeErr(err).Msg, "volume identity is unresolved")) {
			t.Errorf("retry cascade=%t: %v", cascade, err)
		}
		t.Logf("retry cascade=%t: %v, provider effects=%v", cascade, err, f.snapshot())
		check()
	}
}
