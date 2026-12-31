package project

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/pvetest"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
)

const (
	d7VMUUID      = "11111111-1111-4111-8111-000000000101"
	d7HolderUUID  = "11111111-1111-4111-8111-000000000201"
	d7OldVol      = "z:vm-101-disk-1"
	d7NewVol      = "z:vm-201-disk-0"
	d7Lease       = "pve-rebuild-admission/svc/101"
	d7Scope       = "pve-holders/svc/tp-p1"
	d7HolderPath  = "/api2/json/nodes/pve1/qemu/201"
	d7DetachUPID  = "UPID:pve1:00000001:00000001:00000001:qmconfig:101:fake:"
	d7MoveUPID    = "UPID:pve1:00000002:00000002:00000002:qmmove:101:fake:"
	d7DestroyUPID = "UPID:pve1:00000003:00000003:00000003:qmdestroy:101:fake:"
)

// Guarded delete must not turn an interrupted keep into an archive. Use only a disposable
// Unix-socket-only PostgreSQL; no ordinary PG/CI integration DSN is accepted.
func TestD7GuardedKeepRecovery(t *testing.T) {
	socket := os.Getenv("D7_RECOVERY_PG_SOCKET")
	if socket == "" {
		t.Skip("requires the private socket-only D7_RECOVERY_PG_SOCKET fixture")
	}
	fi, err := os.Stat(filepath.Join(socket, ".s.PGSQL.5432"))
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("private PostgreSQL socket required: %v", err)
	}
	t.Setenv("PGSERVICE", "")
	t.Setenv("PGPASSFILE", "/dev/null")
	t.Chdir(socket) // Linux: keep the sockaddr_un path short without a global symlink.
	const dsn = "host=/proc/self/cwd port=5432 user=postgres dbname=postgres sslmode=disable"
	for _, tc := range []struct{ name, fault string }{
		{"no_loss", ""},
		{"slot_detach_boot_in_data_slot_both_reads", "role-slot-boot"},
		{"slot_detach_boot_in_data_slot_second_read", "role-slot-boot-second"},
		{"slot_move_swapped_detached_both_reads", "role-slot-unused"},
		{"slot_move_swapped_detached_second_read", "role-slot-unused-second"},
		{"slot_mover_list_omits_vm_once", "role-slot-list"},
		{"slot_mover_uuid_changes_once", "role-slot-uuid"},
		{"role_data_to_boot_keep_retry", "role-boot"},
		{"role_data_to_boot_cascade_retry", "role-boot-cascade"},
		{"role_same_count_replacement", "role-replace"},
		{"role_added", "role-add"},
		{"role_missing", "role-missing"},
		{"role_ambiguous_media", "role-unknown"},
		{"role_protected_before_disable", "role-protected"},
		{"role_protected_after_disable", "role-late"},
		{"role_unreadable_at_mover_then_clean", "role-unreadable"},
		{"role_drift_at_mover_then_clean", "role-once"},
		{"role_mixed_one_moved_other_boot", "role-mixed-boot"},
		{"role_mixed_one_moved_other_missing", "role-mixed-missing"},
		{"role_mixed_one_moved_other_unchanged", "role-mixed-safe"},
		{"media_cloudinit_store_attached", "media-store"},
		{"media_cloudinit_store_detached", "media-detached"},
		{"media_name_without_cd_flag", "media-name"},
		{"media_real_cloudinit_and_seed_cds", "media-cd"},
		{"media_unknown_kind", "media-unknown"},
		{"media_conflicting_flags", "media-conflict"},
		{"media_untracked_data_on_cloudinit_store", "media-untracked"},
		{"media_changed_to_cd_after_mark", "media-drift"},
		{"admission_lost_after_mark", "mark"},
		{"admission_lost_after_move", "move"},
		{"admission_lost_after_settled_move", "settled"},
		{"holder_lease_lost_after_move", "holder"},
		{"legacy_unmarked_retry", "holder"},
		{"legacy_unmarked_sync_before_retry", "holder"},
		{"no_move_refused", "refused"},
		{"no_move_newer_mark", "newer"},
		{"failed_task_source_present", "failed-present"},
		{"failed_task_source_absent", "failed-absent"},
		{"failed_task_source_unverified", "failed-unknown"},
		{"destination_owned_on_follow", "taken"},
		{"mark_changed_on_follow", "changed"},
		{"same_slot_other_disk_on_follow", "slot"},
		{"expired_before_follow", "expired"},
		{"expired_during_follow", "expired-tx"},
		{"sql_rollback_on_follow", "sql"},
		{"sql_timeout_on_follow", "timeout"},
		{"lost_commit_reply_on_follow", "commit"},
		{"old_mark_disk_still_present", "old"},
		{"different_vm_incarnation", "incarnation"},
		{"duplicate_volume_row", "duplicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			admin, err := pgxpool.New(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer admin.Close()
			var local bool
			if err := admin.QueryRow(ctx, `SELECT inet_server_addr() IS NULL AND current_setting('listen_addresses') = ''`).Scan(&local); err != nil || !local {
				t.Fatalf("database is not socket-only: %t %v", local, err)
			}
			schema := fmt.Sprintf("d7_recovery_%d_%d", os.Getpid(), time.Now().UnixNano())
			if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if _, err := admin.Exec(context.Background(), `DROP SCHEMA `+schema+` CASCADE`); err != nil {
					t.Error(err)
				}
			}()
			conn := dsn + " search_path=" + schema
			if tc.fault == "timeout" {
				conn += " statement_timeout=300"
			}
			db, err := pgdoc.Connect(ctx, conn)
			if err != nil {
				t.Fatal(err)
			}
			lost := new(d7LostCommit)
			if tc.fault == "commit" {
				cfg := db.Pool.Config()
				db.Close(ctx)
				dial := cfg.ConnConfig.DialFunc
				cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
					c, err := dial(ctx, network, addr)
					if err != nil {
						return nil, err
					}
					return &d7Wire{Conn: c, lost: lost}, nil
				}
				cfg.ConnConfig.Tracer = lost
				pool, err := pgxpool.NewWithConfig(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				db = &pgdoc.DB{Pool: pool}
			}
			defer db.Close(context.Background())
			ops := pve.NewHolderOperationRepo(db)
			repo := cloud.NewRepo(db)
			for _, ensure := range []func(context.Context) error{repo.Ensure, ops.Ensure, db.C("pveServerRebuild").Ensure, db.C("externalService").Ensure, db.C("pveServerSeed").Ensure} {
				if err := ensure(ctx); err != nil {
					t.Fatal(err)
				}
			}
			es := &externalservice.ExternalService{ID: "svc", Config: map[string]any{"provider": "proxmox", "backupStorage": "pbs"}}
			if err := db.C("externalService").Upsert(ctx, "svc", es); err != nil {
				t.Fatal(err)
			}
			proj := &Project{ID: "p1"}
			server := &cloud.CloudResource{ID: "server-row", ServiceID: "svc", ProjectID: "p1", ExternalID: "101", Type: cloud.TypeServer, Data: map[string]any{"pveUUID": d7VMUUID}}
			created := time.Now().UTC().Add(-time.Hour)
			store, oldVol, newVol, slot := "z", d7OldVol, d7NewVol, "scsi1"
			switch tc.fault {
			case "media-store", "media-detached", "media-untracked":
				store = "cloudinit-fast"
				oldVol, newVol = store+":vm-101-disk-1", store+":vm-201-disk-0"
				if tc.fault == "media-detached" {
					slot = "unused0"
				}
			case "media-name":
				oldVol = "z:101/vm-101-cloudinit.raw"
			}
			vol := &cloud.CloudResource{ID: "volume-row", ServiceID: "svc", ProjectID: "p1", ExternalID: oldVol, Type: cloud.TypeVolume, CreatedAt: &created, Data: map[string]any{"volume": map[string]any{"vmid": 101, "slot": slot, "storage": store, "size": 4, "pveUUID": d7VMUUID, "name": "named-volume", pve.VolumeLabel: "named-volume"}}}
			switch tc.fault {
			case "old":
				stamp := time.Now().UTC().Add(-30 * 24 * time.Hour)
				vol.MovingSince = &stamp
			case "incarnation":
				vol.Data["volume"].(map[string]any)["pveUUID"] = d7HolderUUID
			case "duplicate":
				dup := *vol
				dup.ID = "second-volume-row"
				if err := db.C("cloudResource").Upsert(ctx, dup.ID, &dup); err != nil {
					t.Fatal(err)
				}
			}
			for _, row := range []*cloud.CloudResource{server, vol} {
				if tc.fault == "media-untracked" && row == vol {
					continue
				}
				if err := db.C("cloudResource").Upsert(ctx, row.ID, row); err != nil {
					t.Fatal(err)
				}
			}
			if stmt := map[string]string{
				"expired-tx": `UPDATE "operationLease" SET until_at=clock_timestamp()-interval '1 second' WHERE name='pve-holders/svc/tp-p1';`,
				"sql":        `RAISE EXCEPTION 'synthetic guarded row failure';`,
				"timeout":    `PERFORM pg_sleep(2);`,
			}[tc.fault]; stmt != "" {
				if _, err := db.Pool.Exec(ctx, `CREATE FUNCTION fail_follow() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN `+stmt+` RETURN NEW; END $$;
					CREATE TRIGGER fail_follow AFTER UPDATE ON "cloudResource" FOR EACH ROW
					WHEN (OLD.id='volume-row' AND NEW.doc->>'externalId'='z:vm-201-disk-0') EXECUTE FUNCTION fail_follow()`); err != nil {
					t.Fatal(err)
				}
			}
			mock := &d7RecoveryPVE{t: t, db: db, ops: ops, fault: tc.fault, site: pvetest.BackupSite{Stores: map[string]string{"pbs": "backup"}, ACL: map[string]map[string][]string{"fake": {"/storage/pbs": {"Datastore.AllocateSpace"}, "/vms/101": {"VM.Backup", "VM.Audit"}}}}}
			mock.oldVol, mock.newVol, mock.detached = oldVol, newVol, slot == "unused0"
			if strings.HasPrefix(tc.fault, "role-") {
				mock.roles = newD7RoleFixture(t, mock, vol)
			}
			backend := httptest.NewServer(mock)
			defer backend.Close()
			client, err := pve.New(pve.Config{APIURL: backend.URL, TokenID: "fake", Secret: "fixture", TimeoutSeconds: 25})
			if err != nil {
				t.Fatal(err)
			}
			ps := &pve.Service{C: client, ServiceID: "svc", PoolPrefix: "tp-", HolderOperations: ops,
				HolderBudgets: pve.HolderBudgets{Renew: 100 * time.Millisecond, Settlement: time.Second, Acquire: 500 * time.Millisecond}}
			if mock.roles != nil {
				ps.HolderBudgets.Renew = 0 // production default: these cases exercise role drift, not lease loss
			}
			h := &Handler{serverRebuilds: db.C("pveServerRebuild"), sdnLock: lock.New(db), cloud: repo,
				esSvc:  externalservice.NewService(externalservice.NewRepo(db), nil),
				pveFor: func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }}
			h.SetSeeds(NewSeedRepo(db, nil))
			ps.SeedArtifacts = h.seeds.artifacts
			// With the holder journal a delete neither needs the provider's seed claim nor waits for one that was left.
			if err := db.C("pveSeedOperation").Upsert(ctx, "svc", map[string]any{"claim": "left", "serviceId": "svc", "startedAt": time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			cascade := false
			attempt := func() error {
				row, err := repo.FindByID(ctx, server.ID)
				if err != nil {
					t.Fatal(err)
				}
				if row == nil {
					return cloud.ErrRowGone
				}
				return h.pveDeleteServerResource(ctx, es, proj, row, cascade, true, func(work context.Context) error {
					return repo.DeleteAndArchive(work, row, time.Now().UTC())
				})
			}
			assertState := func(writes []string, old, marked, holder bool, serverHistory, volumeHistory int) *cloud.CloudResource {
				t.Helper()
				got := mock.snapshot()
				if !slices.Equal(got, writes) {
					t.Fatalf("PVE mutations = %v, want %v", got, writes)
				}
				oldRow, err := repo.FindByID(ctx, vol.ID)
				if err != nil {
					t.Fatal(err)
				}
				newRow, err := repo.FindByServiceIDAndExternalID(ctx, "svc", newVol)
				if err != nil {
					t.Fatal(err)
				}
				if (oldRow != nil) != old || (oldRow != nil && oldRow.MovingSince != nil) != marked || (newRow != nil) != holder {
					t.Fatalf("row state: old=%+v new=%+v, want old=%t marked=%t holder=%t", oldRow, newRow, old, marked, holder)
				}
				row, err := repo.FindByID(ctx, server.ID)
				if err != nil || (row == nil) != (serverHistory > 0) {
					t.Fatalf("server row=%+v err=%v history want=%d", row, err, serverHistory)
				}
				for id, want := range map[string]int{server.ID: serverHistory, vol.ID: volumeHistory} {
					var n int
					if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM "cloudResourceHistory" WHERE doc->>'cloudResourceId'=$1`, id).Scan(&n); err != nil || n != want {
						t.Fatalf("history for %s=%d want=%d err=%v", id, n, want, err)
					}
				}
				return newRow
			}
			const detach, move, destroy = "detach", "move", "destroy"
			if mock.roles != nil {
				mock.roles.check(t, mock, repo, vol, func(del bool) error { cascade = del; return attempt() })
				return
			}
			assertHold := func(writes []string, marked bool) {
				t.Helper()
				readRow := func() string {
					var doc string
					if err := db.Pool.QueryRow(ctx, `SELECT doc::text FROM "cloudResource" WHERE id=$1`, vol.ID).Scan(&doc); err != nil {
						t.Fatal(err)
					}
					return doc
				}
				before := readRow()
				for _, cascade = range []bool{false, true, false} {
					err := attempt()
					if err == nil || !strings.Contains(err.Error(), "volume identity is unresolved") {
						t.Errorf("expected identity hold, cascade=%t: %v", cascade, err)
					}
					assertState(writes, true, marked, false, 0, 0)
					if readRow() != before {
						t.Fatal("identity hold changed original row or exact mark")
					}
					t.Logf("hold cascade=%t, mutations=%v, original row unchanged, no history: %v", cascade, writes, err)
				}
			}
			if tc.fault == "old" || tc.fault == "incarnation" || tc.fault == "duplicate" {
				assertHold(nil, tc.fault == "old")
				return
			}
			if tc.fault == "refused" || tc.fault == "newer" {
				if err := attempt(); err == nil || !strings.Contains(err.Error(), "disable protection") {
					t.Fatalf("expected pre-move refusal: %v", err)
				}
				assertState(nil, true, tc.fault == "newer", false, 0, 0)
				if tc.fault == "newer" {
					row, err := repo.FindByID(ctx, vol.ID)
					if err != nil || row.MovingSince.Format(time.RFC3339Nano) != d7NewerStamp {
						t.Fatalf("cleanup changed another writer's mark: %+v %v", row, err)
					}
					assertHold(nil, true)
				} else {
					if err := attempt(); err != nil {
						t.Fatalf("clean no-move retry: %v", err)
					}
					row := assertState([]string{detach, move, destroy}, true, false, true, 1, 0)
					if row.ID != vol.ID || !row.CreatedAt.Equal(created) {
						t.Fatalf("clean retry changed row: %+v", row)
					}
				}
				return
			}
			if slices.Contains([]string{"taken", "changed", "slot", "expired", "expired-tx", "sql", "timeout", "commit"}, tc.fault) {
				// Existing retirement order: a successful provider destroy is not
				// authority to overwrite another row or mark during local follow.
				if err := attempt(); err == nil || !strings.Contains(err.Error(), "volume identity is unresolved") {
					t.Fatalf("expected hold before archive: %v", err)
				}
				if tc.fault == "commit" {
					row := assertState([]string{detach, move, destroy}, true, false, true, 0, 0)
					v := row.Data["volume"].(map[string]any)
					if !lost.dropped.Load() || row.ID != vol.ID || row.ExternalID != d7NewVol || !row.CreatedAt.Equal(created) || v["pveUUID"] != d7HolderUUID || v[pve.VolumeLabel] != "named-volume" {
						t.Fatalf("commit not proved by independent readback: %+v", row)
					}
					if err := attempt(); err == nil {
						t.Fatal("retry incorrectly accepted a missing VM")
					}
					assertState([]string{detach, move, destroy}, true, false, true, 0, 0)
					t.Logf("discarded COMMIT acknowledgement, proved original row=%s new disk=%s mark absent, no archive or replay", row.ID, row.ExternalID)
					return
				}
				dest := assertState([]string{detach, move, destroy}, true, true, tc.fault == "taken", 0, 0)
				if dest != nil && dest.ID != "other-volume" {
					t.Fatalf("replaced destination: %+v", dest)
				}
				src, err := repo.FindByID(ctx, vol.ID)
				if err != nil || src.ExternalID != d7OldVol || tc.fault == "changed" && src.MovingSince.Format(time.RFC3339Nano) != d7NewerStamp {
					t.Fatalf("replaced source or mark: %+v %v", src, err)
				}
				t.Logf("independent readback original row=%s old disk=%s mark=%s, no archive", src.ID, src.ExternalID, src.MovingSince.Format(time.RFC3339Nano))
				return
			}
			if strings.HasPrefix(tc.fault, "failed-") {
				var failed *pve.TaskFailedError
				if err := attempt(); !errors.As(err, &failed) {
					t.Fatalf("expected stopped failed task: %v", err)
				}
				var settled bool
				if err := db.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM "pveHolderOperation" WHERE upid=$1 AND state='FAILED' AND settled_at IS NOT NULL)`, d7MoveUPID).Scan(&settled); err != nil || !settled {
					t.Fatalf("missing failed task settlement: %t %v", settled, err)
				}
				writes := []string{detach, move}
				assertState(writes, true, tc.fault != "failed-present", false, 0, 0)
				if tc.fault != "failed-present" {
					assertHold(writes, true)
				}
				return
			}
			assertFinalVolume := func(row *cloud.CloudResource, keepID bool) {
				t.Helper()
				v := row.Data["volume"].(map[string]any)
				t.Logf("physical disk %s -> %s, size=%v; row %s -> %s; name %q -> %q; createdAt %s -> %s; label=%v",
					oldVol, row.ExternalID, v["size"], vol.ID, row.ID, "named-volume", v["name"], created, row.CreatedAt, v[pve.VolumeLabel])
				if row.ExternalID != newVol || intAny(v["size"]) != 4 || intAny(v["vmid"]) != 201 || v["slot"] != "unused0" || v["storage"] != store || row.CreatedAt == nil {
					t.Fatalf("kept disk did not land at the holder with expected identity/size: %+v", row)
				}
				if keepID {
					if row.ID != vol.ID || !row.CreatedAt.Equal(created) || v[pve.VolumeLabel] != "named-volume" || v["name"] != "named-volume" {
						t.Fatalf("lost original volume identity, billing start or label: %+v", row)
					}
				} else if row.ID == vol.ID || !row.CreatedAt.After(created) || v[pve.VolumeLabel] != nil || v["name"] != "vm-201-disk-0" {
					t.Fatalf("expected a replacement volume with a fresh start date and generated name: %+v", row)
				}
			}
			if tc.fault == "media-drift" {
				if err := attempt(); err == nil {
					t.Fatal("retired despite a marked disk no longer selected by the mover")
				} else {
					t.Logf("refused before destroy: %v", err)
				}
				assertState(nil, true, true, false, 0, 0)
				return
			}
			if tc.fault == "media-unknown" || tc.fault == "media-conflict" || tc.fault == "media-untracked" {
				if err := attempt(); err == nil {
					t.Errorf("ambiguous or untracked disk admitted: %v", mock.snapshot())
				} else {
					t.Logf("refused before effects: %v", err)
				}
				assertState(nil, tc.fault != "media-untracked", false, false, 0, 0)
				return
			}
			if tc.fault == "" || strings.HasPrefix(tc.fault, "media-") {
				if err := attempt(); err != nil {
					t.Fatal(err)
				}
				writes := []string{detach, move, destroy}
				if slot == "unused0" {
					writes = []string{move, destroy}
				}
				row := assertState(writes, true, false, true, 1, 0)
				assertFinalVolume(row, true)
				if v := row.Data["volume"].(map[string]any); v["status"] != "available" || v["pveUUID"] != d7HolderUUID {
					t.Fatalf("kept volume unavailable or wrong carrier: %+v", row)
				}
				if err := attempt(); !errors.Is(err, cloud.ErrRowGone) {
					t.Fatalf("replay after archive: %v", err)
				}
				assertState(writes, true, false, true, 1, 0)
				return
			}
			if err := attempt(); err == nil {
				t.Fatal("lost ownership returned success")
			} else {
				t.Logf("old attempt: %v", err)
			}
			if !mock.lossObserved() {
				t.Fatal("fault did not cancel the in-flight request")
			}
			pending := func() *pve.HolderOperation {
				op, err := ops.Pending(ctx, d7Scope)
				if err != nil {
					t.Fatal(err)
				}
				return op
			}
			wasMoved, wasMarked := tc.fault != "mark", !strings.HasPrefix(tc.name, "legacy_unmarked_")
			if !wasMarked {
				// Model the old binary's normal clear after holder-only loss. Test
				// setup only: the new guarded handler must not infer this row's owner.
				if _, err := db.Pool.Exec(ctx, `UPDATE "cloudResource" SET doc=doc-'movingSince' WHERE id=$1`, vol.ID); err != nil {
					t.Fatal(err)
				}
			}
			wantPending := tc.fault == "move" || tc.fault == "holder"
			var writes []string
			if wasMoved {
				writes = []string{detach, move}
			}
			assertState(writes, true, wasMarked, false, 0, 0)
			if op := pending(); (op != nil) != wantPending || op != nil && (op.State != "OBSERVING" || string(op.UPID) != d7MoveUPID || op.Proof.Kind != "move") {
				t.Fatalf("unexpected operation after loss: %+v", op)
			}
			mock.releaseFault(t)
			reconcile := func() error {
				_, err := providers.Reconcile(ctx, ps.VolumeSyncProvider("", "p1", nil), repo, "svc", time.Now().UTC())
				return err
			}
			if err := reconcile(); err == nil || !strings.Contains(err.Error(), map[bool]string{true: "unresolved holder operation", false: "resource move is unresolved"}[wantPending]) {
				t.Fatalf("unresolved state did not fence volume reconcile: %v", err)
			}
			assertState(writes, true, wasMarked, false, 0, 0)
			if wantPending {
				// The parent admission cancellation does not release a holder lease
				// with a pending intent. Model elapsed time on the test-owned lease;
				// its pending journal is unchanged and still fences replay.
				if tc.fault == "move" {
					if err := attempt(); err == nil || !strings.Contains(err.Error(), "Another volume operation owns this project") {
						t.Fatalf("early retry before holder lease expiry: %v", err)
					} else {
						t.Logf("early retry, before holder lease expiry: %v", err)
					}
					if op := pending(); op == nil || string(op.UPID) != d7MoveUPID {
						t.Fatalf("early retry changed pending move evidence: %+v", op)
					}
					assertState(writes, true, true, false, 0, 0)
					var unexpired bool
					if err := db.Pool.QueryRow(ctx, `SELECT until_at>clock_timestamp() FROM "operationLease" WHERE name=$1`, d7Scope).Scan(&unexpired); err != nil || !unexpired {
						t.Fatalf("unsettled move did not retain holder lease: %t %v", unexpired, err)
					}
					if tag, err := db.Pool.Exec(ctx, `UPDATE "operationLease" SET until_at=clock_timestamp()-interval '1 second' WHERE name=$1`, d7Scope); err != nil || tag.RowsAffected() != 1 {
						t.Fatalf("advance private holder lease expiry: %v %v", tag, err)
					}
				}
				if err := attempt(); err == nil || !strings.Contains(err.Error(), "settled. Refresh before requesting a new change") {
					t.Fatalf("recovery-only first replay: %v", err)
				} else {
					t.Logf("recovery-only replay: %v", err)
				}
				if op := pending(); op != nil {
					t.Fatalf("known-task proof did not settle the journal: %+v", op)
				}
				assertState(writes, true, wasMarked, false, 0, 0)
				if wasMarked {
					if err := reconcile(); err == nil || !strings.Contains(err.Error(), "resource move is unresolved") {
						t.Fatalf("mark did not independently fence reconcile after journal settlement: %v", err)
					}
					assertState(writes, true, true, false, 0, 0)
				}
			} else if !wasMoved {
				assertHold(nil, true)
				// The documented compare-and-clear path affects only the observed mark.
				var stamp string
				if err := db.Pool.QueryRow(ctx, `SELECT doc->>'movingSince' FROM "cloudResource" WHERE id=$1`, vol.ID).Scan(&stamp); err != nil {
					t.Fatal(err)
				}
				for _, s := range []string{"stale observation", stamp} {
					tag, err := db.Pool.Exec(ctx, `UPDATE "cloudResource" SET doc = doc - 'movingSince' WHERE id=$1 AND doc->>'movingSince'=$2`, vol.ID, s)
					if err != nil || (tag.RowsAffected() == 1) != (s == stamp) {
						t.Fatalf("conditional repair: %v %v", tag, err)
					}
				}
				if err := reconcile(); err != nil {
					t.Fatalf("proved reconcile after repair on unmoved disk: %v", err)
				}
				assertState(nil, true, false, false, 0, 0)
			}
			if tc.name == "legacy_unmarked_sync_before_retry" {
				// An independent sync can still reconcile an unmarked legacy move.
				if err := reconcile(); err != nil {
					t.Fatalf("sync after unmarked settlement: %v", err)
				}
				row := assertState(writes, false, false, true, 0, 1)
				assertFinalVolume(row, false)
				return
			}
			if wasMoved {
				assertHold(writes, wasMarked)
				return
			}
			if err := attempt(); err != nil {
				t.Fatalf("clean follow-up: %v", err)
			}
			row := assertState([]string{detach, move, destroy}, true, false, true, 1, 0)
			assertFinalVolume(row, true)
			if err := attempt(); !errors.Is(err, cloud.ErrRowGone) {
				t.Fatalf("replay after archive: %v", err)
			}
			assertState([]string{detach, move, destroy}, true, false, true, 1, 0)
		})
	}
}

