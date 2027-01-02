package pve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// UPID is a Proxmox task id, e.g.
// "UPID:pve1:0003C4D1:1A2B3C4D:65F0A1B2:qmcreate:101:root@pam!proxcloud:".
// Every asynchronous mutation returns one; the task's node is embedded in it.
type UPID string

// Node extracts the node name a task runs on (2nd colon-separated field).
func (u UPID) Node() string {
	parts := strings.Split(string(u), ":")
	if len(parts) < 2 || parts[0] != "UPID" {
		return ""
	}
	return parts[1]
}

// Digest is the UPID as the tenant may see it: a sha256 hex digest. A UPID names the node, the task and the PVE user
// (the platform's token or an operator's account), which the tenant sees never; the digest is opaque and still
// identifies one task (the tenant's events use one too, pveServerEvents).
func (u UPID) Digest() string {
	if u == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(u))
	return hex.EncodeToString(sum[:])
}

// TaskStatus is GET /nodes/{node}/tasks/{upid}/status.
type TaskStatus struct {
	UPID       string `json:"upid,omitempty"`
	Node       string `json:"node,omitempty"`
	Status     string `json:"status"`     // "running" | "stopped"
	ExitStatus string `json:"exitstatus"` // "OK", "WARNINGS: N" or an error string, set once stopped (TaskOK)
	Type       string `json:"type"`
	ID         string `json:"id"`
}

// TaskStatus reads one task's status.
func (c *Client) TaskStatus(ctx context.Context, upid UPID) (*TaskStatus, error) {
	node := upid.Node()
	if node == "" {
		return nil, fmt.Errorf("pve: malformed UPID %q", upid)
	}
	var st TaskStatus
	if err := c.get(ctx, "/nodes/"+node+"/tasks/"+string(upid)+"/status", nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// noSuchTask: the node has no log of the task: its daily cleanup took it, or a crash before it was on the disk.
func noSuchTask(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusBadRequest && strings.TrimSpace(ae.Errors["upid"]) == "no such task"
}

// taskPollTolerance is how long WaitTask keeps asking after a poll that failed in passing (see transientPoll). The
// task runs on the cluster whatever happens to the question: one lost answer in a fifteen-minute clone must not make
// the caller walk away from a VM that is still being written.
var taskPollTolerance = 2 * time.Minute

// transientPoll: the question did not get through, or the node that proxies it could not reach the task's node. An
// answer of the API itself (a 4xx, a plain 500) is final, and so is the end of ctx.
func transientPoll(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.passing()
	}
	return !strings.Contains(err.Error(), "malformed UPID") && !strings.Contains(err.Error(), "decode")
}

// passing: a proxy answered in place of the API, or the API asked to come back later.
func (e *APIError) passing() bool {
	switch e.Status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return e.Status >= 595 && e.Status <= 599 // pveproxy's own: no connection to the node, timeout, broken pipe
}

// Unanswered reports a request that Proxmox did not answer. Unlike transientPoll it is false for an error that never
// was a request, so a caller may pass it whatever its work returned. A change that got no answer may have run.
func Unanswered(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.passing()
	}
	var ne net.Error // the HTTP client's errors are all of this kind
	return errors.As(err, &ne) || errors.Is(err, io.ErrUnexpectedEOF)
}

// sleepCtx waits d or until ctx ends, whichever is first; false = ctx ended.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

var taskWarnings = regexp.MustCompile(`^WARNINGS: \d+$`)

// TaskOK reports whether an exit status is one of a task that did its work. A task that logged warnings ends
// "WARNINGS: N" and did it too (PVE::UPID::status_is_error).
func TaskOK(exit string) bool { return exit == "OK" || taskWarnings.MatchString(exit) }

// taskEnd is the result of a stopped task. A warning is only in the task's log on the node, so the UPID goes to ours.
func taskEnd(up UPID, exit string) error {
	if !TaskOK(exit) {
		return &TaskFailedError{UPID: up, ExitStatus: exit}
	}
	if exit != "OK" {
		slog.Warn("pve: a task ended with warnings, see its log in Proxmox", "upid", up, "exitStatus", exit)
	}
	return nil
}

// TaskFailedError is WaitTask's answer for a task Proxmox ended with an exit status that is not TaskOK. Its message keeps
// the shape callers match on ("pve: task <upid> failed: <exitstatus>").
type TaskFailedError struct {
	UPID       UPID
	ExitStatus string
}

func (e *TaskFailedError) Error() string {
	return fmt.Sprintf("pve: task %s failed: %s", e.UPID, e.ExitStatus)
}

// WaitTask polls a task until it stops, then returns nil iff its exit status is TaskOK.
// The poll interval starts fast (VM state flips are usually sub-second) and backs
// off to 2s; the caller bounds the total wait via ctx. A poll that fails in passing
// (transientPoll) is asked again with a backoff, for taskPollTolerance at most since
// the last answer; any other failed poll ends the wait.
//
// ⚠ A stopped-OK task does NOT guarantee the object is visible in
// /cluster/resources yet (pmxcfs propagation) — read back through the node-scoped
// endpoint after waiting, never the cluster one.
//
// ⚠ An error does not say the task stopped: ask TaskStopped before destroying what it writes to.
func (c *Client) WaitTask(ctx context.Context, upid UPID) error {
	_, err := c.WaitTaskWarned(ctx, upid)
	return err
}

