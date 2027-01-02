package pve

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

const (
	oldSeed = "local:iso/pcseed-v1-11111111111111111111111111111111-22222222222222222222222222222222.iso,media=cdrom"
	newSeed = "local:iso/pcseed-v1-11111111111111111111111111111111-33333333333333333333333333333333.iso,media=cdrom"
	card0   = `"net0":"virtio=BC:24:11:00:00:01,bridge=v1,firewall=1"`
	// The server as snapshot s1 has it, and after its public address changed or went.
	snapNet = `{"cores":2,` + card0 + `,"ipconfig0":"ip=10.0.0.5/24","net1":"virtio=BC:24:11:00:00:02,bridge=pub,firewall=1","ipconfig1":"ip=198.51.100.5/24,gw=198.51.100.1","ide2":"` + oldSeed + `"}`
	moved   = `{"cores":4,` + card0 + `,"ipconfig0":"ip=10.0.0.5/24","net1":"virtio=BC:24:11:00:00:03,bridge=pub,firewall=1","ipconfig1":"ip=198.51.100.9/24,gw=198.51.100.1","ide2":"` + newSeed + `"}`
	left    = `{"cores":4,` + card0 + `,"ipconfig0":"ip=10.0.0.5/24,gw=10.0.0.1","ide2":"` + newSeed + `"}`
)

func rollbackNetwork(t *testing.T, cfg, snap string) (v *offOn, rec *cloud.StartAgain, run func(context.Context) error, ctx context.Context) {
	v, ctx = newOffOn(t)
	v.cfg, v.snap = cfg, snap
	rec = &cloud.StartAgain{}
	keep := v.s.StartAgain
	v.s.StartAgain = func(ctx context.Context, r *cloud.StartAgain) error {
		if r != nil {
			*rec = *r
		}
		return keep(ctx, r)
	}
	return v, rec, func(ctx context.Context) error {
		return v.s.RollbackServerSnapshot(ctx, "p1", "101", "s1", func(string) bool { return false }, func(context.Context, VMConfig, VMConfig) error { return nil })
	}, ctx
}

// networkIs fails unless the server has the network of want and everything else as the snapshot has it.
func networkIs(t *testing.T, v *offOn, want string) {
	t.Helper()
	got, now := configOf(v.cfg), configOf(want)
	for _, key := range []string{"net0", "ipconfig0", "net1", "ipconfig1", "ide2"} {
		if VMConfig(got).Str(key) != VMConfig(now).Str(key) {
			t.Errorf("%s is %q, want %q", key, VMConfig(got).Str(key), VMConfig(now).Str(key))
		}
	}
	if VMConfig(got).Str("cores") != "2" {
		t.Errorf("the rest of the config is not the snapshot's: %s", v.cfg)
	}
}

// A rollback to a snapshot from before the public address changed, or went, keeps the network of now: the address of the
// snapshot can be another customer's. It is there before the server starts.
func TestRollbackKeepsTheNetwork(t *testing.T) {
	for name, cfg := range map[string]string{"another address": moved, "no public address any more": left} {
		t.Run(name, func(t *testing.T) {
			v, _, run, ctx := rollbackNetwork(t, cfg, snapNet)
			if err := run(ctx); err != nil || strings.Join(v.calls, " ") != "keep rollback config start served" {
				t.Fatalf("%v, calls %v", err, v.calls)
			}
			networkIs(t, v, cfg)
		})
		t.Run(name+", the write refused", func(t *testing.T) {
			v, rec, run, ctx := rollbackNetwork(t, cfg, snapNet)
			v.refuse = "config"
			var conflict *ConflictError
			if err := run(ctx); !errors.As(err, &conflict) || !strings.Contains(conflict.Msg, "could not be set back yet, so it is stopped") || strings.Join(v.calls, " ") != "keep rollback config" {
				t.Fatalf("%v, calls %v", err, v.calls)
			}
			// The sync does what is left, and starts the server only after it.
			if _, done, err := v.s.StartStopped(ctx, "p1", "101", *rec); done || err == nil || v.status != "stopped" {
				t.Fatalf("started with the network of the snapshot: done %v, %v", done, err)
			}
			v.refuse, v.calls = "", nil
			if _, done, err := v.s.StartStopped(ctx, "p1", "101", *rec); !done || err != nil || strings.Join(v.calls, " ") != "config start" {
				t.Fatalf("done %v, %v, calls %v", done, err, v.calls)
			}
			networkIs(t, v, cfg)
		})
		t.Run(name+", a server that is off", func(t *testing.T) {
			v, _, run, ctx := rollbackNetwork(t, cfg, snapNet)
			v.status, v.refuse = "stopped", "config"
			var conflict *ConflictError
			if err := run(ctx); !errors.As(err, &conflict) || !strings.Contains(conflict.Msg, "attach its public network again") {
				t.Fatal(err)
			}
		})
	}
}

