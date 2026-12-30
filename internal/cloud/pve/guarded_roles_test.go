package pve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestGuardedSourceRoles(t *testing.T) {
	// Prepared order is deliberately not slot order. Slot relocation during
	// detach is valid; reusing a slot for a different disk or role is not.
	const a, b, root = "z:vm-101-disk-1", "z:vm-101-disk-2", "z:vm-101-disk-0"
	roles := newGuardedRoles([]VMDisk{{VolID: b}, {VolID: root, Boot: true}, {VolID: a}})
	for _, tc := range []struct {
		name string
		cfg  VMConfig
		ok   bool
	}{
		{"same reordered", VMConfig{"scsi0": root, "scsi1": a, "scsi2": b}, true},
		{"same after detach", VMConfig{"scsi0": root, "unused0": b, "scsi1": a}, true},
		{"different ID same count", VMConfig{"scsi0": root, "scsi1": a, "scsi2": "z:vm-101-disk-3"}, false},
		{"roles swapped", VMConfig{"boot": "order=scsi1", "scsi0": root, "scsi1": a, "scsi2": b}, false},
		{"duplicate", VMConfig{"scsi0": root, "scsi1": a, "scsi2": b, "unused1": a}, false},
		{"missing config", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := roles.check(tc.cfg)
			if tc.ok && err != nil || !tc.ok && !errors.Is(err, errGuardedRolesChanged) {
				t.Fatalf("roles check: %v", err)
			}
		})
	}
}

// An empty retention plan must still reach the final journal proof. The role
// map alone cannot detect disk capacity that contradicts an empty config.
func TestGuardedKeepFinalJournalProof(t *testing.T) {
	const vm = "/api2/json/nodes/pve1/qemu/101"
	const id = "11111111-1111-4111-8111-000000000101"
	var checkedHA, selected, destroyed atomic.Bool
	_, c := fakePVE(t, fakeRoutes{
		"GET /api2/json/cluster/resources":   say(`{"data":[{"type":"qemu","vmid":101,"node":"pve1","pool":"tp-p1","status":"stopped"}]}`),
		"GET /api2/json/cluster/replication": say(`{"data":[]}`),
		"GET /api2/json/cluster/ha/resources": func(w http.ResponseWriter, _ *http.Request) {
			checkedHA.Store(true)
			fmt.Fprint(w, `{"data":[]}`)
		},
		"GET " + vm + "/pending": say(`{"data":[]}`),
		"GET " + vm + "/config": func(w http.ResponseWriter, r *http.Request) {
			// The mover reads the merged configuration after disabling HA.
			if checkedHA.Load() && !r.URL.Query().Has("current") {
				selected.Store(true)
			}
			fmt.Fprint(w, `{"data":{"smbios1":"uuid=`+id+`"}}`)
		},
		"GET " + vm + "/status/current": func(w http.ResponseWriter, _ *http.Request) {
			// Capacity changes after selection. The config and the prepared
			// disk set remain unchanged throughout retirement.
			if selected.Load() {
				fmt.Fprint(w, `{"data":{"status":"stopped","maxdisk":8192}}`)
				return
			}
			fmt.Fprint(w, `{"data":{"status":"stopped"}}`)
		},
		"DELETE " + vm: func(w http.ResponseWriter, _ *http.Request) {
			destroyed.Store(true)
			w.WriteHeader(403)
		},
	})
	journal := newMemHolder()
	s := &Service{C: c, ServiceID: "svc", PoolPrefix: "tp-", HolderOperations: journal, HolderBudgets: smallHolderBudgets()}
	ctx := BindVM(context.WithValue(t.Context(), seedLockKey{}, s.ServiceID), "101", func(context.Context, string) error { return nil })
	// Start at the successful backup preflight boundary; the HTTP suite covers inventory.
	b := boundTo(ctx, 101)
	b.uuid, b.requireUUID, b.backupDeleteChecked, b.backupDeleteProject = id, true, true, "p1"
	err := s.RetireServerWithoutBackupPurge(ctx, "p1", "101", true,
		func(context.Context, []VMDisk) error { return nil },
		func(context.Context, []KeptVolume, []VMDisk) error { return nil })
	wantConflict(t, err, "reported disk capacity")
	if destroyed.Load() || journal.begins != 0 {
		t.Fatalf("unexpected destroy=%t, journal intents=%d", destroyed.Load(), journal.begins)
	}
}
