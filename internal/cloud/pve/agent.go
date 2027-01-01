package pve

// agent.go — running things inside a guest through the qemu guest agent. This is root in the guest:
// PVE 9 asks VM.GuestAgent.Unrestricted for exec and file-write, so the platform only does it on
// VMs it owns (a load balancer's appliance) and on the server of an app (appguest.go): the customer ordered that
// server for the portal to install and keep the app on it, and the app's record names it by project, VM number and
// SMBIOS uuid, all three checked before each command and each file. Never on any other server of a tenant.
//
// GuestReadFile is the one read: the operator's view of a managed Kubernetes worker that did not join reads two
// cloud-init files of that worker with it (internal/platform/admin). PVE 9 takes VM.GuestAgent.FileRead or
// VM.GuestAgent.Unrestricted for file-read; the portal token holds the second on /pool (PlatformPrivileges), so no
// privilege is added. It is never called for a tenant's own server.

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// agentExecResult is GET .../agent/exec-status. PVE sends exited as 0/1 or true/false by version. The guest agent sends
// exitcode for a command that ended by itself, and signal in its place for one that was killed.
type agentExecResult struct {
	Exited   any    `json:"exited"`
	ExitCode *int   `json:"exitcode"`
	Signal   *int   `json:"signal"`
	OutData  string `json:"out-data"`
	ErrData  string `json:"err-data"`
}

func (r agentExecResult) done() bool {
	switch v := r.Exited.(type) {
	case bool:
		return v
	case float64:
		return v != 0
	}
	return false
}

// GuestStart starts one command in the guest and leaves it running.
func (c *Client) GuestStart(ctx context.Context, node string, vmid int, args ...string) (pid int, err error) {
	var started struct {
		PID int `json:"pid"`
	}
	err = c.post(ctx, qemuPath(node, vmid)+"/agent/exec", url.Values{"command": args}, &started)
	return started.PID, err
}

// GuestRun runs one command in the guest and waits for it. A command that a signal killed answers 128 and the signal's
// number, as a shell does, and says so on stderr. An end without either number is an error: nobody knows how it ended.
func (c *Client) GuestRun(ctx context.Context, node string, vmid int, timeout time.Duration, args ...string) (exit int, stdout, stderr string, err error) {
	pid, err := c.GuestStart(ctx, node, vmid, args...)
	if err != nil {
		return 0, "", "", err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		var st agentExecResult
		form := url.Values{"pid": {strconv.Itoa(pid)}}
		if err := c.get(ctx, qemuPath(node, vmid)+"/agent/exec-status", form, &st); err != nil {
			return 0, "", "", err
		}
		if st.done() {
			switch {
			case st.Signal != nil && *st.Signal != 0:
				return 128 + *st.Signal, st.OutData, strings.TrimSpace(fmt.Sprintf("%s\nkilled by signal %d", st.ErrData, *st.Signal)), nil
			case st.ExitCode == nil:
				return 0, "", "", fmt.Errorf("pve: guest command on vm %d ended without an exit code", vmid)
			}
			return *st.ExitCode, st.OutData, st.ErrData, nil
		}
		select {
		case <-ctx.Done():
			return 0, "", "", fmt.Errorf("pve: guest command on vm %d did not finish: %w", vmid, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// GuestWriteFile writes a file in the guest (PVE base64-encodes it and caps it near 45 KiB).
func (c *Client) GuestWriteFile(ctx context.Context, node string, vmid int, path, content string) error {
	return c.post(ctx, qemuPath(node, vmid)+"/agent/file-write", guestWriteForm(path, content), nil)
}

func guestWriteForm(path, content string) url.Values {
	return url.Values{"file": {path}, "content": {content}}
}

// GuestReadFile reads a file in the guest (GET .../agent/file-read). truncated: PVE stopped at its own limit (16 MiB)
// before the end of the file.
func (c *Client) GuestReadFile(ctx context.Context, node string, vmid int, path string) (content string, truncated bool, err error) {
	var out struct {
		Content   string `json:"content"`
		Truncated any    `json:"truncated"` // 0/1 or a boolean, by version
	}
	if err := c.get(ctx, qemuPath(node, vmid)+"/agent/file-read", url.Values{"file": {path}}, &out); err != nil {
		return "", false, err
	}
	switch v := out.Truncated.(type) {
	case bool:
		truncated = v
	case float64:
		truncated = v != 0
	}
	return out.Content, truncated, nil
}

// AgentPing asks the guest agent to answer (POST .../agent/ping): an error until the agent runs.
func (c *Client) AgentPing(ctx context.Context, node string, vmid int) error {
	return c.post(ctx, qemuPath(node, vmid)+"/agent/ping", nil, nil)
}

// AgentOSInfo is the guest agent's guest-get-osinfo answer (os-release fields).
type AgentOSInfo struct {
	ID            string `json:"id"`
	VersionID     string `json:"version-id"`
	Name          string `json:"name"`
	PrettyName    string `json:"pretty-name"`
	KernelRelease string `json:"kernel-release"`
}

// AgentOSInfo reads guest-get-osinfo (GET .../agent/get-osinfo).
func (c *Client) AgentOSInfo(ctx context.Context, node string, vmid int) (*AgentOSInfo, error) {
	var out struct {
		Result AgentOSInfo `json:"result"`
	}
	if err := c.get(ctx, qemuPath(node, vmid)+"/agent/get-osinfo", nil, &out); err != nil {
		return nil, err
	}
	return &out.Result, nil
}

// AgentFS is one mounted filesystem of guest-get-fsinfo. TotalBytes is nil when the agent is too old to report it.
type AgentFS struct {
	Name       string `json:"name"`
	Mountpoint string `json:"mountpoint"`
	Type       string `json:"type"`
	TotalBytes *int64 `json:"total-bytes"`
	UsedBytes  *int64 `json:"used-bytes"`
}

// AgentFSInfo reads guest-get-fsinfo (GET .../agent/get-fsinfo).
func (c *Client) AgentFSInfo(ctx context.Context, node string, vmid int) ([]AgentFS, error) {
	var out struct {
		Result []AgentFS `json:"result"`
	}
	if err := c.get(ctx, qemuPath(node, vmid)+"/agent/get-fsinfo", nil, &out); err != nil {
		return nil, err
	}
	return out.Result, nil
}