// WaitTaskWarned is WaitTask for a caller that has work left after a task that ended with warnings: a destroy that
// removed the VM and could not free a disk of it.
func (c *Client) WaitTaskWarned(ctx context.Context, upid UPID) (warned bool, err error) {
	if upid == "" {
		return false, nil // some endpoints return no UPID for synchronous no-ops
	}
	delay := 200 * time.Millisecond
	var failingSince time.Time
	retry := 500 * time.Millisecond
	for {
		st, err := c.TaskStatus(ctx, upid)
		if err != nil {
			if !transientPoll(ctx, err) {
				return false, fmt.Errorf("pve: wait %s: %w", upid, err)
			}
			if failingSince.IsZero() {
				failingSince = time.Now()
			} else if time.Since(failingSince) >= taskPollTolerance {
				return false, fmt.Errorf("pve: wait %s: no answer for %s: %w", upid, taskPollTolerance, err)
			}
			if !sleepCtx(ctx, retry) {
				return false, fmt.Errorf("pve: wait %s: %w", upid, ctx.Err())
			}
			retry = min(retry*2, 5*time.Second)
			continue
		}
		failingSince, retry = time.Time{}, 500*time.Millisecond
		if st.Status == "stopped" {
			err := taskEnd(upid, st.ExitStatus)
			return err == nil && st.ExitStatus != "OK", err
		}
		if !sleepCtx(ctx, delay) {
			return false, fmt.Errorf("pve: wait %s: %w", upid, ctx.Err())
		}
		if delay < 2*time.Second {
			delay *= 2
		}
	}
}

// TaskStopped reports whether a task has stopped, waiting up to wait for it and retrying failed reads, whatever ctx
// says. False means unknown, so a caller about to destroy what the task may write to must leave it alone.
func (c *Client) TaskStopped(ctx context.Context, upid UPID, wait time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
	defer cancel()
	for {
		if st, err := c.TaskStatus(ctx, upid); err == nil && st.Status == "stopped" {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
	}
}

// StopTask asks PVE to stop a running task (DELETE /nodes/{node}/tasks/{upid}). A token may stop the tasks it started.
// The answer says the signal was sent, not that the task stopped: ask TaskStopped.
func (c *Client) StopTask(ctx context.Context, upid UPID) error {
	node := upid.Node()
	if node == "" {
		return fmt.Errorf("pve: malformed UPID %q", upid)
	}
	return c.delete(ctx, "/nodes/"+node+"/tasks/"+string(upid), nil, nil)
}

// TaskLog tails a task's log (for surfacing failure detail to the admin UI).
func (c *Client) TaskLog(ctx context.Context, upid UPID, limit int) ([]string, error) {
	node := upid.Node()
	if node == "" {
		return nil, fmt.Errorf("pve: malformed UPID %q", upid)
	}
	var rows []struct {
		T string `json:"t"`
	}
	form := formVals{"limit": itoa(limit)}.values()
	if err := c.get(ctx, "/nodes/"+node+"/tasks/"+string(upid)+"/log", form, &rows); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.T)
	}
	return out, nil
}

// NodeTask is one row of GET /nodes/{node}/tasks. EndTime is 0 while the task runs.
type NodeTask struct {
	UPID      string `json:"upid"`
	Node      string `json:"node"`
	Type      string `json:"type"`
	ID        string `json:"id"` // the vmid for VM tasks
	User      string `json:"user"`
	Status    string `json:"status"`
	StartTime int64  `json:"starttime"`
	EndTime   int64  `json:"endtime"`
}

// NodeTasks lists a node's tasks started at or after since, running ones included. Seeing other
// users' tasks takes Sys.Audit on the node; without it only the token's own come back.
func (c *Client) NodeTasks(ctx context.Context, node string, since int64, limit int) ([]NodeTask, error) {
	return c.nodeTasks(ctx, node, formVals{"since": strconv.FormatInt(since, 10), "source": "all", "limit": itoa(limit)})
}

func (c *Client) nodeTasks(ctx context.Context, node string, form formVals) ([]NodeTask, error) {
	path := "/nodes/" + url.PathEscape(node) + "/tasks"
	if form["source"] == "active" {
		return completeList[NodeTask](ctx, c, path, form.values())
	}
	var out []NodeTask
	if err := c.get(ctx, path, form.values(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// TaskRunning reports a task of type typ (e.g. qmclone, qmcreate, qmrestore) running on node under vmid: the VM the
// task is logged under, which for a clone is its source. The token's own tasks need no Sys.Audit to see. An unreadable
// task list is an error, never "not running". An open console is no task here (isConsole).
//
// PVE adds a created, cloned or restored VM to its pool only at the end of the task, so a token whose rights reach VMs
// through pools cannot see the VM itself until then: a caller that reads a 403 as "gone" must ask this first.
func (c *Client) TaskRunning(ctx context.Context, node string, vmid int, typ string) (bool, error) {
	form := formVals{"source": "active", "vmid": itoa(vmid), "typefilter": typ}.values()
	var out []NodeTask
	if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/tasks", form, &out); err != nil {
		return false, err
	}
	if out == nil {
		return false, fmt.Errorf("pve: active %s task list is unavailable", typ)
	}
	return slices.ContainsFunc(out, func(t NodeTask) bool { return t.EndTime == 0 && !t.isConsole() }), nil
}

// isConsole: Proxmox logs an open console as a task of the VM for as long as the browser stays connected. It holds no lock
// and changes nothing.
func (t NodeTask) isConsole() bool { return t.Type == "vncproxy" || t.Type == "qmtermproxy" }

// RestoreRunning reports a restore task running on a VM.
func (c *Client) RestoreRunning(ctx context.Context, node string, vmid int) (bool, error) {
	return c.TaskRunning(ctx, node, vmid, "qmrestore")
}