// The API ended during the rollback. What the customer attached since then is not taken back by the sync.
func TestInterruptedRollbackLeavesALaterAttach(t *testing.T) {
	v, rec, run, ctx := rollbackNetwork(t, moved, snapNet)
	v.cut = "rollback"
	if err := run(ctx); err == nil || len(rec.Cards) == 0 {
		t.Fatalf("%v, record %+v", err, rec)
	}
	later := strings.NewReplacer("BC:24:11:00:00:02", "BC:24:11:00:00:04", "198.51.100.5/", "198.51.100.12/").Replace(snapNet)
	v.cfg, v.cut, v.calls = later, "", nil
	if _, done, err := v.s.StartStopped(t.Context(), "p1", "101", *rec); !done || err != nil || strings.Join(v.calls, " ") != "start" {
		t.Fatalf("done %v, %v, calls %v", done, err, v.calls)
	}
	networkIs(t, v, later)
}

// The customer starts the server before the sync does: the network is set back first, once the rollback is over, and only on
// the VM that was rolled back.
func TestFinishRollbackBeforeAStart(t *testing.T) {
	const ours, theirs = `{"smbios1":"uuid=11111111-1111-4111-8111-000000000101",`, `{"smbios1":"uuid=11111111-1111-4111-8111-000000000102",`
	v, rec, run, ctx := rollbackNetwork(t, ours+moved[1:], ours+snapNet[1:])
	v.cut = "rollback"
	if err := run(ctx); err == nil || len(rec.Cards) == 0 {
		t.Fatalf("%v, record %+v", err, rec)
	}
	v.cut, v.calls = "", nil
	finish := func() error { return v.s.FinishRollback(t.Context(), "p1", "101", *rec) }
	v.tasks = `[{"upid":"UPID:pve1:0:0:0:qmrollback:101:u:","type":"qmrollback","id":"101"}]`
	var conflict *ConflictError
	if err := finish(); !errors.As(err, &conflict) || len(v.calls) != 0 {
		t.Fatalf("while the rollback runs: %v, calls %v", err, v.calls)
	}
	v.tasks = "[]"
	back := v.cfg
	v.cfg = theirs + snapNet[1:]
	if err := finish(); err != nil || len(v.calls) != 0 {
		t.Fatalf("another VM: %v, calls %v", err, v.calls)
	}
	v.cfg = back
	if err := finish(); err != nil || strings.Join(v.calls, " ") != "config" {
		t.Fatalf("%v, calls %v", err, v.calls)
	}
	networkIs(t, v, moved)
}

// A VM that took the number of the one that was rolled back gets neither its network nor a start.
func TestInterruptedRollbackLeavesAReplacement(t *testing.T) {
	const smbios = `"smbios1":"uuid=11111111-1111-4111-8111-00000000010`
	with := func(cfg, n string) string { return "{" + smbios + n + `",` + cfg[1:] }
	v, rec, run, ctx := rollbackNetwork(t, with(moved, "1"), with(left, "1"))
	v.cut = "rollback"
	if err := run(ctx); err == nil || len(rec.Cards) == 0 {
		t.Fatalf("%v, record %+v", err, rec)
	}
	v.cfg, v.cut, v.calls = with(left, "2"), "", nil
	var conflict *ConflictError
	if _, done, err := v.s.StartStopped(t.Context(), "p1", "101", *rec); !done || !errors.As(err, &conflict) || len(v.calls) != 0 {
		t.Fatalf("done %v, %v, calls %v", done, err, v.calls)
	}
	// A record of an older version names no VM and no cards, and still gives the start.
	if _, done, err := v.s.StartStopped(t.Context(), "p1", "101", cloud.StartAgain{}); !done || err != nil || strings.Join(v.calls, " ") != "start" {
		t.Fatalf("done %v, %v, calls %v", done, err, v.calls)
	}
}

// The addresses of a restored server are checked before the start, also when the cards of the backup are those the server
// had: an older rollback can have left both with an address of another server. A server where the check failed stays off,
// with the record that lets the sync try again.
func TestRestoreChecksTheAddresses(t *testing.T) {
	for _, tc := range []struct {
		name, cfg string
		answer    error
		message   string
		starts    int
	}{
		{"cut down", `{"memory":"128"}`, nil, "", 1},
		{"cut down, no answer", `{"memory":"128"}`, errors.New("no answer"), "could not yet check its addresses", 0},
		{"an ordinary restore", "", nil, "", 1},
		{"an ordinary restore, no answer", "", errors.New("no answer"), "could not yet check its addresses", 0},
		{"an ordinary restore, the address taken", "", ErrAddressTaken, "another server has its private address now", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBackupCluster(t)
			if tc.cfg != "" {
				b.cfg = tc.cfg
			}
			checks, kept := 0, false
			b.s.RestoreAddress = func(_ context.Context, vm *ClusterResource) error {
				if checks++; vm.VMID != 101 || b.restored == nil || b.started != 0 {
					t.Errorf("checked VM %d, restored %v, %d starts", vm.VMID, b.restored != nil, b.started)
				}
				return tc.answer
			}
			b.s.FinishRestoreVolumes = func(_ context.Context, _ cloud.RestoreEnd, _ VMConfig, repair bool) error {
				kept = repair
				return nil
			}
			if err := restoreOld(b); tc.answer != nil {
				wantConflict(t, err, tc.message)
			} else if err != nil {
				t.Fatal(err)
			}
			if checks != 1 || b.started != tc.starts || kept != (tc.answer != nil) {
				t.Fatalf("%d checks, %d starts, record kept %v", checks, b.started, kept)
			}
		})
	}
}
