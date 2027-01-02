package project

import (
	"context"
	"fmt"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
)

// RunnerSiteLeases is separate from project address allocation. Resolve owns
// exactly one durable lease per slot/cluster/clone. It must verify a qualified
// site/network/image and the full local deny ranges (including public site
// addresses) on EVERY read, never trust request fields. Release must recheck
// the owner and lease generation; an empty Attachment is possible after an
// interrupted allocation: resolve by frozen slot identity, never by IP/VMID.
type RunnerSiteLeases interface {
	Resolve(context.Context, runners.Pool, runners.VM) (pve.RunnerAttachment, error)
	Release(context.Context, runners.Pool, runners.VM) error
}
type runnerRuntimeDeps struct {
	leases    RunnerSiteLeases
	registrar runners.RunnerRegistrar
}

func (h *Handler) SetRunnerRuntime(site RunnerSiteLeases, github runners.RunnerRegistrar) {
	h.runnerRuntime = runnerRuntimeDeps{site, github}
}
func (h *Handler) RunnerRuntimeConfigured() bool {
	return h.runnerRuntime.leases != nil && h.runnerRuntime.registrar != nil
}

type runnerBootEffects struct {
	runnerPVEffects
	leases RunnerSiteLeases
}

func runnerBoot(p runners.Pool, v runners.VM) pve.RunnerBootProfile {
	r := v.Placement
	return pve.RunnerBootProfile{Identity: runnerIdentity(v), Slot: v.ID, Tag: "pc-runner-" + p.ID, CPU: r.VCPUs, Memory: r.RAMMiB, Disk: r.DiskGiB, Version: r.Version, Attachment: v.Attachment, Deadline: v.Deadline}
}
func (b runnerBootEffects) Plan(ctx context.Context, p runners.Pool, v runners.VM) (pve.RunnerAttachment, error) {
	return b.leases.Resolve(ctx, p, v)
}
func (b runnerBootEffects) lease(ctx context.Context, p runners.Pool, v runners.VM) error {
	current, e := b.Plan(ctx, p, v)
	if e != nil || current != v.Attachment || !current.Valid(v.ID, v.Cluster, v.UUID) {
		return runners.Refused("address lease", e)
	}
	return nil
}
func (b runnerBootEffects) Arm(ctx context.Context, p runners.Pool, v runners.VM, f func(context.Context) error) error {
	if e := b.lease(ctx, p, v); e != nil {
		return e
	}
	return b.ArmRunnerBoot(ctx, runnerBoot(p, v), f)
}
func (b runnerBootEffects) Verify(ctx context.Context, p runners.Pool, v runners.VM) (pve.RunnerObservation, error) {
	if e := b.lease(ctx, p, v); e != nil {
		return pve.RunnerObservation{}, e
	}
	return b.CheckRunnerBoot(ctx, runnerBoot(p, v))
}
func (b runnerBootEffects) ObserveHost(ctx context.Context, _ runners.Pool, v runners.VM) (pve.RunnerObservation, error) {
	return b.Observe(ctx, v)
}
func (b runnerBootEffects) Boot(ctx context.Context, p runners.Pool, v runners.VM, f func(context.Context) error) error {
	ob, e := b.Verify(ctx, p, v)
	if e != nil || ob.UUID != v.UUID || !ob.Stopped {
		return runners.Refused("check of the stopped VM", e)
	}
	if e = f(ctx); e != nil {
		return e
	}
	up, e := b.StartVM(ctx, v.Placement.Node, v.VMID)
	if e != nil || up == "" {
		return runners.Held("start request", e)
	}
	return b.WaitTask(ctx, up)
}
func (b runnerBootEffects) GuestReady(ctx context.Context, p runners.Pool, v runners.VM) error {
	if v.RunnerID != 0 || v.Runtime != runners.BootIntent {
		return runners.ErrBlocked
	}
	exit, _, _, e := b.GuestRun(ctx, v.Placement.Node, v.VMID, 10*time.Second, "/usr/local/libexec/pc-runner-check")
	if e != nil {
		return runners.Held("guest agent", e)
	}
	if exit != 0 {
		return runners.Held(fmt.Sprintf("the guest's own check ended with code %d", exit), nil)
	}
	return nil
}
func (b runnerBootEffects) Deliver(ctx context.Context, p runners.Pool, v runners.VM, encoded string) error {
	if v.RunnerID <= 0 || v.Runtime != runners.HandoffIntent {
		return runners.ErrBlocked
	}
	if e := pve.HandRunnerJob(ctx, b, v.Placement.Node, v.VMID, encoded); e != nil {
		return runners.ErrVMPending
	}
	return nil
}
func (b runnerBootEffects) Release(ctx context.Context, p runners.Pool, v runners.VM) error {
	return b.leases.Release(ctx, p, v)
}
func (b runnerBootEffects) Cleanup(ctx context.Context, p runners.Pool, v runners.VM, write func(runners.VM, runners.VM) error) error {
	ob, e := b.Observe(ctx, v)
	if runners.Destroyed(ctx, v, e, b.TaskStatus) {
		return nil
	}
	if e != nil {
		return runners.Held("check of the VM", e)
	}
	if ob.Absent {
		return nil
	}
	if ob.UUID != v.UUID || v.UUID == "" {
		return runners.ErrConflict
	}
	if e = write(v, v); e != nil {
		return e
	}
	if v.StopTask != "" || v.DeleteTask != "" {
		up := v.StopTask
		if v.DeleteTask != "" {
			up = v.DeleteTask
		}
		if up.Node() != v.Placement.Node {
			return runners.ErrConflict
		}
		s, e := b.TaskStatus(ctx, up)
		if e != nil || s == nil || s.Status != "stopped" || s.ExitStatus == "" {
			return runners.ErrVMPending
		}
		if v.DeleteTask != "" && pve.TaskOK(s.ExitStatus) {
			return runners.ErrVMPending
		}
		n := v
		n.StopTask, n.DeleteTask = "", ""
		if e = write(v, n); e != nil {
			return e
		}
		return runners.ErrVMPending
	}
	n := v
	if !ob.Stopped {
		n.StopTask, e = b.Stop(ctx, v)
	} else {
		// Detached deletion rechecks the owned disk/UUID. Never try to detach on
		// the strength of a refused delete (a reply could have been lost).
		cfg, err := b.GetVMConfig(ctx, v.Placement.Node, v.VMID)
		if err != nil {
			return runners.ErrVMPending
		}
		if cfg.Str("net0") != "" {
			if e = b.DetachRunnerBoot(ctx, runnerBoot(p, v), func() error { return write(v, v) }); e != nil {
				return runners.ErrVMPending
			}
			return runners.ErrVMPending
		}
		n.DeleteTask, e = b.Delete(ctx, v)
	}
	if e != nil || n.StopTask == "" && n.DeleteTask == "" {
		return runners.ErrVMPending
	}
	if e = write(v, n); e != nil {
		return e
	}
	return runners.ErrVMPending
}