const d7NewerStamp = "2031-02-03T04:05:06.123456789Z"

// Drop only PostgreSQL's successful COMMIT acknowledgement for the transaction
// that writes the holder ID. The server has sent CommandComplete, but pgx sees EOF.
type d7LostCommit struct{ dropped atomic.Bool }
type d7Wire struct {
	net.Conn
	lost  *d7LostCommit
	armed atomic.Bool
}

func (w *d7Wire) Read(p []byte) (int, error) {
	n, err := w.Conn.Read(p)
	if w.armed.Load() && bytes.Contains(p[:n], []byte("COMMIT\x00")) && w.lost.dropped.CompareAndSwap(false, true) {
		_ = w.Conn.Close()
		return 0, io.EOF
	}
	return n, err
}
func (*d7LostCommit) TraceQueryStart(ctx context.Context, c *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(q.SQL, `UPDATE "cloudResource"`) {
		for _, arg := range q.Args {
			if raw, ok := arg.(string); ok && strings.Contains(raw, d7NewVol) {
				c.PgConn().Conn().(*d7Wire).armed.Store(true)
			}
		}
	}
	return ctx
}
func (*d7LostCommit) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type d7RecoveryPVE struct {
	t                                              *testing.T
	roles                                          *d7RoleFixture
	oldVol, newVol                                 string
	db                                             *pgdoc.DB
	ops                                            *pve.HolderOperationRepo
	fault                                          string
	site                                           pvetest.BackupSite
	mu                                             sync.Mutex
	detached, moved, destroyed, injected, canceled bool
	writes                                         []string
}

