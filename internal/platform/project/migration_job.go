package project

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const migrationLease = time.Minute

// Shown while a job waits for Proxmox, and cleared with its next answer.
const migrationSilent = "Proxmox does not answer. The portal keeps asking and sends nothing twice. Check the node and the provider's connection"

// RunMigrations observes a running task once per turn. Even a long copy lets
// another store make progress and a cancel reach the task that is in flight.
func (h *Handler) RunMigrations(ctx context.Context) {
	// A download can take an hour. It must not stop operator copies or the
	// next poll of the repair CD on that provider.
	var workers sync.WaitGroup
	// Each stuck copy can cost the whole timeout of a dead provider. Nobody waits for that here.
	workers.Go(func() {
		for ctx.Err() == nil {
			if err := h.expireMigrations(ctx, time.Now().UTC()); err != nil {
				slog.Warn("migration cleanup failed", "err", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Hour):
			}
		}
	})
	for range 2 {
		workers.Go(func() { h.runMigrationQueue(ctx, durablejobs.ServerImport) })
	}
	h.runMigrationQueue(ctx, durablejobs.Migration)
	workers.Wait()
}

func (h *Handler) runMigrationQueue(ctx context.Context, kind string) {
	for ctx.Err() == nil {
		j, err := h.serverJobs.ClaimKinds(ctx, migrationLease, []string{kind})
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

// settleCopies reads again what became of the copies that ended in attention
// without a result: such a copy keeps every other one off its storage. It only
// records the result. A customer's import is then cancelled, as after any other
// failure. An operator chooses between Retry and Cancel.
func (h *Handler) settleCopies(ctx context.Context) error {
	var rows []Migration
	if err := h.migrations.Find(ctx, pgdoc.M{"state": "attention", "wasReady": false, "vm.task.action": "copy"}, &rows); err != nil {
		return err
	}
	var failed error
	for _, m := range rows {
		if !m.unresolved() {
			continue
		}
		log := slog.With("migration", m.ID, "serviceId", m.ServiceID, "node", m.Node, "storage", m.Storage, "upid", m.VM.Task.UPID)
		if err := h.settleCopy(ctx, &m); m.unresolved() {
			log.Warn("a disk copy without a result keeps other copies off its storage", "err", err)
			continue
		}
		log.Info("a disk copy without a result is settled", "result", m.VM.Task.Result)
		if m.Customer != nil {
			_, err := h.MigrationAction(ctx, m.ID, m.Revision, false)
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

func (h *Handler) settleCopy(ctx context.Context, m *Migration) error {
	read := *m
	read.State = "cancelling" // a disabled provider can still be read
	es, ps, err := h.migrationProvider(ctx, &read)
	if err != nil {
		return err
	}
	stage := &pve.Staging{Service: ps, VM: m.VM, Saved: m.UpdatedAt, Poll: true, Save: func(ctx context.Context, v pve.StagedVM) error {
		next := *m
		next.Disks = slices.Clone(m.Disks)
		next.receive(v)
		switch v.Task.Result {
		case "ok":
			next.Reason = "The disk copy has ended, but this job has stopped. Retry copies again from the source files"
		case "not-sent":
			next.Reason = "The disk copy never started. Retry copies again from the source files"
		default:
			next.Reason = "Proxmox could not complete the task"
		}
		err := h.migrations.DB().WithTx(ctx, func(tc context.Context) error {
			var cur Migration
			ok, err := h.migrations.GetForUpdate(tc, m.ID, &cur)
			if err != nil {
				return err
			}
			if !ok || cur.Revision != m.Revision {
				return errMigrationChanged
			}
			return h.writeMigration(tc, &next)
		})
		if err == nil {
			*m = next
		}
		return err
	}}
	// The record already holds this copy, so this only observes it.
	return stage.CopyDisk(ctx, m.VM.Task.Copy, es.PVEStorageHeadroomPct())
}

// receive takes over the staging record, with a copy's task and result on its disk.
func (m *Migration) receive(v pve.StagedVM) {
	m.VM = v
	t := v.Task
	if t.Action != "copy" {
		return
	}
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

func (h *Handler) expireMigrations(ctx context.Context, now time.Time) error {
	failed := h.settleCopies(ctx)
	var rows []Migration
	if err := h.migrations.Find(ctx, pgdoc.M{"state": "attention", "wasReady": false, "updatedAt": pgdoc.M{"$lte": now.Add(-7 * 24 * time.Hour)}}, &rows); err != nil {
		return errors.Join(failed, err)
	}
	for _, m := range rows {
		// The job settles a lost request itself before it removes anything.
		if m.unresolved() && !m.VM.Task.Lost() {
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
			failed = errors.Join(failed, err)
		}
	}
	return failed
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
			if (m.Customer != nil && d.Bytes == 0) || (m.ID == self.ID && d.Slot == self.VM.Task.Copy.Slot) {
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
		m.Revision = cur.Revision
		return h.writeMigration(tc, m)
	})
}

// noAnswer also looks at the cause of an HTTPError, which errors.As does not reach.
func noAnswer(err error) bool {
	var he *httpx.HTTPError
	return pve.Unanswered(err) || errors.As(err, &he) && pve.Unanswered(he.Cause)
}

// saveReason changes only what the operator reads, not the step in memory. UpdatedAt stays:
// the wait for a lost request counts from the time it was sent.
func (h *Handler) saveReason(ctx context.Context, j *durablejobs.Job, m *Migration, reason string) error {
	return h.serverJobs.Checkpoint(ctx, j, func(tc context.Context) error {
		var cur Migration
		ok, err := h.migrations.GetForUpdate(tc, m.ID, &cur)
		if err != nil {
			return err
		}
		if !ok || cur.JobID != j.ID || cur.Revision != m.Revision {
			return errMigrationChanged
		}
		cur.Reason = reason
		cur.Revision++
		_, err = h.migrations.Replace(tc, cur.ID, &cur)
		return err
	})
}

// The caller holds the migration row. Start all meters with the ownership
// receipt, even if a tenant request beat the worker to it.
func (h *Handler) writeMigration(ctx context.Context, m *Migration) error {
	m.UpdatedAt = time.Now().UTC()
	if m.VM.HandedOver {
		filter := pgdoc.M{"serviceId": m.ServiceID, "projectId": m.ProjectID, "pendingMigration": m.ID}
		if _, err := h.cloud.DB().C("cloudResource").SetFields(ctx, filter, pgdoc.M{"handedOverAt": m.UpdatedAt}, []string{"pendingMigration"}); err != nil {
			return err
		}
		m.State, m.Reason, m.HandoverRefused = "live", "", false
		if m.VM.Task.Result == "off" {
			m.Reason = "The server is off. Press Start on its page"
		}
	}
	// The cleanup of a failed import can wait long for its node. The customer sees the end at once.
	if m.Customer != nil && m.ServerID == "" && (m.State == "attention" || m.State == "cancelled" || m.State == "cancelling") {
		if err := h.failFileServer(ctx, m); err != nil {
			return err
		}
	}
	m.Revision++
	_, err := h.migrations.Replace(ctx, m.ID, m)
	return err
}

func (h *Handler) runMigration(ctx context.Context, j *durablejobs.Job) error {
	// Only intercept newer envelopes. A broken link must still go through
	// linkedDisk and the migration's normal cancellation and cleanup.
	var payload any = &struct{}{}
	if j.Kind == durablejobs.ServerImport {
		payload = &fileLinks{}
	}
	var payloadTimeout bool
	if err := durablejobs.DecodePayload(j.Payload, payload, 0); errors.Is(err, durablejobs.ErrNewerPayload) {
		code, delay := j.PayloadFailure(err, slog.Default())
		if delay > 0 {
			return h.serverJobs.Defer(ctx, j, delay, code)
		}
		payloadTimeout = true
	}
	// Cancellation may take several turns. Keep the job until the migration
	// has released its files and quota or recorded a cleanup conflict.
	finish := func() error {
		if payloadTimeout {
			return h.serverJobs.Fail(ctx, j, 0, true, durablejobs.PayloadTimeout)
		}
		return h.serverJobs.Complete(ctx, j, nil)
	}
	id, _, _ := strings.Cut(j.Key, ":")
	m, err := h.Migration(ctx, id)
	if err != nil {
		return err
	}
	if m.JobID != j.ID || m.State == "ready" || m.State == "attention" || m.State == "cancelled" || m.State == "live" {
		return finish()
	}
	before := m.State
	silent := m.Reason == migrationSilent
	if silent {
		m.Reason = "" // any save of this turn follows an answer
	}
	var saveErr error
	stage := &pve.Staging{VM: m.VM, Saved: m.UpdatedAt, Poll: true, Save: func(ctx context.Context, v pve.StagedVM) error {
		m.receive(v)
		t := v.Task
		saveErr = h.saveMigration(ctx, j, m, t.UPID != "" || t.Result != "")
		if saveErr == nil && before != "cancelling" && m.State == "cancelling" {
			saveErr = errMigrationChanged // saved the receipt; do not start the next task
		}
		return saveErr
	}, Pending: func(ctx context.Context, pool, store, node string) (int64, bool, error) {
		return h.migrationPending(ctx, m, pool, store, node)
	}}
	// Never time out a start that may have succeeded. Only handover may follow.
	expired := time.Since(m.CreatedAt) >= fileServerLimit || (before == "uploading" && time.Since(m.UpdatedAt) > pve.ImportTimeout)
	if (payloadTimeout || m.Customer != nil && expired) && m.ServerID == "" && m.VM.Task.Action != "start" && before != "cancelling" {
		if m.Customer != nil {
			m.State, m.Reason = "cancelling", errFileTimeout.Error()
		} else {
			m.State, m.Reason = "attention", "The migration timed out waiting for a newer worker"
		}
	} else if before == "uploading" && m.Customer != nil {
		return h.serverJobs.Defer(ctx, j, 3*time.Second, "waiting_for_files")
	} else if before == "going-live" {
		err = h.goLiveStep(ctx, j, m, stage)
	} else {
		err = h.migrationStep(ctx, j, m, stage)
		if m.Customer != nil && err == nil && m.State == "ready" {
			if m.Repair.Status != "repaired" || m.Address == nil {
				err = errMigrationChanged
			} else {
				m.State = "going-live"
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(saveErr, errMigrationChanged) {
		return h.serverJobs.Defer(ctx, j, 0, "cancel_requested")
	}
	if saveErr != nil {
		return saveErr
	}
	if m.State == "live" { // the handover checkpoint already committed the final state
		h.auditFileServer(ctx, m)
		return h.serverJobs.Complete(ctx, j, nil)
	}
	// Once the rows exist, only finish the pool move. A lost start reply is
	// settled by Start observing the VM on the next run, never by starting again.
	startPending := m.VM.Task.Action == "start" && m.unresolved()
	started := m.Customer != nil && m.VM.Task.Action == "start" && (m.VM.Task.Result == "ok" || m.VM.Task.Result == "off")
	if err != nil && (started || m.ServerID != "" || startPending && (m.Customer != nil || errors.Is(err, pve.ErrStagingUnresolved))) {
		return h.serverJobs.Defer(ctx, j, 5*time.Second, "waiting_for_handover")
	}
	lost := m.VM.Task.Lost() && errors.Is(err, pve.ErrStagingUnresolved)
	waiting := lost || errors.Is(err, pve.ErrStagingRunning) || errors.Is(err, pve.ErrStagingBusy) || errors.Is(err, errNetworkBusy)
	// A read without an answer says nothing about the task or the VM. An operator
	// can end the wait with Cancel. A customer's import is cancelled at its own
	// limit, and that cleanup waits for the answer too.
	unanswered := !waiting && noAnswer(err) && !errors.Is(err, pve.ErrStagingUnresolved)
	// Go live has no Cancel, and the original may be on again when the node is
	// back. Nothing was started yet, so the operator decides once more.
	stopped := unanswered && m.Customer == nil && before == "going-live" && m.VM.Task.Action != "start"
	unanswered = unanswered && !stopped
	if unanswered && j.LastError != "waiting_for_proxmox" { // once per wait; a cleanup keeps the cause as its reason
		slog.Warn("a migration waits for an answer from Proxmox", "migration", m.ID, "serviceId", m.ServiceID, "node", m.Node, "state", m.State, "upid", m.VM.Task.UPID, "err", err)
	}
	if (waiting && silent) || (unanswered && !silent && m.Reason == "") {
		reason := ""
		if unanswered {
			reason = migrationSilent
		}
		if saveErr := h.saveReason(ctx, j, m, reason); errors.Is(saveErr, errMigrationChanged) {
			return h.serverJobs.Defer(ctx, j, 0, "cancel_requested")
		} else if saveErr != nil {
			return saveErr
		}
	}
	if waiting {
		return h.serverJobs.Defer(ctx, j, 2*time.Second, "waiting_for_task")
	}
	if unanswered {
		return h.serverJobs.Defer(ctx, j, 10*time.Second, "waiting_for_proxmox")
	}
	// Unlike an operator, a customer cannot retry Go live. Clean up even a
	// repaired copy on failure, but never around an unresolved task or handover.
	cancelOnFailure := m.Customer != nil && before != "cancelling" && m.ServerID == "" && !m.unresolved()
	var conflict *pve.ConflictError
	if err != nil {
		m.State, m.Reason = "attention", "Check the provider, task and staged VM identity before continuing"
		switch {
		case stopped:
			m.State, m.Reason = "ready", "Proxmox did not answer and the server was not started. Try Go live again or cancel"
		case m.VM.Task.Action == "start" && errors.Is(err, pve.ErrStagingStartFailed):
			if m.Customer == nil {
				m.State, m.Reason = "ready", "The server did not start. Try Go live again or cancel"
			} else {
				m.Reason = "The server did not start. Delete it and create it again."
			}
		case startPending:
			m.Reason = "The start request may still take effect. Check Proxmox. The VM stays in staging"
		case m.VM.Task.Lost() && errors.As(err, &conflict):
			m.Reason = "The task ID is missing and its result is not proven. " + conflict.Msg
		case m.unresolved() && m.VM.Task.UPID == "":
			m.Reason = "The task ID is missing. Check Proxmox. No operation will be repeated"
		case errors.Is(err, pve.ErrStorageFull):
			m.Reason = "Not enough free space on the target store"
		case errors.Is(err, errFileTransfer), errors.Is(err, errFileQuota), errors.Is(err, errImportSourceSlow):
			m.Reason = err.Error()
		case errors.Is(err, errMigrationSource):
			m.Reason = errMigrationSource.Error()
		case errors.Is(err, errToolTimeout):
			m.Reason = errToolTimeout.Error()
		case m.VM.Task.Result == "failed" || m.VM.Task.Result == "refused":
			m.Reason = "Proxmox could not complete the task"
		case cancelOnFailure:
			m.Reason = serverCreateFailed
		}
	}
	if cancelOnFailure && m.State == "attention" {
		m.State = "cancelling"
	}
	if m.State == "attention" {
		slog.Warn("a migration needs attention", "migration", m.ID, "serviceId", m.ServiceID, "node", m.Node, "action", m.VM.Task.Action, "upid", m.VM.Task.UPID, "reason", m.Reason, "err", err)
	}
	if err := h.saveMigration(ctx, j, m, false); errors.Is(err, errMigrationChanged) {
		return h.serverJobs.Defer(ctx, j, 0, "cancel_requested")
	} else if err != nil {
		return err
	}
	if m.State == "checking" || m.State == "copying" || m.State == "repairing" || m.State == "cancelling" || m.State == "going-live" {
		return h.serverJobs.Defer(ctx, j, 0, "next_step")
	}
	h.auditFileServer(ctx, m)
	return finish()
}

func (h *Handler) migrationStep(ctx context.Context, j *durablejobs.Job, m *Migration, stage *pve.Staging) error {
	if m.State == "cancelling" && m.VM.VMID == 0 && m.Customer == nil {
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
		if m.Customer != nil {
			if err := m.removeServerFiles(ctx, ps); err != nil {
				return err
			}
			if m.VM.VMID == 0 {
				m.removed()
				return nil
			}
		}
		if m.Target != nil { // Go live was interrupted
			if err := stage.SettleConfigure(ctx, m.Target.Name); err != nil {
				return err
			}
		}
		if !m.WasReady && m.Repair.ISO != "" {
			if err := stage.FinishTools(ctx, true); err != nil {
				return err
			}
		}
		if err := stage.Remove(ctx); err != nil {
			return err
		}
		if a := m.Address; a != nil {
			if h.publicIPs == nil || a.CreatedAt == nil {
				return errMigrationChanged
			}
			if err := h.publicIPs.release(ctx, m.addressFilter()); err != nil {
				return err
			}
			m.Address = nil
		}
		m.removed()
		return nil
	}
	proj, err := h.migrationProject(ctx, m)
	if err != nil {
		return err
	}
	if m.State == "repairing" {
		return m.repairGuest(ctx, stage)
	}
	if m.State == "checking" {
		if m.VM.VMID == 0 && m.Repair.ISO != "" {
			if err := m.verifyToolISO(ctx, ps.C); pve.Unanswered(err) {
				return err
			} else if err != nil {
				m.State, m.Repair.Status, m.Reason = "attention", "failed", err.Error()
				return nil
			}
		}
		if m.Customer != nil {
			for i, d := range m.Disks {
				if d.Bytes == 0 {
					return h.transferDisk(ctx, m, j, es, ps, i, nil, 0)
				}
			}
		}
		if err := stage.Create(ctx, m.Node, m.ID); err != nil {
			return err
		}
		if m.Customer != nil && m.Address == nil && m.State != "cancelling" {
			if err := h.reserveFileNetwork(ctx, j, m, stage, es, proj); err != nil {
				return err
			}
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
