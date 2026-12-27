package project

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const migrationLease = time.Minute

// RunMigrations observes a running task once per turn. Even a long copy lets
// another store make progress and a cancel reach the task that is in flight.
func (h *Handler) RunMigrations(ctx context.Context) {
	var sweep time.Time
	for ctx.Err() == nil {
		if time.Now().After(sweep) {
			if err := h.expireMigrations(ctx, time.Now().UTC()); err != nil {
				slog.Warn("migration cleanup failed", "err", err)
			}
			sweep = time.Now().Add(time.Hour)
		}
		j, err := h.serverJobs.ClaimKinds(ctx, migrationLease, []string{durablejobs.Migration})
		if err == nil && j != nil {
			err = durablejobs.WithLease(ctx, migrationLease, func(rc context.Context) error {
				return h.serverJobs.Renew(rc, j, migrationLease)
			}, func(work context.Context) error { return h.runMigration(work, j) })
			if err == nil {
				continue
			}
		}
		if err != nil && ctx.Err() == nil {
			slog.Warn("migration worker", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (h *Handler) expireMigrations(ctx context.Context, now time.Time) error {
	var rows []Migration
	if err := h.migrations.Find(ctx, pgdoc.M{"state": "attention", "wasReady": false, "updatedAt": pgdoc.M{"$lte": now.Add(-7 * 24 * time.Hour)}}, &rows); err != nil {
		return err
	}
	for _, m := range rows {
		if m.unresolved() {
			if m.VM.Task.UPID == "" {
				continue
			}
			m.State = "cancelling" // Cleanup can read a disabled provider. Only MigrationAction changes the record.
			_, ps, err := h.migrationProvider(ctx, &m)
			if err != nil {
				continue
			}
			st, err := ps.C.TaskStatus(ctx, m.VM.Task.UPID)
			if err != nil || st.Status != "stopped" || st.ExitStatus == "" {
				continue
			}
		}
		if _, err := h.MigrationAction(ctx, m.ID, m.Revision, false); err != nil {
			return err
		}
	}
	return nil
}

// Called under Staging's pool/store lock, after the intent and before reading
// free space. Hold a finished copy for a minute while storage stats catch up.
func (h *Handler) migrationPending(ctx context.Context, self *Migration, pool, store, node string) (int64, bool, error) {
	var rows []Migration
	filter := pgdoc.M{"storage": store, "state": pgdoc.M{"$ne": "cancelled"}}
	if node != "" {
		filter["node"] = node
	}
	if err := h.migrations.Find(ctx, filter, &rows); err != nil {
		return 0, false, err
	}
	var held int64
	for _, m := range rows {
		if m.VM.PoolUUID != pool && (m.VM.PoolUUID != "" || m.ServiceID != self.ServiceID) {
			continue
		}
		if m.ID != self.ID && m.VM.Task.Action == "copy" && m.unresolved() {
			return 0, true, nil
		}
		for _, d := range m.Disks {
			if m.ID == self.ID && d.Slot == self.VM.Task.Copy.Slot {
				continue
			}
			if d.Result == "ok" && time.Since(d.CopiedAt) >= time.Minute {
				continue
			}
			if d.TargetBytes() <= 0 || held > math.MaxInt64-d.TargetBytes() {
				return 0, false, pve.ErrStorageFull
			}
			held += d.TargetBytes()
		}
	}
	return held, false, nil
}

var errMigrationChanged = errors.New("migration changed during the step")

// A concurrent cancel blocks the next intent, not the receipt of an already
// accepted operation. Persist both the receipt and the operator's decision.
func (h *Handler) saveMigration(ctx context.Context, j *durablejobs.Job, m *Migration, receipt bool) error {
	return h.serverJobs.Checkpoint(ctx, j, func(tc context.Context) error {
		var cur Migration
		ok, err := h.migrations.GetForUpdate(tc, m.ID, &cur)
		if err != nil {
			return err
		}
		if !ok || cur.JobID != j.ID {
			return durablejobs.ErrLeaseLost
		}
		if cur.Revision != m.Revision {
			if !receipt || cur.State != "cancelling" {
				return errMigrationChanged
			}
			m.State, m.Retry = cur.State, cur.Retry
		}
		m.Revision, m.UpdatedAt = cur.Revision+1, time.Now().UTC()
		_, err = h.migrations.Replace(tc, m.ID, m)
		return err
	})
}

func (h *Handler) runMigration(ctx context.Context, j *durablejobs.Job) error {
	id, _, _ := strings.Cut(j.Key, ":")
	m, err := h.Migration(ctx, id)
	if err != nil {
		return err
	}
	if m.JobID != j.ID || m.State == "ready" || m.State == "attention" || m.State == "cancelled" {
		return h.serverJobs.Complete(ctx, j, nil)
	}
	before := m.State
	var saveErr error
	stage := &pve.Staging{VM: m.VM, Poll: true, Save: func(ctx context.Context, v pve.StagedVM) error {
		m.VM = v
		t := v.Task
		if t.Action == "copy" {
			for i := range m.Disks {
				d := &m.Disks[i]
				if d.Slot == t.Copy.Slot {
					d.UPID, d.Result = t.UPID, t.Result
					if t.Result == "ok" {
						d.CopiedAt = time.Now().UTC()
					}
				}
			}
		}
		saveErr = h.saveMigration(ctx, j, m, t.UPID != "" || t.Result != "")
		if saveErr == nil && before != "cancelling" && m.State == "cancelling" {
			saveErr = errMigrationChanged // saved the receipt; do not start the next task
		}
		return saveErr
	}, Pending: func(ctx context.Context, pool, store, node string) (int64, bool, error) {
		return h.migrationPending(ctx, m, pool, store, node)
	}}
	err = h.migrationStep(ctx, m, stage)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(saveErr, errMigrationChanged) {
		return h.serverJobs.Defer(ctx, j, 0, "cancel_requested")
	}
	if saveErr != nil {
		return saveErr
	}
	if errors.Is(err, pve.ErrStagingRunning) || errors.Is(err, pve.ErrStagingBusy) {
		return h.serverJobs.Defer(ctx, j, 2*time.Second, "waiting_for_task")
	}
	if err != nil {
		m.State, m.Reason = "attention", "Check the provider, task and staged VM identity before continuing"
		switch {
		case m.unresolved() && m.VM.Task.UPID == "":
			m.Reason = "The task ID is missing. Check Proxmox. No operation will be repeated"
		case errors.Is(err, pve.ErrStorageFull):
			m.Reason = "Not enough free space on the target store"
		case errors.Is(err, errMigrationSource):
			m.Reason = errMigrationSource.Error()
		case errors.Is(err, errToolTimeout):
			m.Reason = errToolTimeout.Error()
		case m.VM.Task.Result == "failed" || m.VM.Task.Result == "refused":
			m.Reason = "Proxmox could not complete the task"
		}
	}
	if err := h.saveMigration(ctx, j, m, false); errors.Is(err, errMigrationChanged) {
		return h.serverJobs.Defer(ctx, j, 0, "cancel_requested")
	} else if err != nil {
		return err
	}
	if m.State == "checking" || m.State == "copying" || m.State == "repairing" || m.State == "cancelling" {
		return h.serverJobs.Defer(ctx, j, 0, "next_step")
	}
	return h.serverJobs.Complete(ctx, j, nil)
}

func (h *Handler) migrationStep(ctx context.Context, m *Migration, stage *pve.Staging) error {
	if m.State == "cancelling" && m.VM.VMID == 0 {
		m.removed()
		return nil
	}
	es, ps, err := h.migrationProvider(ctx, m)
	if err != nil {
		return err
	}
	stage.Service = ps
	src := importFiles{ps.C}
	if m.State == "cancelling" {
		// A known task must settle first. A successful copy must also record
		// its new disk. Never delete around a missing UPID or an extra disk.
		if m.unresolved() && m.VM.Task.Action == "copy" {
			if err := stage.StopCopy(ctx); err != nil {
				return err
			}
			if err := stage.CopyDisk(ctx, m.VM.Task.Copy, es.PVEStorageHeadroomPct()); err != nil && m.VM.Task.Result != "failed" {
				return err
			}
			return nil
		}
		if !m.WasReady && m.Repair.ISO != "" {
			if err := stage.FinishTools(ctx, true); err != nil {
				return err
			}
		}
		if err := stage.Remove(ctx); err != nil {
			return err
		}
		m.removed()
		return nil
	}
	if _, err := h.migrationProject(ctx, m); err != nil {
		return err
	}
	if m.State == "repairing" {
		return m.repairGuest(ctx, stage)
	}
	if m.State == "checking" {
		if m.VM.VMID == 0 && m.Repair.ISO != "" {
			if err := m.verifyToolISO(ctx, ps.C); err != nil {
				m.State, m.Repair.Status, m.Reason = "attention", "failed", err.Error()
				return nil
			}
		}
		if err := stage.Create(ctx, m.Node, m.ID); err != nil {
			return err
		}
		if m.State != "cancelling" {
			m.State = "copying"
		}
		return nil
	}
	for _, d := range m.Disks {
		if d.Result == "ok" {
			continue
		}
		if !m.unresolved() {
			if err := m.verifySource(ctx, src, d); err != nil {
				return err
			}
		}
		if err := stage.CopyDisk(ctx, d.StagingCopy, es.PVEStorageHeadroomPct()); err != nil {
			return err
		}
		return m.verifySource(ctx, src, d)
	}
	// A stop may have come between saving the last disk and checking its source.
	for _, d := range m.Disks {
		if err := m.verifySource(ctx, src, d); err != nil {
			return err
		}
	}
	if _, err := stage.CheckStopped(ctx); err != nil {
		return err
	}
	if m.Repair.ISO != "" {
		m.State = "repairing"
		m.Repair.Deadline = time.Now().UTC().Add(5 * time.Minute)
		return nil
	}
	m.State, m.WasReady = "ready", true
	return nil
}

func (m *Migration) removed() {
	m.State = "cancelled"
	if !m.Retry {
		return
	}
	m.State, m.Retry, m.VM = "checking", false, pve.StagedVM{}
	if r := &m.Repair; r.ISO != "" {
		*r = migrationRepair{Status: "pending", ISO: r.ISO, SHA256: r.SHA256, Network: r.Network}
	}
	for i := range m.Disks {
		d := &m.Disks[i]
		d.UPID, d.Result, d.CopiedAt = "", "", time.Time{}
	}
}