func (f *d7RecoveryPVE) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.writes)
}

func (f *d7RecoveryPVE) lossObserved() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.injected && f.canceled
}

func (f *d7RecoveryPVE) releaseFault(t *testing.T) {
	t.Helper()
	if f.fault != "holder" {
		if tag, err := f.db.Pool.Exec(t.Context(), `UPDATE "shedLock" SET doc=jsonb_set(doc,'{lockUntil}',to_jsonb((clock_timestamp() - interval '1 second')::text)) WHERE id=$1 AND doc->>'lockedBy'='d7-recovery-successor'`, d7Lease); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("release synthetic successor: %v %v", tag, err)
		}
	}
}

func (f *d7RecoveryPVE) lose(r *http.Request) {
	ctx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
	defer cancel()
	if f.fault == "holder" {
		if tag, err := f.db.Pool.Exec(ctx, `UPDATE "operationLease" SET until_at=clock_timestamp()-interval '1 second' WHERE name=$1`, d7Scope); err != nil || tag.RowsAffected() != 1 {
			f.t.Errorf("expire project holder: %v %v", tag, err)
			return
		}
	} else {
		// Model a new owner after expiry by replacing both acquisition identity
		// fields. The old owner's real ShedLock renewal discovers the loss.
		if tag, err := f.db.Pool.Exec(ctx, `UPDATE "shedLock" SET doc=doc || jsonb_build_object('lockedBy','d7-recovery-successor','lockedAt',clock_timestamp()::text) WHERE id=$1`, d7Lease); err != nil || tag.RowsAffected() != 1 {
			f.t.Errorf("replace admission acquisition: %v %v", tag, err)
			return
		}
	}
	f.injected = true
	select {
	case <-r.Context().Done():
		f.canceled = true
	case <-ctx.Done():
		f.t.Error("in-flight PVE request was not canceled by the observed lease loss")
	}
}

