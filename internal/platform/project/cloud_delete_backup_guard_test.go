package project

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/pvetest"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	p8BackupPath    = "/api2/json/nodes/pve1/storage/pbs/content"
	p8OldBackupPath = "/api2/json/nodes/pve2/storage/pbs/content"
	p8VMPath        = "/api2/json/nodes/pve1/qemu/101"
	p8UUID          = "11111111-1111-4111-8111-000000000101"
	p8Pinned        = "&type=SERVER&ifNoBackups=true&ifServerUUID="
	p8Archive       = `{"volid":"pbs:backup/vm/101/2026-01-01T12:00:00Z","content":"backup","vmid":101,"notes":"proxcloud project=p1 service=svc server=web"}`
	p8Unrelated     = `{"data":[
		{"volid":"pbs:backup/vm/101/2026-01-01T12:00:00Z","content":"backup","vmid":101,"notes":"proxcloud project=p11 service=svc server=web"},
		{"volid":"pbs:backup/vm/101/2026-01-02T12:00:00Z","content":"backup","vmid":101,"notes":"proxcloud project=p1 service=other server=web"}
	]}`
)

// Tests the request boundary, using the actual handler and repositories. The PVE
// server is loopback-only; the SQL fixture uses net.Pipe, not a database or DSN
// from the environment. All writes are recorded, including unsuccessful ones.
func TestCloudDeleteIfNoBackups(t *testing.T) {
	for _, tc := range []struct {
		name, inventory                                                                       string
		query, row, provider                                                                  string
		inventoryStatus                                                                       int
		wantStatus                                                                            int // zero means any explicit conflict/unavailable refusal
		guard                                                                                 bool
		cancelBefore                                                                          bool
		cancelInventory                                                                       bool
		repeat                                                                                bool
		wantArchive                                                                           bool
		dataVolume                                                                            bool
		deleteVolumes                                                                         bool
		noInventory, multiProvider, noLock, vmMissing, vmReplaced, holdBackupLock, cancelLock bool
		vmUUIDMissing, interruptedClaim, cancelAfterCommit                                    bool
		vmHidden                                                                              bool // the VM runs and the token does not see it
		activeTask, lateInventory                                                             string
		visibility, disappear, destroyResult                                                  string
		keepVolume                                                                            bool
		rebuildFirst, deleteFirst, cancelAdmission, loseAdmission                             bool
		activeRebuild, noJournal, noAdmission                                                 bool
		topology                                                                              string
		bootDrive                                                                             string
		pendingAtDestroy                                                                      bool
	}{
		// The same drive is ambiguous for retention but not for explicit
		// cascade. Both paths refuse contradictory media.
		{name: "guarded_keep_rechecks_pending_before_destroy", guard: true, inventory: `{"data":[]}`, pendingAtDestroy: true, wantStatus: 409},
		{name: "guarded_keep_requires_unambiguous_media", guard: true, inventory: `{"data":[]}`, dataVolume: true, bootDrive: "z:cloudinit"},
		{name: "guarded_explicit_cascade_uses_original_media_check", guard: true, inventory: `{"data":[]}`, dataVolume: true, deleteVolumes: true, bootDrive: "z:cloudinit", wantStatus: 202},
		{name: "guarded_explicit_cascade_refuses_conflicting_media", guard: true, query: "&ifNoBackups=true&deleteVolumes=true", inventory: `{"data":[]}`, dataVolume: true, bootDrive: "z:vm-101-disk-0,media=disk,media=cdrom"},
		{name: "rebuild_first_keep", rebuildFirst: true, guard: true, inventory: `{"data":[]}`, wantStatus: 202, dataVolume: true, keepVolume: true},
		{name: "rebuild_first_cascade", rebuildFirst: true, guard: true, inventory: `{"data":[]}`, wantStatus: 202, dataVolume: true, deleteVolumes: true},
		{name: "active_rebuild_keep", activeRebuild: true, guard: true, inventory: `{"data":[]}`, wantStatus: 202, dataVolume: true, keepVolume: true},
		{name: "active_rebuild_cascade", activeRebuild: true, guard: true, inventory: `{"data":[]}`, wantStatus: 202, dataVolume: true, deleteVolumes: true},
		{name: "missing_rebuild_journal", noJournal: true, guard: true, noInventory: true, wantStatus: 503},
		{name: "missing_rebuild_admission", noAdmission: true, guard: true, noInventory: true, wantStatus: 503},
		{name: "kept_volume_follows_after_failed_destroy", guard: true, inventory: `{"data":[]}`, dataVolume: true, keepVolume: true, destroyResult: "failed"},
		{name: "rebuild_first_legacy_absent", rebuildFirst: true, inventory: `{"data":[` + p8Archive + `]}`, wantStatus: 202, wantArchive: true},
		{name: "rebuild_first_legacy_false", rebuildFirst: true, query: "&ifNoBackups=false", inventory: `{"data":[` + p8Archive + `]}`, wantStatus: 202, wantArchive: true},
		{name: "delete_first_keeps_admission_through_archive", deleteFirst: true, guard: true, inventory: `{"data":[]}`, wantStatus: 202, dataVolume: true, keepVolume: true, cancelAfterCommit: true},
		{name: "cancel_waiting_for_rebuild_admission", cancelAdmission: true, guard: true, noInventory: true, dataVolume: true},
		{name: "lose_rebuild_admission_after_stop", loseAdmission: true, guard: true, inventory: `{"data":[]}`},
		{name: "owned_backup", guard: true, inventory: `{"data":[` + p8Archive + `]}`, wantStatus: 409, dataVolume: true},
		{name: "owned_backup_retries", guard: true, inventory: `{"data":[` + p8Archive + `]}`, wantStatus: 409, dataVolume: true, repeat: true},
		{name: "empty_inventory", guard: true, inventory: `{"data":[]}`, wantStatus: 202, visibility: "empty"},
		{name: "migrated_vm_local_archives_left_on_old_node", guard: true, topology: "local", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true, dataVolume: true},
		{name: "configured_store_missing_from_definitions", guard: true, topology: "missing", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "shared_store_without_backup_content", guard: true, topology: "non_backup", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "storage_definition_read_error", guard: true, topology: "definition_error", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "storage_status_read_error", guard: true, topology: "status_error", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "storage_only_active_on_old_node", guard: true, topology: "old_node_only", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "contradictory_shared_flag", guard: true, topology: "contradicts", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "duplicate_storage_definition", guard: true, topology: "duplicate", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "local_directory_marked_shared", guard: true, topology: "local_flagged_shared", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "unknown_backend_marked_shared", guard: true, topology: "unknown_backend", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "pbs_definition_implicitly_shared", guard: true, topology: "missing_flag", inventory: `{"data":[]}`, wantStatus: 202},
		{name: "store_with_lists_in_any_order", guard: true, topology: "lists", inventory: `{"data":[]}`, wantStatus: 202},
		{name: "nfs_definition_implicitly_shared", guard: true, topology: "nfs", inventory: `{"data":[]}`, wantStatus: 202},
		{name: "cephfs_definition_implicitly_shared", guard: true, topology: "cephfs", inventory: `{"data":[]}`, wantStatus: 202},
		{name: "node_direct_inactive_despite_available_census", guard: true, topology: "direct_inactive", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true, dataVolume: true},
		{name: "node_direct_disabled_despite_available_census", guard: true, topology: "direct_disabled", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "node_direct_not_shared_despite_shared_census", guard: true, topology: "direct_local", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "node_direct_backend_type_mismatch", guard: true, topology: "direct_type", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "node_direct_unavailable", guard: true, topology: "direct_error", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "node_direct_missing_store", guard: true, topology: "direct_missing", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "node_direct_duplicate_store", guard: true, topology: "direct_duplicate", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "node_direct_partial_status", guard: true, topology: "direct_partial", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "node_direct_drifts_after_inventory", guard: true, topology: "direct_drift", inventory: `{"data":[]}`, wantStatus: 503},
		{name: "pbs_missing_server", guard: true, topology: "pbs_missing_server", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "pbs_blank_datastore", guard: true, topology: "pbs_blank_datastore", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "nfs_missing_server", guard: true, topology: "nfs_missing_server", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "nfs_missing_export", guard: true, topology: "nfs_missing_export", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "nfs_relative_export", guard: true, topology: "nfs_relative_export", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "cephfs_implicit_integrated_cluster_unproven", guard: true, topology: "cephfs_implicit_cluster", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "cephfs_implicit_filesystem_unproven", guard: true, topology: "cephfs_implicit_fs", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "live_shared_flag_missing", guard: true, topology: "live_flag_missing", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "live_shared_flag_malformed", guard: true, topology: "live_flag_malformed", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "duplicate_current_node_status", guard: true, topology: "status_duplicate", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "current_node_storage_inactive", guard: true, topology: "inactive", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "current_node_excluded_by_store", guard: true, topology: "restricted", inventory: `{"data":[]}`, wantStatus: 503, noInventory: true},
		{name: "storage_backing_changes_during_inventory", guard: true, topology: "backing_changes", inventory: `{"data":[]}`, wantStatus: 503},
		{name: "storage_disables_during_inventory", guard: true, topology: "disables", inventory: `{"data":[]}`, wantStatus: 503},
		{name: "legacy_omission_local_store", topology: "local_legacy", inventory: `{"data":[]}`, wantStatus: 202},
		{name: "empty_inventory_keeps_volume", guard: true, inventory: `{"data":[]}`, wantStatus: 202, dataVolume: true, keepVolume: true},
		{name: "hidden_archive_returns_200_empty", guard: true, wantStatus: 503, visibility: "hidden", noInventory: true, dataVolume: true},
		{name: "missing_storage_grant", guard: true, wantStatus: 503, visibility: "store_audit_only", noInventory: true},
		{name: "malformed_permission_reply", guard: true, wantStatus: 503, visibility: "invalid_permissions", noInventory: true},
		{name: "authorization_changes_during_inventory", guard: true, wantStatus: 503, visibility: "grant_lost_after_read", inventory: `{"data":[]}`},
		{name: "disappears_after_inventory_before_effects", guard: true, inventory: `{"data":[]}`, disappear: "inventory", wantStatus: 409, dataVolume: true},
		{name: "disappears_after_stop", guard: true, inventory: `{"data":[]}`, disappear: "stop", wantStatus: 409},
		{name: "disappears_resolving_for_dispatch", guard: true, inventory: `{"data":[]}`, disappear: "dispatch", wantStatus: 409},
		{name: "destroy_without_upid", guard: true, inventory: `{"data":[]}`, destroyResult: "missing"},
		{name: "destroy_wrong_upid", guard: true, inventory: `{"data":[]}`, destroyResult: "wrong_vm"},
		{name: "destroy_task_failure", guard: true, inventory: `{"data":[]}`, destroyResult: "failed"},
		{name: "destroy_task_unverifiable", guard: true, inventory: `{"data":[]}`, destroyResult: "uncertain"},
		{name: "destroy_response_lost_refuses_replay", guard: true, inventory: `{"data":[]}`, destroyResult: "lost"},
		{name: "destroy_task_ok_vm_still_in_pool", guard: true, inventory: `{"data":[]}`, destroyResult: "still_present"},
		{name: "forbidden_inventory", guard: true, inventoryStatus: 403, dataVolume: true},
		{name: "unavailable_inventory", guard: true, inventoryStatus: 500, dataVolume: true},
		{name: "malformed_inventory", guard: true, inventory: `{"data":[`, dataVolume: true},
		{name: "wrong_inventory_type", guard: true, inventory: `{"data":{}}`, dataVolume: true},
		{name: "missing_inventory", guard: true, inventory: `{}`, dataVolume: true},
		{name: "null_inventory", guard: true, inventory: `{"data":null}`, dataVolume: true},
		{name: "unlabelled_archive", guard: true, inventory: `{"data":[` + strings.Replace(p8Archive, "proxcloud project=p1 service=svc server=web", "", 1) + `]}`, dataVolume: true},
		{name: "incomplete_archive", guard: true, inventory: `{"data":[{}]}`, dataVolume: true},
		{name: "legacy_archive_unreadable_on_shared_store", guard: true, inventory: `{"data":[` + strings.Replace(p8Archive, "service=svc ", "", 1) + `]}`, dataVolume: true, multiProvider: true},
		{name: "backup_task_running", guard: true, inventory: `{"data":[]}`, activeTask: "vzdump", wantStatus: 409, dataVolume: true},
		{name: "restore_task_running", guard: true, inventory: `{"data":[]}`, activeTask: "qmrestore", wantStatus: 409, dataVolume: true},
		{name: "cancel_before_inventory", guard: true, inventory: `{"data":[]}`, cancelBefore: true, dataVolume: true},
		{name: "cancel_during_inventory", guard: true, inventory: `{"data":[]}`, cancelInventory: true, dataVolume: true},
		{name: "unrelated_backups", guard: true, inventory: p8Unrelated, wantStatus: 202},
		{name: "late_archive_not_purged", guard: true, inventory: `{"data":[]}`, lateInventory: `{"data":[` + p8Archive + `]}`, wantStatus: 202},
		{name: "backup_create_holds_lock", guard: true, inventory: `{"data":[` + p8Archive + `]}`, wantStatus: 409, dataVolume: true, holdBackupLock: true},
		{name: "cancel_waiting_for_backup_lock", guard: true, inventory: `{"data":[]}`, noInventory: true, dataVolume: true, holdBackupLock: true, cancelLock: true},
		{name: "interrupted_backup_claim", guard: true, noInventory: true, dataVolume: true, interruptedClaim: true},
		{name: "cancel_after_retirement_starts", guard: true, inventory: `{"data":[]}`, wantStatus: 202, cancelAfterCommit: true},
		{name: "non_server", guard: true, query: "&ifNoBackups=true", row: `{"projectId":"p1","serviceId":"svc","externalId":"101","type":"IMAGE"}`, wantStatus: 400, noInventory: true},
		{name: "non_pve_provider", guard: true, provider: `{"config":{"provider":"ceph-s3"}}`, wantStatus: 400, noInventory: true},
		{name: "missing_provider", guard: true, provider: "missing", wantStatus: 503, noInventory: true},
		{name: "unconfigured_backup_store", guard: true, provider: `{"config":{"provider":"proxmox"}}`, wantStatus: 503, noInventory: true},
		{name: "missing_coordination_lock", guard: true, noLock: true, wantStatus: 503, noInventory: true},
		{name: "pending_migration", guard: true, row: `{"projectId":"p1","serviceId":"svc","externalId":"101","type":"SERVER","pendingMigration":"handover"}`, wantStatus: 409, noInventory: true},
		{name: "failed_create_row", guard: true, row: `{"projectId":"p1","serviceId":"svc","externalId":"pc-build-test","type":"SERVER","data":{"server":{"status":"ERROR"}}}`, wantStatus: 409, noInventory: true},
		{name: "missing_vm", guard: true, vmMissing: true, wantStatus: 503, noInventory: true},
		{name: "hidden_vm", vmHidden: true, wantStatus: 409, noInventory: true, dataVolume: true},
		{name: "hidden_vm_guarded", guard: true, vmHidden: true, wantStatus: 409, noInventory: true, dataVolume: true},
		{name: "missing_vm_uuid", guard: true, vmUUIDMissing: true, wantStatus: 409, noInventory: true},
		{name: "missing_cached_uuid", guard: true, row: `{"projectId":"p1","serviceId":"svc","externalId":"101","type":"SERVER"}`, wantStatus: 409, noInventory: true},
		{name: "different_vm_uuid", guard: true, vmReplaced: true, wantStatus: 409, noInventory: true},
		{name: "pinned_matching_server", guard: true, query: p8Pinned + p8UUID, inventory: `{"data":[]}`, wantStatus: 202},
		{name: "pinned_stale_plan", guard: true, query: p8Pinned + "11111111-1111-4111-8111-000000000102", inventory: `{"data":[]}`, wantStatus: 409, noInventory: true},
		{name: "pinned_missing_row_uuid", guard: true, query: p8Pinned + p8UUID, row: `{"projectId":"p1","serviceId":"svc","externalId":"101","type":"SERVER"}`, wantStatus: 409, noInventory: true},
		{name: "pinned_replaced_live_vm", guard: true, query: p8Pinned + p8UUID, vmReplaced: true, wantStatus: 409, noInventory: true},
		{name: "pinned_backup_exists", guard: true, query: p8Pinned + p8UUID, inventory: `{"data":[` + p8Archive + `]}`, wantStatus: 409},
		{name: "pinned_wrong_provider", guard: true, query: p8Pinned + p8UUID, row: `{"projectId":"p1","serviceId":"other","externalId":"101","type":"SERVER","data":{"pveUUID":"` + p8UUID + `"}}`, wantStatus: 409, noInventory: true},
		{name: "pinned_without_backup_guard", query: "&type=SERVER&ifServerUUID=" + p8UUID, wantStatus: 400, noInventory: true},
		{name: "pinned_disabled_guard", query: "&type=SERVER&ifNoBackups=false&ifServerUUID=" + p8UUID, wantStatus: 400, noInventory: true},
		{name: "pinned_implicit_type", guard: true, query: "&ifNoBackups=true&ifServerUUID=" + p8UUID, wantStatus: 400, noInventory: true},
		{name: "pinned_cascade", guard: true, query: p8Pinned + p8UUID + "&deleteVolumes=true", wantStatus: 400, noInventory: true},
		{name: "pinned_bad_encoding", guard: true, query: p8Pinned + "%zz", wantStatus: 400, noInventory: true},
		{name: "pinned_duplicate_uuid", guard: true, query: p8Pinned + p8UUID + "&%69fServerUUID=" + p8UUID, wantStatus: 400, noInventory: true},
		{name: "pinned_separator", guard: true, query: "&unused=1;ifServerUUID=" + p8UUID, wantStatus: 400, noInventory: true},
		{name: "invalid_flag", query: "&ifNoBackups=%zz", wantStatus: 400, noInventory: true},
		{name: "duplicate_flag", query: "&ifNoBackups=false&%69fNoBackups=true", wantStatus: 400, noInventory: true},
		{name: "semicolon_flag", query: "&unused=ignored;ifNoBackups=true", wantStatus: 400, noInventory: true},
		{name: "semicolon_after_bare_flag", query: "&ifNoBackups;unused=ignored", wantStatus: 400, noInventory: true},
		{name: "capitalized_boolean", query: "&ifNoBackups=True", wantStatus: 400, noInventory: true},
		{name: "empty_flag", query: "&ifNoBackups=", wantStatus: 400, noInventory: true},
		{name: "legacy_does_not_need_the_seed_claim", interruptedClaim: true, inventory: `{"data":[` + p8Archive + `]}`, wantStatus: 202, wantArchive: true},
		{name: "legacy_omission", inventory: `{"data":[` + p8Archive + `]}`, wantStatus: 202, wantArchive: true},
		{name: "legacy_omission_keeps_volume", inventory: `{"data":[` + p8Archive + `]}`, wantStatus: 202, wantArchive: true, dataVolume: true, keepVolume: true},
		{name: "legacy_omission_with_volume_cascade", inventory: `{"data":[` + p8Archive + `]}`, wantStatus: 202, wantArchive: true, dataVolume: true, deleteVolumes: true},
		{name: "legacy_false", query: "&ifNoBackups=false", inventory: `{"data":[` + p8Archive + `]}`, wantStatus: 202, wantArchive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			log := &p8DeleteLog{}
			auditDone := make(chan struct{}, 1)
			db, fakeLock := p8FakeDB(t, log, tc.dataVolume, tc.keepVolume, auditDone, tc.row, tc.provider, tc.multiProvider)
			if tc.interruptedClaim {
				fakeLock.claim.Store(`{"claim":"stale-backup-operation"}`)
			}
			inventoryCanceled := make(chan struct{}, 1)
			var stopped, destroyed bool // protected by the fixture mutex
			var detached, moved bool
			var inventoryRead bool
			var topologyProbe bool
			var vmListsAfterStop int
			var backupVisible atomic.Bool
			var requests atomic.Int32
			stopReached, resumeStop := make(chan struct{}), make(chan struct{})
			backupDispatched, completeBackup := make(chan struct{}), make(chan struct{})
			var completeOnce sync.Once
			defer completeOnce.Do(func() { close(completeBackup) })
			var mu sync.Mutex
			const upid = "UPID:pve1:0:0:0:x:101:u:"
			const destroyUPID = "UPID:pve1:0:0:0:qmdestroy:101:u:"
			const holderPath = "/api2/json/nodes/pve1/qemu/201"
			const holderRow = `{"id":"qemu/201","type":"qemu","vmid":201,"node":"pve1","pool":"tp-p1","name":"holder","status":"stopped","tags":"pc-holder","maxcpu":1,"maxmem":16777216,"maxdisk":0}`
			const holderMember = `{"id":"qemu/201","type":"qemu","vmid":201,"node":"pve1"}`
			storeType := "pbs"
			if strings.HasPrefix(tc.topology, "nfs") {
				storeType = "nfs"
			} else if strings.HasPrefix(tc.topology, "cephfs") {
				storeType = "cephfs"
			}
			site := &pvetest.BackupSite{Stores: map[string]string{"pbs": "backup"}, ACL: map[string]map[string][]string{
				"fake": {"/storage/pbs": {"Datastore.AllocateSpace"}, "/vms/101": {"VM.Backup"}},
			}}
			if tc.visibility == "hidden" {
				site.ACL["fake"]["/vms/101"] = []string{"VM.Audit"}
				site.Backups = map[string][]pvetest.Backup{"pbs": {{VMID: 101, CTime: 1, Notes: "proxcloud project=p1 service=svc server=web"}}}
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodGet, p8BackupPath+"?content=backup&vmid=101", nil)
				r.Header.Set("Authorization", "PVEAPIToken=fake=fixture")
				site.ServeHTTP(w, r)
				if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"data":[]}` {
					t.Fatalf("fixture did not reproduce filtering: %d %s", w.Code, w.Body)
				}
			}
			if tc.visibility == "store_audit_only" {
				site.ACL["fake"]["/storage/pbs"] = []string{"Datastore.Audit"}
			}
			vmCfg := `{"boot":"order=scsi0","scsi0":"z:vm-101-disk-0,size=8G","smbios1":"uuid=11111111-1111-4111-8111-000000000101"}`
			if tc.bootDrive != "" {
				vmCfg = strings.Replace(vmCfg, "z:vm-101-disk-0,size=8G", tc.bootDrive, 1)
			}
			if tc.vmReplaced {
				vmCfg = strings.Replace(vmCfg, "000000000101", "000000000102", 1)
			}
			if tc.vmUUIDMissing {
				vmCfg = strings.Replace(vmCfg, `,"smbios1":"uuid=11111111-1111-4111-8111-000000000101"`, "", 1)
			}
			if tc.dataVolume {
				vmCfg = strings.TrimSuffix(vmCfg, "}") + `,"scsi1":"z:vm-101-disk-1,size=4G"}`
			}
			serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				key := r.Method + " " + r.URL.Path
				if key == "POST /api2/json/nodes/pve1/vzdump" && tc.holdBackupLock && !tc.cancelLock {
					close(backupDispatched)
					select {
					case <-completeBackup:
					case <-r.Context().Done():
						return
					}
					backupVisible.Store(true)
					fmt.Fprintf(w, `{"data":%q}`, upid)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if r.Method != http.MethodGet {
					log.add(key)
				}
				switch key {
				case "GET " + p8BackupPath:
					if tc.holdBackupLock && !tc.cancelLock && !backupVisible.Load() {
						fmt.Fprint(w, `{"data":[]}`) // CREATE_BACKUP's own capacity preflight
						return
					}
					log.add("inventory")
					inventoryRead = true
					if tc.guard && !topologyProbe && len(fakeLock.held) != 1 {
						t.Error("guarded inventory was read without the backup-create lock")
					}
					q := r.URL.Query()
					if q.Get("vmid") != "101" || q.Get("content") != "backup" {
						t.Errorf("unscoped backup inventory query: %v", q)
					}
					if tc.cancelInventory {
						cancel()
						select {
						case <-r.Context().Done():
							select {
							case inventoryCanceled <- struct{}{}:
							default:
							}
							return
						case <-time.After(time.Second): // baseline detached client must not hang the test
						}
					}
					if tc.inventoryStatus != 0 {
						w.WriteHeader(tc.inventoryStatus)
						return
					}
					if tc.visibility == "empty" || tc.visibility == "hidden" {
						site.ServeHTTP(w, r)
						return
					}
					if stopped && tc.lateInventory != "" {
						fmt.Fprint(w, tc.lateInventory)
					} else {
						fmt.Fprint(w, tc.inventory)
					}
				case "GET " + p8OldBackupPath:
					if tc.topology != "local" || r.URL.Query().Get("vmid") != "101" || r.URL.Query().Get("content") != "backup" {
						t.Error("unexpected read of the old node's backup store")
					}
					fmt.Fprint(w, `{"data":[`+p8Archive+`]}`)
				case "GET /api2/json/storage":
					if !topologyProbe && (!tc.guard || len(fakeLock.held) != 1) {
						t.Error("storage settings read outside the guarded backup-create lock")
					}
					def := `{"storage":"pbs","type":"pbs","shared":1,"content":"backup","server":"fake-pbs","datastore":"primary"}`
					switch storeType {
					case "nfs":
						def = `{"storage":"pbs","type":"nfs","content":"backup","server":"fake-nfs","export":"/fake/backups"}`
					case "cephfs":
						def = `{"storage":"pbs","type":"cephfs","content":"backup","monhost":"fake-ceph","fs-name":"fakefs"}`
					}
					switch tc.topology {
					case "pbs_missing_server", "nfs_missing_server":
						def = strings.Replace(def, `,"server":"fake-`+storeType+`"`, "", 1)
					case "pbs_blank_datastore":
						def = strings.Replace(def, `"datastore":"primary"`, `"datastore":"  "`, 1)
					case "nfs_missing_export":
						def = strings.Replace(def, `,"export":"/fake/backups"`, "", 1)
					case "nfs_relative_export":
						def = strings.Replace(def, `/fake/backups`, `fake/backups`, 1)
					case "cephfs_implicit_cluster":
						def = strings.Replace(def, `,"monhost":"fake-ceph"`, "", 1)
					case "cephfs_implicit_fs":
						def = strings.Replace(def, `,"fs-name":"fakefs"`, "", 1)
					case "local", "local_legacy":
						def = `{"storage":"pbs","type":"dir","shared":0,"content":"backup"}`
					case "local_flagged_shared":
						def = `{"storage":"pbs","type":"dir","shared":1,"content":"backup"}`
					case "unknown_backend":
						def = strings.Replace(def, `"type":"pbs"`, `"type":"unknown"`, 1)
					case "missing_flag":
						def = strings.Replace(def, `,"shared":1`, "", 1)
					case "lists":
						def = strings.Replace(def, `"content":"backup"`, `"content":"backup,images,iso,snippets,vztmpl","nodes":"pve1,pve2,pve3"`, 1)
					case "restricted":
						def = strings.TrimSuffix(def, "}") + `,"nodes":"pve2"}`
					case "non_backup":
						def = strings.Replace(def, `"content":"backup"`, `"content":"iso"`, 1)
					case "missing":
						def = strings.Replace(def, `"storage":"pbs"`, `"storage":"other"`, 1)
					case "definition_error":
						w.WriteHeader(http.StatusForbidden)
						return
					case "duplicate":
						def += "," + def
					case "backing_changes":
						if inventoryRead {
							def = strings.Replace(def, `"primary"`, `"replacement"`, 1)
						}
					case "disables":
						if inventoryRead {
							def = strings.TrimSuffix(def, "}") + `,"disable":1}`
						}
					}
					fmt.Fprint(w, `{"data":[`+def+`]}`)
				case "GET /api2/json/nodes/pve1/storage":
					if !tc.guard || len(fakeLock.held) != 1 {
						t.Error("direct node status read outside the guarded backup-create lock")
					}
					row := `{"storage":"pbs","type":"` + storeType + `","active":1,"enabled":1,"shared":1,"content":"backup"}`
					switch tc.topology {
					case "direct_inactive":
						row = strings.Replace(row, `"active":1`, `"active":0`, 1)
					case "direct_disabled":
						row = strings.Replace(row, `"enabled":1`, `"enabled":0`, 1)
					case "direct_local":
						row = strings.Replace(row, `"shared":1`, `"shared":0`, 1)
					case "direct_type":
						row = strings.Replace(row, `"type":"pbs"`, `"type":"nfs"`, 1)
					case "direct_error":
						w.WriteHeader(http.StatusInternalServerError)
						return
					case "direct_missing":
						row = strings.Replace(row, `"storage":"pbs"`, `"storage":"other"`, 1)
					case "direct_duplicate":
						row += "," + row
					case "direct_partial":
						row = strings.Replace(row, `,"enabled":1`, "", 1)
					case "direct_drift":
						if inventoryRead {
							row = strings.Replace(row, `"active":1`, `"active":0`, 1)
						}
					}
					fmt.Fprint(w, `{"data":[`+row+`]}`)
				case "GET /api2/json/cluster/resources":
					if r.URL.Query().Get("type") == "storage" {
						if !topologyProbe && (!tc.guard || len(fakeLock.held) != 1) {
							t.Error("storage status read outside the guarded backup-create lock")
						}
						row := `{"type":"storage","storage":"pbs","node":"pve1","status":"available","shared":1}`
						switch tc.topology {
						case "status_error":
							w.WriteHeader(http.StatusInternalServerError)
							return
						case "old_node_only":
							row = strings.Replace(row, "pve1", "pve2", 1)
						case "contradicts":
							row = strings.Replace(row, `"shared":1`, `"shared":0`, 1)
						case "live_flag_missing":
							row = strings.Replace(row, `,"shared":1`, "", 1)
						case "live_flag_malformed":
							row = strings.Replace(row, `"shared":1`, `"shared":"yes"`, 1)
						case "status_duplicate":
							row += "," + row
						case "inactive":
							row = strings.Replace(row, `"status":"available"`, `"status":"unknown"`, 1)
						case "local":
							row = strings.Replace(row, `"shared":1`, `"shared":0`, 1)
							row += "," + strings.Replace(row, "pve1", "pve2", 1)
						}
						fmt.Fprint(w, `{"data":[`+row+`]}`)
						return
					}
					if stopped && r.URL.Query().Get("type") == "vm" {
						vmListsAfterStop++
					}
					vanished := tc.disappear == "inventory" && inventoryRead || tc.disappear == "stop" && stopped || tc.disappear == "dispatch" && vmListsAfterStop >= 2
					if tc.vmMissing || tc.vmHidden || destroyed && !tc.keepVolume || vanished || r.URL.Query().Get("type") != "vm" {
						fmt.Fprint(w, `{"data":[]}`)
					} else if destroyed {
						fmt.Fprint(w, `{"data":[`+holderRow+`]}`)
					} else {
						row := `{"id":"qemu/101","type":"qemu","vmid":101,"node":"pve1","pool":"tp-p1","name":"web","status":"running","maxcpu":1,"maxmem":16777216,"maxdisk":8589934592}`
						if tc.keepVolume {
							row += "," + holderRow
						}
						fmt.Fprint(w, `{"data":[`+row+`]}`)
					}
				case "GET /api2/json/cluster/nextid":
					if tc.vmMissing || destroyed {
						fmt.Fprintf(w, `{"data":%q}`, r.URL.Query().Get("vmid"))
						return
					}
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"errors":{"vmid":"VM 101 already exists"}}`)
				case "GET " + holderPath + "/status/current":
					fmt.Fprint(w, `{"data":{"status":"stopped","name":"holder","tags":"pc-holder"}}`)
				case "GET " + p8VMPath + "/status/current":
					status := "running"
					if stopped {
						status = "stopped"
					}
					fmt.Fprintf(w, `{"data":{"status":%q,"name":"web"}}`, status)
				case "GET " + p8VMPath + "/config":
					if tc.cancelBefore {
						log.add("cancel before inventory")
						cancel()
					}
					cfg := vmCfg
					if moved {
						cfg = strings.Replace(cfg, `,"scsi1":"z:vm-101-disk-1,size=4G"`, "", 1)
					} else if detached {
						cfg = strings.Replace(cfg, `"scsi1"`, `"unused0"`, 1)
					}
					fmt.Fprintf(w, `{"data":%s}`, cfg)
				case "GET " + holderPath + "/config":
					cfg := `"name":"holder","tags":"pc-holder","smbios1":"uuid=11111111-1111-4111-8111-000000000201"`
					if moved {
						cfg += `,"unused0":"z:vm-201-disk-0,size=4G"`
					}
					fmt.Fprint(w, `{"data":{`+cfg+`}}`)
				case "POST " + p8VMPath + "/config":
					_ = r.ParseForm()
					if !tc.keepVolume || r.Form.Get("delete") != "scsi1" || !stopped {
						t.Errorf("unexpected fake detach request: %v", r.Form)
					}
					detached = true
					fmt.Fprintf(w, `{"data":%q}`, upid)
				case "POST " + p8VMPath + "/move_disk":
					_ = r.ParseForm()
					if !tc.keepVolume || !detached || r.Form.Get("target-vmid") != "201" || r.Form.Get("target-disk") != "unused0" || r.Form.Get("disk") != "unused0" {
						t.Errorf("unexpected fake disk move request: %v", r.Form)
					}
					moved = true
					fmt.Fprintf(w, `{"data":%q}`, upid)
				case "GET " + p8VMPath + "/pending":
					if tc.pendingAtDestroy && vmListsAfterStop >= 2 {
						log.add("pending at destroy")
						fmt.Fprint(w, `{"data":[{"key":"scsi2","pending":"z:vm-101-disk-2"}]}`)
						return
					}
					fmt.Fprint(w, `{"data":[]}`)
				case "GET " + p8VMPath + "/snapshot":
					fmt.Fprint(w, `{"data":[{"name":"current","description":"You are here!"}]}`)
				case "GET " + holderPath + "/pending":
					fmt.Fprint(w, `{"data":[]}`)
				case "GET /api2/json/cluster/replication", "GET /api2/json/cluster/ha/resources":
					fmt.Fprint(w, `{"data":[]}`)
				case "GET /api2/json/nodes":
					fmt.Fprint(w, `{"data":[{"node":"pve1","status":"online"}]}`)
				case "GET /api2/json/pools/tp-p1":
					if destroyed && tc.keepVolume {
						fmt.Fprint(w, `{"data":{"poolid":"tp-p1","members":[`+holderMember+`]}}`)
					} else if destroyed && tc.destroyResult != "still_present" {
						fmt.Fprint(w, `{"data":{"poolid":"tp-p1","members":[]}}`)
					} else {
						fmt.Fprint(w, `{"data":{"poolid":"tp-p1","members":[{"id":"qemu/101","type":"qemu","vmid":101,"node":"pve1"}]}}`)
					}
				case "GET /api2/json/access/permissions":
					if tc.visibility == "invalid_permissions" && r.URL.Query().Get("path") == "/storage/pbs" {
						fmt.Fprint(w, `{"data":{"/storage/pbs":{"Datastore.AllocateSpace":null}}}`)
					} else if tc.visibility == "grant_lost_after_read" && inventoryRead && r.URL.Query().Get("path") == "/vms/101" {
						fmt.Fprint(w, `{"data":{"/vms/101":{}}}`)
					} else if r.URL.Query().Get("path") == "/pool/tp-p1" {
						fmt.Fprint(w, `{"data":{"/pool/tp-p1":{"Pool.Audit":1}}}`)
					} else if r.URL.Query().Get("path") == "/vms/201" && tc.keepVolume {
						fmt.Fprint(w, `{"data":{"/vms/201":{"VM.Audit":0}}}`)
					} else {
						site.ServeHTTP(w, r)
					}
				case "GET /api2/json/nodes/pve1/tasks":
					q := r.URL.Query()
					if q.Get("source") != "active" || q.Get("vmid") != "101" {
						t.Errorf("unscoped task query: %v", q)
					}
					if tc.activeTask != "" && q.Get("typefilter") == tc.activeTask {
						fmt.Fprint(w, `{"data":[{"id":"101","upid":"running"}]}`)
					} else {
						fmt.Fprint(w, `{"data":[]}`)
					}
				case "GET /api2/json/nodes/pve1/vzdump/extractconfig":
					w.WriteHeader(500)
				case "POST " + p8VMPath + "/status/stop":
					if tc.loseAdmission {
						// Disconnect first. Renewal must continue, and only the rejected
						// HoldWork renewal (lease/4 = 15s) may interrupt this request.
						fakeLock.loseLease.Store(true)
						cancel()
						select {
						case <-r.Context().Done():
							if fakeLock.loseLease.Load() {
								t.Error("client disconnect canceled effects before lease loss")
							}
						case <-time.After(20 * time.Second):
							t.Error("admission loss did not interrupt the in-flight stop")
						}
						fmt.Fprintf(w, `{"data":%q}`, upid)
						return
					}
					if !tc.pendingAtDestroy && tc.topology != "local" && tc.wantStatus != http.StatusAccepted && tc.disappear != "stop" && tc.disappear != "dispatch" && tc.destroyResult == "" {
						http.Error(w, "fake stop tripwire", 500)
						return
					}
					stopped = true
					if tc.cancelAfterCommit {
						cancel()
					}
					if tc.deleteFirst {
						close(stopReached)
						select {
						case <-resumeStop:
						case <-r.Context().Done():
							return
						}
					}
					fmt.Fprintf(w, `{"data":%q}`, upid)
				case "DELETE " + p8VMPath:
					if tc.guard && len(fakeLock.held) != 1 {
						t.Error("fake VM destroy was sent after releasing the backup-create lock")
					}
					destroyed = tc.destroyResult != "lost"
					switch tc.destroyResult {
					case "lost":
						w.WriteHeader(500)
					case "missing":
						fmt.Fprint(w, `{"data":null}`)
					case "wrong_vm":
						fmt.Fprintf(w, `{"data":%q}`, strings.Replace(destroyUPID, ":101:", ":102:", 1))
					default:
						fmt.Fprintf(w, `{"data":%q}`, destroyUPID)
					}
				case "DELETE " + p8BackupPath + "/pbs:backup/vm/101/2026-01-01T12:00:00Z":
					fmt.Fprintf(w, `{"data":%q}`, upid)
				case "GET /api2/json/nodes/pve1/tasks/" + upid + "/status":
					fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
				case "GET /api2/json/nodes/pve1/tasks/" + destroyUPID + "/status":
					switch tc.destroyResult {
					case "failed":
						fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"failed"}}`)
					case "uncertain":
						w.WriteHeader(404)
					default:
						fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
					}
				default:
					t.Errorf("unexpected fake PVE request %s", key)
					http.NotFound(w, r)
				}
			})
			backend := httptest.NewServer(pvetest.ShuffleLists(serve))
			defer backend.Close()
			timeout := 3
			if tc.loseAdmission {
				timeout = 25
			}
			client, err := pve.New(pve.Config{APIURL: backend.URL, TokenID: "fake", Secret: "fixture", TimeoutSeconds: timeout})
			if err != nil {
				t.Fatal(err)
			}
			if tc.topology == "local" {
				// Same two-node witness as the independent reproduction: both
				// readable stores are active, but only the old node has the archive.
				mu.Lock()
				topologyProbe = true
				mu.Unlock()
				caps, err := client.DetectStorage(ctx)
				cap := caps["pbs"]
				if err != nil || cap.Type != "dir" || cap.Shared || !cap.HasContent("backup") || !cap.Nodes["pve1"].Active || !cap.Nodes["pve2"].Active {
					t.Fatalf("invalid two-node topology fixture: %+v, %v", cap, err)
				}
				local, err := client.StorageContents(ctx, "pve1", "pbs", "backup", 101)
				if err != nil || local == nil || len(local) != 0 {
					t.Fatalf("current-node inventory is not a readable empty list: %+v, %v", local, err)
				}
				old, err := client.StorageContents(ctx, "pve2", "pbs", "backup", 101)
				if err != nil || len(old) != 1 || old[0].VMID != 101 || old[0].Notes != "proxcloud project=p1 service=svc server=web" {
					t.Fatalf("missing owned archive on previous node: %+v, %v", old, err)
				}
				mu.Lock()
				topologyProbe, inventoryRead = false, false
				log = &p8DeleteLog{}
				mu.Unlock()
				t.Log("VM 101 is on pve1; both local stores are active; pve1 returns an empty array and pve2 has its owned archive")
			}
			h := &Handler{
				serverRebuilds: db.C("pveServerRebuild"), sdnLock: lock.New(db),
				svc: &Service{repo: NewRepo(db)}, policy: NewPolicy(nil), cloud: cloud.NewRepo(db),
				esSvc: externalservice.NewService(externalservice.NewRepo(db), nil), audit: audit.NewService(audit.NewRepo(db), nil),
				pveFor: func(es *externalservice.ExternalService) (*pve.Service, error) {
					return &pve.Service{C: client, ServiceID: es.ID, PoolPrefix: "tp-"}, nil
				},
			}
			if (tc.guard || tc.interruptedClaim) && !tc.noLock {
				h.SetSeeds(NewSeedRepo(db, nil))
			}
			if tc.noJournal {
				h.serverRebuilds = nil
			}
			if tc.noAdmission {
				h.sdnLock = nil
			}
			router := chi.NewRouter()
			router.Delete("/project/{id}/cloud/{resourceId}", h.cloudDelete)
			path := "/project/p1/cloud/server-row?type=SERVER&serviceId=svc"
			if tc.query != "" {
				path = "/project/p1/cloud/server-row?serviceId=svc" + tc.query
			} else if tc.guard {
				path += "&ifNoBackups=true"
			}
			if tc.deleteVolumes {
				path += "&deleteVolumes=true"
			}
			ctx = httpx.WithRC(ctx, &httpx.RequestContext{Sub: "machine", ProjectToken: &httpx.ProjectToken{
				ProjectID: "p1", Level: "full", ServiceAccount: &httpx.ServiceAccount{ID: "machine", OrganizationID: "org1", Level: "full"},
			}})
			call := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodDelete, path, nil))
				return w
			}
			var outcomes []*httptest.ResponseRecorder
			if tc.activeRebuild {
				fakeLock.rebuilding.Store(true)
				w := call()
				if w.Code != 409 || !strings.Contains(w.Body.String(), "being rebuilt") || requests.Load() != 0 || len(fakeLock.waiting) != 0 || fakeLock.claim.Load() != nil || len(log.snapshot()) != 0 || fakeLock.vm.Load() {
					t.Fatalf("active rebuild: got %d %s, PVE requests=%d, seed waits=%d, events=%v", w.Code, w.Body, requests.Load(), len(fakeLock.waiting), log.snapshot())
				}
				fakeLock.rebuilding.Store(false)
			}
			if tc.rebuildFirst || tc.cancelAdmission {
				// Simulate REBUILD between acquiring the real admission and committing
				// its journal. A check outside the lock would miss this row.
				_, release, err := h.admitRebuild(t.Context(), "p1", "svc", "101")
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				answer := make(chan *httptest.ResponseRecorder, 1)
				go func() { answer <- call() }()
				select {
				case <-fakeLock.contended:
				case w := <-answer:
					t.Errorf("delete bypassed rebuild admission: %d, PVE requests=%d, seed waits=%d, events=%v", w.Code, requests.Load(), len(fakeLock.waiting), log.snapshot())
					answer <- w
				case <-time.After(2 * time.Second):
					t.Fatal("no delete admission attempt")
				}
				if tc.cancelAdmission {
					cancel()
					select {
					case <-answer:
					case <-time.After(time.Second):
						t.Fatal("client cancellation did not stop admission wait")
					}
					release()
				} else {
					fakeLock.rebuilding.Store(true)
					release()
					for _, w := range []*httptest.ResponseRecorder{<-answer, call()} {
						if w.Code != 409 || !strings.Contains(w.Body.String(), "being rebuilt") {
							t.Errorf("active rebuild: got %d %s, want rebuild conflict", w.Code, w.Body)
						}
					}
					fakeLock.rebuilding.Store(false) // the same request can now retire the VM
				}
				if requests.Load() != 0 || len(fakeLock.waiting) != 0 || fakeLock.claim.Load() != nil || len(log.snapshot()) != 0 || fakeLock.vm.Load() {
					t.Fatalf("before admission: PVE requests=%d, seed waits=%d, admission held=%t, events=%v", requests.Load(), len(fakeLock.waiting), fakeLock.vm.Load(), log.snapshot())
				}
				if tc.cancelAdmission {
					return
				}
			}
			if tc.deleteFirst {
				fakeLock.requireArchiveLock.Store(true)
				answer := make(chan *httptest.ResponseRecorder, 1)
				go func() { answer <- call() }()
				select {
				case <-stopReached:
				case w := <-answer:
					t.Fatalf("never reached stop: %d %s", w.Code, w.Body)
				case <-time.After(2 * time.Second):
					t.Fatal("never reached stop")
				}
				// The client has disconnected, but only a different VM may enter.
				other, done := context.WithTimeout(t.Context(), time.Second)
				defer done()
				if _, release, err := h.admitRebuild(other, "p1", "svc", "102"); err != nil {
					t.Errorf("other VM admission: %v", err)
				} else {
					release()
				}
				admitted := make(chan error, 1)
				go func() {
					try, cancel := context.WithTimeout(t.Context(), 3*time.Second)
					defer cancel()
					_, release, err := h.admitRebuild(try, "p1", "svc", "101")
					if err == nil {
						if !slices.Contains(log.snapshot(), "SQL DELETE server row") {
							err = fmt.Errorf("rebuild entered before server archival")
						}
						release()
					}
					admitted <- err
				}()
				select {
				case <-fakeLock.contended:
				case err := <-admitted:
					t.Errorf("no same-VM exclusion: %v", err)
					admitted <- err
				case <-time.After(time.Second):
					t.Error("no rebuild attempt")
				}
				close(resumeStop)
				outcomes = append(outcomes, <-answer)
				if err := <-admitted; err != nil {
					t.Error(err)
				}
			} else if tc.holdBackupLock {
				var backupOutcome chan error
				if tc.cancelLock {
					fakeLock.held <- struct{}{} // simulate a wait on another holder
				} else {
					backupOutcome = make(chan error, 1)
					ps := &pve.Service{C: client, ServiceID: "svc", PoolPrefix: "tp-", SeedArtifacts: pve.NewSeedArtifactRepo(db)}
					_, release, err := h.admitRebuild(t.Context(), "p1", "svc", "101") // as the CREATE_BACKUP action does
					if err != nil {
						t.Fatal(err)
					}
					go func() {
						defer release()
						backupOutcome <- ps.CreateServerBackup(ctx, "p1", "101", "pbs", pve.StorageCapability{
							Shared: true, Content: []string{"backup"}, Nodes: map[string]pve.StorageNodeState{"pve1": {Active: true, Total: 100 << 30, Avail: 90 << 30}},
						}, 0)
					}()
					select {
					case <-backupDispatched:
					case err := <-backupOutcome:
						t.Fatalf("fake backup did not dispatch: %v", err)
					case <-time.After(2 * time.Second):
						t.Fatal("fake backup did not reach its task barrier")
					}
					<-fakeLock.waiting // for the recovery pin alone
					if claim, _ := fakeLock.claim.Load().(string); len(fakeLock.held) != 0 || claim != "" {
						t.Errorf("a running backup holds the provider's seeds: lock %d, claim %q", len(fakeLock.held), claim)
					}
				}
				waits := fakeLock.contended // the admission, which the backup holds
				if tc.cancelLock {
					waits = fakeLock.waiting
				}
				answer := make(chan *httptest.ResponseRecorder, 1)
				go func() { answer <- call() }()
				select {
				case <-waits:
				case <-time.After(2 * time.Second):
					t.Error("guarded delete did not wait for the running backup or the provider lock")
				}
				if events := log.snapshot(); len(events) != 0 {
					t.Errorf("effects or inventory before acquiring the shared lock: %v", events)
				}
				if tc.cancelLock {
					cancel()
					select {
					case w := <-answer:
						outcomes = append(outcomes, w)
					case <-time.After(time.Second):
						t.Error("client cancellation did not stop waiting for the provider lock")
					}
				}
				if tc.cancelLock {
					<-fakeLock.held
				} else {
					completeOnce.Do(func() { close(completeBackup) })
					if err := <-backupOutcome; err != nil {
						t.Errorf("fake backup completion: %v", err)
					}
				}
				if len(outcomes) == 0 {
					outcomes = append(outcomes, <-answer)
				}
			} else {
				outcomes = append(outcomes, call())
			}
			if tc.repeat {
				outcomes = append(outcomes, call())
				var pair sync.WaitGroup
				var both [2]*httptest.ResponseRecorder
				start := make(chan struct{})
				for i := range both {
					pair.Go(func() { <-start; both[i] = call() })
				}
				close(start)
				pair.Wait()
				outcomes = append(outcomes, both[:]...)
			}
			for i, w := range outcomes {
				if w.Code == http.StatusAccepted {
					select {
					case <-auditDone: // join the accepted response's async audit fixture before cleanup
					case <-time.After(2 * time.Second):
						t.Error("accepted delete did not write an audit event to the fake store")
					}
				}
				canceled := tc.cancelBefore || tc.cancelInventory || tc.cancelLock // departed requester need not get an error body/status
				if tc.wantStatus != 0 && w.Code != tc.wantStatus || tc.wantStatus == 0 && !canceled && w.Code != 409 && w.Code/100 != 5 {
					t.Errorf("request %d: status %d, want %d (0 = conflict or unavailable); body=%s", i+1, w.Code, tc.wantStatus, w.Body)
				}
				if tc.guard && tc.wantStatus == 409 && strings.Contains(tc.inventory, p8Archive) {
					var response struct {
						Errors struct{ Details struct{ Reason string } }
					}
					if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.Errors.Details.Reason != "server_has_backups" {
						t.Errorf("missing backup conflict reason: %s", w.Body)
					}
				}
				if tc.name == "pinned_stale_plan" || tc.name == "pinned_wrong_provider" || tc.name == "pinned_missing_row_uuid" {
					var response struct {
						Errors struct{ Details struct{ Reason string } }
					}
					if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.Errors.Details.Reason != "server_identity_changed" {
						t.Errorf("missing identity conflict reason: %s", w.Body)
					}
				}
				if tc.topology != "" && tc.wantStatus == http.StatusServiceUnavailable &&
					!strings.Contains(w.Body.String(), "backup store backing and shared availability on its current node could not be verified") {
					t.Errorf("uncertain topology did not give a guard-specific refusal: %s", w.Body)
				}
			}
			if tc.destroyResult == "lost" {
				w := call()
				if w.Code/100 != 5 {
					t.Errorf("retry did not refuse the unresolved claim: %d %s", w.Code, w.Body)
				}
			}
			if tc.destroyResult != "" && (fakeLock.claim.Load() == nil || fakeLock.claim.Load() == "") {
				t.Error("uncertain destroy must retain its coordination record")
			}
			if fakeLock.vm.Load() || fakeLock.otherVM.Load() || fakeLock.loseLease.Load() {
				t.Error("VM admission leaked or expected renewal never ran")
			}
			if (tc.noJournal || tc.noAdmission) && (requests.Load() != 0 || len(fakeLock.waiting) != 0) {
				t.Error("provider or seed operation without rebuild coordination")
			}
			if strings.HasPrefix(tc.name, "pinned_") && tc.noInventory && !tc.vmReplaced && requests.Load() != 0 {
				t.Error("invalid or stale pin reached the provider")
			}
			events := log.snapshot()
			if tc.interruptedClaim && fakeLock.claim.Load() != `{"claim":"stale-backup-operation"}` {
				t.Error("guarded delete overwrote a previous unresolved backup claim")
			}
			reads := 0
			for _, e := range events {
				if e == "inventory" {
					reads++
				}
			}
			if tc.cancelBefore {
				if reads != 0 || !slices.Contains(events, "cancel before inventory") {
					t.Errorf("cancellation must stop before inventory (read %d times): %v", reads, events)
				}
			} else if tc.noInventory && reads != 0 {
				t.Errorf("unexpected inventory read: %v", events)
			} else if !tc.noInventory && reads < len(outcomes) {
				t.Errorf("only %d inventory reads for %d requests: %v", reads, len(outcomes), events)
			}
			if tc.cancelInventory {
				// The requester is gone; there need not be an HTTP error body or status.
				select {
				case <-inventoryCanceled:
				case <-time.After(time.Second):
					t.Error("canceling the request did not cancel the in-flight backup read")
				}
			}
			archive, destroy, stop, rowDelete := -1, -1, -1, -1
			partial := tc.keepVolume && tc.destroyResult != ""
			destroyCalls := 0
			for i, event := range events {
				if event == "inventory" || event == "cancel before inventory" || event == "pending at destroy" {
					continue
				}
				allowStop := tc.pendingAtDestroy || tc.disappear == "stop" || tc.disappear == "dispatch" || tc.destroyResult != "" || tc.loseAdmission
				allowMove := partial && slices.Contains([]string{"POST " + p8VMPath + "/config", "POST " + p8VMPath + "/move_disk", "SQL UPDATE cloudResource (volume or move mark)", "SQL DELETE placeholder rows only", "SQL FOLLOW data-volume-row"}, event)
				if tc.wantStatus != 202 && !allowMove && !(allowStop && event == "POST "+p8VMPath+"/status/stop") && !(tc.destroyResult != "" && event == "DELETE "+p8VMPath) {
					t.Errorf("refusal must precede every effect; observed %s", event)
				}
				switch {
				case strings.HasPrefix(event, "DELETE "+p8BackupPath+"/"):
					archive = i
				case event == "DELETE "+p8VMPath:
					destroy = i
					destroyCalls++
				case event == "POST "+p8VMPath+"/status/stop":
					stop = i
				case event == "SQL DELETE server row":
					rowDelete = i
				}
			}
			if tc.pendingAtDestroy && (stop < 0 || slices.Index(events, "pending at destroy") <= stop || destroyCalls != 0) {
				t.Errorf("expected final pending check after stop to refuse destroy: %v", events)
			}
			if tc.destroyResult != "" && destroyCalls != 1 {
				t.Errorf("expected exactly one destroy attempt, not %d: %v", destroyCalls, events)
			}
			if tc.loseAdmission && (stop < 0 || stop != len(events)-1) {
				t.Errorf("expected loss during stop with no further effects: %v", events)
			}
			if tc.wantStatus == 202 && !(slices.Index(events, "inventory") < stop && stop < destroy && destroy < rowDelete) {
				t.Errorf("expected inventory, then fake stop, destroy and row archive; got %v", events)
			}
			if tc.guard && tc.wantStatus == 202 && stop >= 0 && slices.Contains(events[stop+1:], "inventory") {
				t.Errorf("guarded retirement re-listed backups after the fake stop (legacy bulk path): %v", events)
			}
			if tc.wantArchive && !(stop < archive && archive < destroy && archive >= 0) || !tc.wantArchive && archive >= 0 {
				t.Errorf("unexpected archive deletion/order (want archive delete: %t): %v", tc.wantArchive, events)
			}
			if slices.Contains(events, "SQL DELETE volume row") != tc.deleteVolumes {
				t.Errorf("unexpected volume row removal (want cascade: %t): %v", tc.deleteVolumes, events)
			}
			if tc.keepVolume {
				move := slices.Index(events, "POST "+p8VMPath+"/move_disk")
				follow := slices.Index(events, "SQL FOLLOW data-volume-row")
				if !(stop < move && move < destroy && destroy < follow) || (!partial && follow >= rowDelete) || !fakeLock.volumeFollowed.Load() {
					t.Errorf("the synthetic data volume did not follow its disk on the same row: %v", events)
				}
			}
		})
	}
}

// The seed claim merge must preserve both rebuild-owner takeover and the
// non-journaled guarded destroy's fail-closed claim, which has no owner.
func TestGuardedDeleteSeedClaimOwnership(t *testing.T) {
	db, fake := p8FakeDB(t, &p8DeleteLog{}, false, false, nil, "", "", false)
	r := pve.NewSeedArtifactRepo(db)
	const old = `{"claim":"prior","owner":"rebuild-1","serviceId":"svc"}`
	fake.claim.Store(old)
	refuse := func(context.Context) error { return errors.New("unexpected admission") }
	for _, owner := range []string{"", "rebuild-2"} {
		if err := r.LockedBy(t.Context(), "svc", owner, refuse); !errors.Is(err, pve.ErrSeedOperationPending) || fake.claim.Load() != old {
			t.Fatalf("claim taken by %q: %v", owner, err)
		}
	}
	if err := r.LockedBy(t.Context(), "svc", "rebuild-1", func(context.Context) error {
		if claim := fake.claim.Load().(string); claim == old || !strings.Contains(claim, `"owner":"rebuild-1"`) {
			return errors.New("missing fresh claim of the original owner")
		}
		return nil
	}); err != nil || fake.claim.Load() != "" {
		t.Fatalf("original owner could not settle: %v", err)
	}
	err := r.Locked(t.Context(), "svc", func(context.Context) error { return fmt.Errorf("unconfirmed: %w", pve.ErrGuardedDestroyUncertain) })
	if !errors.Is(err, pve.ErrGuardedDestroyUncertain) || fake.claim.Load() == "" {
		t.Fatalf("uncertain destroy lost its claim: %v", err)
	}
	if err := r.LockedBy(t.Context(), "svc", "rebuild-1", refuse); !errors.Is(err, pve.ErrSeedOperationPending) {
		t.Fatalf("rebuild entered during uncertain destroy: %v", err)
	}
}

type p8DeleteLog struct {
	mu     sync.Mutex
	events []string
}

func (l *p8DeleteLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *p8DeleteLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

func p8FakeDB(t *testing.T, log *p8DeleteLog, dataVolume, keepVolume bool, auditDone chan<- struct{}, rowDoc, providerDoc string, multiProvider bool, flavorDocs ...string) (*pgdoc.DB, *p8FakeLock) {
	t.Helper()
	t.Setenv("PGSERVICE", "")
	conf, err := pgxpool.ParseConfig("postgres://fake:fixture@127.0.0.1:1/fake?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	conf.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	if rowDoc == "" {
		rowDoc = `{"projectId":"p1","serviceId":"svc","externalId":"101","type":"SERVER","data":{"pveUUID":"11111111-1111-4111-8111-000000000101"}}`
	}
	if providerDoc == "" {
		providerDoc = `{"config":{"provider":"proxmox","backupStorage":"pbs"}}`
	}
	var peers sync.WaitGroup
	var pipes sync.Mutex
	var connections []net.Conn
	closed := false
	lock := &p8FakeLock{held: make(chan struct{}, 1), waiting: make(chan struct{}, 8), contended: make(chan struct{}, 1)}
	volumeDoc := func() string {
		if lock.volumeFollowed.Load() {
			return `{"projectId":"p1","serviceId":"svc","externalId":"z:vm-201-disk-0","type":"VOLUME","data":{"volume":{"vmid":201,"storage":"z","size":4}}}`
		}
		return `{"projectId":"p1","serviceId":"svc","externalId":"z:vm-101-disk-1","type":"VOLUME","data":{"volume":{"vmid":101,"storage":"z","size":4,"pveUUID":"11111111-1111-4111-8111-000000000101"}}}`
	}
	conf.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		pipes.Lock()
		defer pipes.Unlock()
		if closed {
			return nil, net.ErrClosed
		}
		client, server := net.Pipe()
		connections = append(connections, server)
		peers.Go(func() {
			defer server.Close()
			var hasLock bool
			defer func() {
				if hasLock {
					<-lock.held
				}
			}()
			be := pgproto3.NewBackend(server, server)
			if _, err := be.ReceiveStartupMessage(); err != nil {
				return
			}
			be.Send(&pgproto3.AuthenticationOk{})
			be.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
			be.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if be.Flush() != nil {
				return
			}
			txStatus := byte('I')
			for {
				msg, err := be.Receive()
				if err != nil {
					return
				}
				var sql string
				switch q := msg.(type) {
				case *pgproto3.Query:
					sql = q.String
				case *pgproto3.Sync: // pgxpool pings an occasionally idle connection using Sync
					be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
					if be.Flush() != nil {
						return
					}
					continue
				default:
					return // termination closes the in-memory pipe
				}
				if strings.HasPrefix(sql, "begin") {
					txStatus = 'T'
				} else if sql == "commit" || sql == "rollback" {
					txStatus = 'I'
				}
				cols := []string(nil)
				var row [][]byte
				var readErr string
				doc := func(value string) { cols, row = []string{"doc"}, [][]byte{[]byte(value)} }
				empty := func() { cols = []string{"id", "doc"} }
				tag := strings.ToUpper(strings.Fields(sql)[0])
				writeAudit := false
				switch {
				case sql == "SELECT clock_timestamp()":
					cols, row = []string{"clock_timestamp"}, [][]byte{[]byte(time.Now().UTC().Format("2006-01-02 15:04:05.999999-07:00"))}
				case strings.HasPrefix(sql, `INSERT INTO "shedLock"`), strings.HasPrefix(sql, `UPDATE "shedLock"`):
					vm := &lock.vm
					if strings.Contains(sql, "'pve-rebuild-admission/svc/102'") {
						vm = &lock.otherVM
					} else if !strings.Contains(sql, "'pve-rebuild-admission/svc/101'") {
						t.Errorf("unexpected admission scope: %s", sql)
					}
					if tag == "INSERT" {
						tag = "INSERT 0 1"
						if !vm.CompareAndSwap(false, true) {
							tag = "INSERT 0 0"
							select {
							case lock.contended <- struct{}{}:
							default:
							}
						}
					} else if lock.loseLease.Swap(false) {
						vm.Store(false)
						tag = "UPDATE 0"
					} else if vm.Swap(false) {
						tag = "UPDATE 1"
					} else {
						tag = "UPDATE 0"
					}
				case strings.HasPrefix(sql, `SELECT id, doc FROM "pveServerRebuild"`):
					empty()
					if lock.rebuilding.Load() && strings.Contains(sql, "'{101}'") && strings.Contains(sql, "'svc'") && strings.Contains(sql, "'p1'") {
						row = [][]byte{[]byte("server-row"), []byte(`{"serviceId":"svc","projectId":"p1","externalId":"101","state":{"step":"remove-old"}}`)}
					}
				case strings.HasPrefix(sql, `SELECT id, doc FROM "flavor"`):
					empty()
					if len(flavorDocs) == 0 || flavorDocs[0] == "" {
						break
					}
					if flavorDocs[0] == "unavailable" {
						readErr = "fixture flavor read failed"
						break
					}
					row = [][]byte{[]byte("small"), []byte(flavorDocs[0])}
				case strings.HasPrefix(sql, `SELECT doc FROM "project"`):
					doc(`{"name":"project","status":"ENABLED","organizationId":"org1","services":[{"serviceId":"svc"}]}`)
				case strings.HasPrefix(sql, `SELECT doc FROM "externalService"`):
					switch providerDoc {
					case "unavailable":
						readErr = "fixture provider read failed"
					case "missing":
						cols = []string{"doc"}
					default:
						doc(providerDoc)
					}
				case strings.HasPrefix(sql, `SELECT doc FROM "cloudResource"`):
					// DeleteAndArchive re-reads the volume under its own row lock
					// for both explicit cascades and retained-volume moves.
					if dataVolume && strings.Contains(sql, "'data-volume-row'") {
						doc(volumeDoc())
					} else {
						doc(rowDoc)
					}
				case strings.HasPrefix(sql, `SELECT id, doc FROM "cloudResource"`):
					empty()
					if strings.Contains(sql, "'server-row'") && strings.Contains(sql, "'SERVER'") {
						row = [][]byte{[]byte("server-row"), []byte(rowDoc)}
					} else if keepVolume && strings.Contains(sql, "'z:vm-201-disk-0'") && lock.volumeFollowed.Load() && !strings.Contains(sql, "'data-volume-row'") {
						row = [][]byte{[]byte("data-volume-row"), []byte(volumeDoc())}
					} else if dataVolume && strings.Contains(sql, "'VOLUME'") {
						row = [][]byte{[]byte("data-volume-row"), []byte(volumeDoc())}
					}
				case strings.HasPrefix(sql, `SELECT doc FROM "meterState"`): // no lock was left
					cols = []string{"doc"}
				case strings.HasPrefix(sql, `SELECT EXISTS(SELECT 1 FROM "externalService"`):
					v := "f"
					if multiProvider {
						v = "t"
					}
					cols, row = []string{"exists"}, [][]byte{[]byte(v)}
				case strings.HasPrefix(sql, `SELECT EXISTS(SELECT 1 FROM "cloudResourceHistory"`):
					cols, row = []string{"exists"}, [][]byte{[]byte("f")}
				case strings.HasPrefix(sql, `SELECT pg_advisory_lock(`):
					if !strings.Contains(sql, "pve-seed:svc") {
						t.Errorf("server retirement did not use the backup-create lock: %s", sql)
					}
					select {
					case lock.waiting <- struct{}{}:
					default:
					}
					select {
					case lock.held <- struct{}{}:
						hasLock = true
					case <-time.After(4 * time.Second):
						t.Error("fixture advisory lock wait timed out")
						return
					}
					tag = "SELECT 1"
				case strings.HasPrefix(sql, `SELECT pg_advisory_unlock(`):
					if !hasLock {
						t.Error("fixture advisory unlock without ownership")
					} else {
						<-lock.held
						hasLock = false
					}
					cols, row = []string{"exists"}, [][]byte{[]byte("t")}
				case strings.HasPrefix(sql, `SELECT pg_advisory_xact_lock`):
					tag = "SELECT 1"
				case strings.HasPrefix(sql, `SELECT doc FROM "pveSeedOperation"`):
					cols = []string{"doc"}
					if claim, ok := lock.claim.Load().(string); ok && claim != "" {
						doc(claim)
					}
				case strings.HasPrefix(sql, `INSERT INTO "pveSeedOperation"`):
					_, encoded, found := strings.Cut(sql, `'\x`)
					encoded, _, _ = strings.Cut(encoded, "'")
					decoded, err := hex.DecodeString(encoded)
					if !found || err != nil || !strings.HasPrefix(string(decoded), `{"claim":`) {
						t.Error("fixture did not see a claim JSON document")
					} else {
						lock.claim.Store(string(decoded))
					}
					tag = "INSERT 0 1"
				case strings.HasPrefix(sql, `INSERT INTO "pveSeedRecoveryPin"`):
					tag = "INSERT 0 1" // only the fake backup-create fixture pins seed recovery
				case strings.HasPrefix(sql, `DELETE FROM "pveSeedOperation"`):
					lock.claim.Store("")
					tag = "DELETE 1"
				case strings.HasPrefix(sql, `SELECT id, doc FROM "pveServerSeed"`):
					empty()
				case strings.HasPrefix(sql, `CREATE TABLE IF NOT EXISTS`):
					tag = "CREATE TABLE"
				case strings.HasPrefix(sql, `UPDATE "cloudResource"`):
					if keepVolume && strings.Contains(sql, `"externalIdSince"`) && strings.Contains(sql, `"externalId":"z:vm-201-disk-0"`) && strings.Contains(sql, "'data-volume-row'") {
						lock.volumeFollowed.Store(true)
						log.add("SQL FOLLOW data-volume-row")
					} else {
						log.add("SQL UPDATE cloudResource (volume or move mark)")
					}
					tag = "UPDATE 1"
				case strings.HasPrefix(sql, `DELETE FROM "cloudResource"`):
					row := "server row"
					if keepVolume && strings.Contains(sql, "'z:vm-201-disk-0'") {
						row = "placeholder rows only"
					} else if strings.Contains(sql, "'data-volume-row'") {
						row = "volume row"
					}
					log.add("SQL DELETE " + row)
					tag = "DELETE 1"
				case strings.HasPrefix(sql, `DELETE FROM "access_grants"`) && strings.Contains(sql, "'{server-row}'"):
					tag = "DELETE 0"
				case strings.HasPrefix(sql, `DELETE FROM "server_egress_policies"`):
					log.add("SQL DELETE server egress policy")
					tag = "DELETE 0"
				case strings.HasPrefix(sql, `INSERT INTO "cloudResourceHistory"`):
					if lock.requireArchiveLock.Load() && !lock.vm.Load() {
						t.Error("history write after admission release")
					}
					log.add("SQL INSERT cloudResourceHistory")
					tag = "INSERT 0 1"
				case strings.HasPrefix(sql, `INSERT INTO "auditEvent"`):
					log.add("SQL INSERT auditEvent")
					tag, writeAudit = "INSERT 0 1", true
				case strings.HasPrefix(sql, "begin"), sql == "commit", sql == "rollback", sql == "-- ping":
				default:
					t.Errorf("unexpected fake database query %s", sql)
					log.add("SQL unexpected " + tag)
					be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "0A000", Message: "unexpected fixture query"})
				}
				if readErr != "" {
					be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "57014", Message: readErr})
					be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
					if be.Flush() != nil {
						return
					}
					continue
				}
				if len(cols) > 0 {
					fields := make([]pgproto3.FieldDescription, len(cols))
					for i, name := range cols {
						oid := uint32(25) // text, including the serialized document
						if name == "exists" {
							oid = 16 // bool
						}
						if name == "clock_timestamp" {
							oid = 1184 // timestamptz
						}
						fields[i] = pgproto3.FieldDescription{Name: []byte(name), DataTypeOID: oid, DataTypeSize: -1, TypeModifier: -1}
					}
					be.Send(&pgproto3.RowDescription{Fields: fields})
					if row != nil {
						be.Send(&pgproto3.DataRow{Values: row})
						tag = "SELECT 1"
					} else {
						tag = "SELECT 0"
					}
				}
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
				be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
				if be.Flush() != nil {
					return
				}
				if writeAudit {
					select {
					case auditDone <- struct{}{}:
					default:
					}
				}
			}
		})
		return client, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), conf)
	if err != nil {
		t.Fatal(err)
	}
	db := &pgdoc.DB{Pool: pool}
	t.Cleanup(func() {
		pipes.Lock()
		closed = true
		for _, conn := range connections {
			_ = conn.Close()
		}
		pipes.Unlock()
		_ = db.Close(context.Background())
		peers.Wait()
	})
	return db, lock
}

type p8FakeLock struct {
	requireArchiveLock                 atomic.Bool
	vm, otherVM, rebuilding, loseLease atomic.Bool
	contended                          chan struct{}
	held, waiting                      chan struct{}
	claim                              atomic.Value
	volumeFollowed                     atomic.Bool
}
