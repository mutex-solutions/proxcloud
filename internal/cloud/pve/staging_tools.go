package pve

import (
	"context"
	"errors"
	"maps"
	"net/url"
	"strconv"
)

func toolBoot(cfg VMConfig) bool {
	return toolHardware(cfg) && cfg.Str("boot") == "order=ide2" && cfg.Int("cores") == 2 && cfg.Int("memory") == 4096 &&
		cfg.Str("vga") == "std" && (cfg.Str("agent") == "1" || cfg.Str("agent") == "enabled=1")
}

// CheckTools guards each agent call, including after a worker restart.
func (m *Staging) CheckTools(ctx context.Context, iso string) error {
	cfg, err := m.Check(ctx)
	if err != nil {
		return err
	}
	t := m.VM.Task
	if t.Action != "tool-start" || t.Result != "ok" || t.ISO != iso || diskVol(cfg.Str("ide2")) != iso || !toolBoot(cfg) {
		return conflictf("The repair boot configuration changed")
	}
	state, err := m.power(ctx)
	if err != nil {
		return err
	}
	if state != "running" {
		return errors.New("the repair CD is not running")
	}
	return nil
}

// ToolResult polls only the PID returned by guest-exec. PVE consumes the
// result on read, so a missing answer is not a reason to run it again.
func (m *Staging) ToolResult(ctx context.Context, pid int) (int, string, error) {
	var st struct {
		agentExecResult
		Truncated any `json:"out-truncated"`
	}
	v := m.VM
	if err := m.Service.C.get(ctx, qemuPath(v.Node, v.VMID)+"/agent/exec-status", url.Values{"pid": {strconv.Itoa(pid)}}, &st); err != nil {
		return 0, "", err
	}
	switch st.Exited {
	case false, float64(0):
		return 0, "", ErrStagingRunning
	case true, float64(1):
		if st.ExitCode != nil && st.Signal == nil && (st.Truncated == nil || st.Truncated == false || st.Truncated == float64(0)) {
			return *st.ExitCode, st.OutData, nil
		}
	}
	return 0, "", errors.New("invalid repair command result")
}

// FinishTools drains an interrupted boot without starting the VM. Discard
// still needs a stopped VM with the recorded identity and disks, not a clean boot.
func (m *Staging) FinishTools(ctx context.Context, discard bool) error {
	t := m.VM.Task
	switch t.Action {
	case "tools":
		if t.Result == "" {
			if err := m.finishToolCD(ctx); err != nil {
				return err
			}
		}
	case "tool-start", "tool-stop":
		if t.Result == "" {
			if err := m.wait(ctx); err != nil {
				return err
			}
			if err := m.finish(ctx, "ok", nil); err != nil {
				return err
			}
		}
	case "tool-remove":
		if t.Result == "" || t.Result == "ok" {
			return m.finishToolRemoval(ctx, discard)
		}
		if discard {
			// A refused or failed detach leaves the CD in the recorded disk set.
			_, err := m.CheckStopped(ctx)
			return err
		}
	default:
		return nil
	}
	v := m.VM
	cfg, err := m.Check(ctx)
	if err != nil {
		return err
	}
	if v.Disks["ide2"] == "" && t.Action == "tools" && v.Task.Result != "ok" {
		return m.stopped(ctx) // the attach was refused
	}
	if !toolBoot(cfg) || diskVol(cfg.Str("ide2")) != t.ISO || t.Drivers != "" {
		if discard {
			return m.stopped(ctx)
		}
		return conflictf("The repair boot configuration changed")
	}
	state, err := m.power(ctx)
	if err != nil {
		return err
	}
	if state == "running" {
		if t.Action == "tools" || t.Action == "tool-start" && v.Task.Result != "ok" || t.Action == "tool-stop" && v.Task.Result == "ok" {
			return conflictf("The staged VM started unexpectedly")
		}
		v.Task = StagingTask{Action: "tool-stop", ISO: t.ISO}
		if err := m.begin(ctx, v, cfg); err != nil {
			return err
		}
		up, err := m.Service.C.ShutdownVM(ctx, v.Node, v.VMID, 60)
		if err := m.submitted(ctx, up, err); err != nil {
			return err
		}
		return ErrStagingRunning
	}
	v.Task = StagingTask{Action: "tool-remove", ISO: t.ISO}
	if err := m.begin(ctx, v, cfg); err != nil {
		return err
	}
	up, err := m.Service.C.SetVMConfig(ctx, v.Node, v.VMID, map[string]string{"digest": cfg.Str("digest")}, toolKeys...)
	if err := m.submitted(ctx, up, err); err != nil {
		return err
	}
	return m.finishToolRemoval(ctx, discard)
}

var toolKeys = []string{"ide2", "boot", "agent", "memory", "cores", "vga"}

func (m *Staging) finishToolRemoval(ctx context.Context, discard bool) error {
	if m.VM.Task.Result == "" {
		if err := m.wait(ctx); err != nil {
			return err
		}
	}
	next := *m
	next.VM.Disks = maps.Clone(m.VM.Disks)
	delete(next.VM.Disks, "ide2")
	next.VM.Task.Result = "ok"
	cfg, err := next.CheckStopped(ctx)
	if discard && err != nil && m.VM.Disks["ide2"] != "" {
		// A failed detach can also leave the original CD in place. Never
		// accept a replacement CD or adopt any other change to the disk set.
		next.VM.Disks = m.VM.Disks
		_, err = next.CheckStopped(ctx)
	}
	if err != nil {
		return err
	}
	if !discard {
		if !toolHardware(cfg) {
			return conflictf("The staged VM's isolation or firmware changed")
		}
		for _, k := range toolKeys {
			if _, present := cfg[k]; present {
				return conflictf("The repair boot settings were not removed")
			}
		}
	}
	if m.VM.Task.Result == "ok" {
		return nil
	}
	return m.save(ctx, next.VM)
}