func (f *d7RecoveryPVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data := func(value string) { fmt.Fprint(w, `{"data":`+value+`}`) }
	const holder = `{"id":"qemu/201","type":"qemu","vmid":201,"node":"pve1","pool":"tp-p1","name":"holder","status":"stopped","tags":"pc-holder","maxcpu":1,"maxmem":16777216,"maxdisk":0}`
	const vm = `{"id":"qemu/101","type":"qemu","vmid":101,"node":"pve1","pool":"tp-p1","name":"web","status":"stopped","maxcpu":1,"maxmem":1073741824,"maxdisk":8589934592}`
	const task = "/api2/json/nodes/pve1/tasks/"
	key := r.Method + " " + r.URL.Path
	if f.roles != nil && f.roles.serve(f, key, w, r, data) {
		return
	}
	switch key {
	case "GET " + p8BackupPath:
		if q := r.URL.Query(); q.Get("content") != "backup" || q.Get("vmid") != "101" {
			f.t.Errorf("unexpected backup scope: %v", q)
		}
		f.site.ServeHTTP(w, r)
	case "GET /api2/json/storage":
		data(`[{"storage":"pbs","type":"pbs","shared":1,"content":"backup","server":"fake-pbs","datastore":"primary"}]`)
	case "GET /api2/json/nodes/pve1/storage":
		data(`[{"storage":"pbs","type":"pbs","shared":1,"active":1,"enabled":1,"content":"backup"}]`)
	case "GET /api2/json/cluster/resources":
		if r.URL.Query().Get("type") == "storage" {
			data(`[{"type":"storage","storage":"pbs","node":"pve1","status":"available","shared":1}]`)
		} else if f.destroyed {
			data(`[` + holder + `]`)
		} else {
			data(`[` + vm + `,` + holder + `]`)
		}
	case "GET /api2/json/pools/tp-p1":
		members := holder
		if !f.destroyed {
			members = vm + "," + holder
		}
		data(`{"poolid":"tp-p1","members":[` + members + `]}`)
	case "GET /api2/json/nodes":
		data(`[{"node":"pve1","status":"online"}]`)
	case "GET /api2/json/cluster/status":
		data(`[{"type":"node","name":"pve1","online":1}]`)
	case "GET /api2/json/cluster/replication", "GET /api2/json/cluster/ha/resources", "GET " + task[:len(task)-1], "GET " + p8VMPath + "/pending", "GET " + d7HolderPath + "/pending":
		data(`[]`)
	case "GET /api2/json/access/permissions":
		switch path := r.URL.Query().Get("path"); path {
		case "/pool/tp-p1":
			data(`{"/pool/tp-p1":{"Pool.Audit":1,"VM.Audit":1}}`)
		case "/vms/201":
			data(`{"/vms/201":{"VM.Audit":0}}`)
		case "/nodes":
			data(`{"/nodes":{"Sys.Audit":1}}`)
		case "/":
			data(`{"/":{"Sys.Audit":1}}`)
		default:
			f.site.ServeHTTP(w, r)
		}
	case "GET " + p8VMPath + "/status/current":
		if f.fault == "settled" && !f.injected && f.moved {
			var proof bool
			if err := f.db.Pool.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM "pveHolderOperation" WHERE upid=$1 AND state='SUCCEEDED' AND settled_at IS NOT NULL)`, d7MoveUPID).Scan(&proof); err != nil || !proof {
				f.t.Errorf("missing committed move settlement before retirement continuation: %t %v", proof, err)
				return
			}
			f.lose(r)
			return
		}
		data(`{"status":"stopped","name":"web"}`)
	case "GET " + p8VMPath + "/config":
		if f.destroyed {
			http.Error(w, "gone", http.StatusForbidden)
			return
		}
		if f.fault == "failed-unknown" && f.detached && !f.injected {
			var failed bool
			if err := f.db.Pool.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM "pveHolderOperation" WHERE upid=$1 AND state='FAILED' AND settled_at IS NOT NULL)`, d7MoveUPID).Scan(&failed); err != nil {
				f.t.Error(err)
			}
			if failed {
				f.injected = true
				http.Error(w, "source unreadable after settlement", http.StatusForbidden)
				return
			}
		}
		if (f.fault == "mark" || f.fault == "refused" || f.fault == "newer") && !f.injected {
			var marked bool
			if err := f.db.Pool.QueryRow(r.Context(), `SELECT doc ? 'movingSince' FROM "cloudResource" WHERE id='volume-row'`).Scan(&marked); err != nil {
				f.t.Errorf("read committed mark: %v", err)
			}
			if marked {
				if f.fault != "mark" {
					f.injected = true
					if f.fault == "newer" {
						if _, err := f.db.Pool.Exec(r.Context(), `UPDATE "cloudResource" SET doc=jsonb_set(doc,'{movingSince}',to_jsonb($1::text)) WHERE id='volume-row'`, d7NewerStamp); err != nil {
							f.t.Error(err)
						}
					}
					http.Error(w, "refused", http.StatusForbidden)
					return
				}
				f.lose(r)
				return
			}
		}
		cfg := `"name":"web","boot":"order=scsi0","scsi0":"z:vm-101-disk-0,size=8G","smbios1":"uuid=` + d7VMUUID + `"`
		if f.fault == "media-cd" {
			cfg = `"name":"web","boot":"order=ide2;ide3;scsi0;scsi1","scsi0":"cloudinit-fast:vm-101-disk-0,size=8G","ide2":"z:vm-101-cloudinit,media=cdrom","ide3":"iso:iso/pcseed-101-fixture.iso,media=cdrom","smbios1":"uuid=` + d7VMUUID + `"`
		}
		if !f.moved {
			slot := "scsi1"
			if f.detached {
				slot = "unused0"
			}
			media := map[string]string{"media-unknown": ",media=unknown", "media-conflict": ",media=cdrom,media=disk"}[f.fault]
			if f.fault == "media-drift" {
				var marked bool
				if err := f.db.Pool.QueryRow(r.Context(), `SELECT doc ? 'movingSince' FROM "cloudResource" WHERE id='volume-row'`).Scan(&marked); err != nil {
					f.t.Error(err)
				}
				if marked {
					media = ",media=cdrom"
				}
			}
			cfg += fmt.Sprintf(`,%q:%q`, slot, f.oldVol+",size=4G"+media)
		}
		data(`{` + cfg + `}`)
	case "GET " + d7HolderPath + "/config":
		if f.fault == "expired" && f.destroyed && !f.injected {
			f.injected = true
			if tag, err := f.db.Pool.Exec(r.Context(), `UPDATE "operationLease" SET until_at=clock_timestamp()-interval '1 second' WHERE name=$1`, d7Scope); err != nil || tag.RowsAffected() != 1 {
				f.t.Errorf("expire before follow: %v %v", tag, err)
			}
		}
		cfg := `"name":"holder","tags":"pc-holder","smbios1":"uuid=` + d7HolderUUID + `"`
		if f.fault == "slot" && f.destroyed {
			cfg += `,"unused0":"z:vm-201-disk-9,size=4G"`
		} else if f.moved {
			cfg += `,"unused0":"` + f.newVol + `,size=4G"`
		}
		data(`{` + cfg + `}`)
	case "POST " + p8VMPath + "/config":
		f.writes = append(f.writes, "detach")
		if err := r.ParseForm(); err != nil || r.Form.Get("delete") != "scsi1" || f.detached || f.moved || f.destroyed {
			f.t.Errorf("unexpected detach: %v %v", r.Form, err)
		}
		f.detached = true
		data(fmt.Sprintf(`%q`, d7DetachUPID))
	case "POST " + p8VMPath + "/move_disk":
		f.writes = append(f.writes, "move")
		if strings.HasPrefix(f.fault, "media-") {
			var marked bool
			if err := f.db.Pool.QueryRow(r.Context(), `SELECT doc ? 'movingSince' AND doc->>'externalId'=$1 FROM "cloudResource" WHERE id='volume-row'`, f.oldVol).Scan(&marked); err != nil || !marked {
				f.t.Errorf("missing committed mark on exact disk %s: %t %v", f.oldVol, marked, err)
			}
		}
		if err := r.ParseForm(); err != nil || r.Form.Get("target-vmid") != "201" || r.Form.Get("target-disk") != "unused0" || r.Form.Get("disk") != "unused0" || !f.detached || f.moved || f.destroyed {
			f.t.Errorf("unexpected move: %v %v", r.Form, err)
		}
		f.moved = f.fault != "failed-present" && f.fault != "failed-unknown"
		data(fmt.Sprintf(`%q`, d7MoveUPID))
	case "DELETE " + p8VMPath:
		f.writes = append(f.writes, "destroy")
		switch f.fault {
		case "taken":
			now := time.Now().UTC()
			other := &cloud.CloudResource{ID: "other-volume", ServiceID: "svc", ProjectID: "p1", ExternalID: d7NewVol, Type: cloud.TypeVolume, CreatedAt: &now}
			if err := f.db.C("cloudResource").Upsert(r.Context(), other.ID, other); err != nil {
				f.t.Error(err)
			}
		case "changed":
			if _, err := f.db.Pool.Exec(r.Context(), `UPDATE "cloudResource" SET doc=jsonb_set(doc,'{movingSince}',to_jsonb($1::text)) WHERE id='volume-row'`, d7NewerStamp); err != nil {
				f.t.Error(err)
			}
		}
		if !f.moved || f.destroyed {
			f.t.Error("destroy dispatched without preserved data or a second time")
		}
		f.destroyed = true
		data(fmt.Sprintf(`%q`, d7DestroyUPID))
	case "GET " + task + d7MoveUPID + "/status":
		if strings.HasPrefix(f.fault, "failed-") {
			data(`{"status":"stopped","exitstatus":"failed"}`)
			return
		}
		if (f.fault == "move" || f.fault == "holder") && !f.injected {
			op, err := f.ops.Pending(r.Context(), d7Scope)
			if err != nil || op == nil || op.State != "OBSERVING" || string(op.UPID) != d7MoveUPID || !f.moved {
				f.t.Errorf("missing committed move reply at injection: %+v %v", op, err)
				return
			}
			f.lose(r)
			return
		}
		data(`{"status":"stopped","exitstatus":"OK"}`)
	case "GET /api2/json/nodes/pve1/qemu/101/snapshot":
		data(`[{"name":"current"}]`)
	case "GET " + task + d7DetachUPID + "/status", "GET " + task + d7DestroyUPID + "/status":
		data(`{"status":"stopped","exitstatus":"OK"}`)
	default:
		if r.Method != http.MethodGet {
			f.writes = append(f.writes, key)
		}
		f.t.Errorf("unexpected loopback PVE request: %s (%s)", key, r.URL.RawQuery)
		http.NotFound(w, r)
	}
}
