package pve

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// SDNReloads returns cluster membership (including offline nodes) and the settled node reloads attributable to
// the latest cluster SDN apply. An empty membership means it could not be confirmed. Missing, ambiguous, running
// and unreadable tasks are omitted. Provider health sync observes the tasks without holding up the writer.
func (c *Client) SDNReloads(ctx context.Context) (map[string]struct{}, map[string]NodeTask) {
	nodes, err := c.AllNodes(ctx)
	if err != nil || len(nodes) == 0 {
		return nil, nil
	}
	members := make(map[string]struct{}, len(nodes))
	for _, node := range nodes {
		if node.Node == "" {
			return nil, nil
		}
		members[node.Node] = struct{}{}
	}
	// PVE does not expose child UPIDs in the cluster task. Use the cluster worker's launch window, not the
	// latest standalone node reload. Fetch active rows too, so a newer unfinished apply cannot look settled.
	var wg sync.WaitGroup
	parents := make([][]NodeTask, len(nodes))
	for i, node := range nodes {
		if node.Status != "offline" {
			wg.Go(func() {
				parents[i], _ = c.nodeTasks(ctx, node.Node, formVals{"source": "all", "typefilter": "reloadnetworkall", "limit": "2"})
			})
		}
	}
	wg.Wait()
	var latest NodeTask
	for i, tasks := range parents {
		for _, task := range tasks {
			if task.Type == "reloadnetworkall" && task.Node == nodes[i].Node && task.StartTime >= latest.StartTime {
				latest = task
			}
		}
	}
	if latest.StartTime <= 0 || latest.EndTime < latest.StartTime || !TaskOK(latest.Status) {
		return members, nil
	}
	for _, tasks := range parents {
		for _, task := range tasks {
			if task.Type == "reloadnetworkall" && task.UPID != latest.UPID &&
				(task.EndTime == 0 || task.EndTime >= latest.StartTime) {
				return members, nil // overlapping cluster applies: PVE cannot say which spawned the reload
			}
		}
	}

	form := formVals{
		"source": "all", "typefilter": "srvreload", "userfilter": "root@pam", "limit": "50",
		"since": strconv.FormatInt(latest.StartTime, 10), "until": strconv.FormatInt(latest.EndTime, 10),
	}
	found := make([]NodeTask, len(nodes))
	for i, node := range nodes {
		if node.Status != "offline" {
			wg.Go(func() {
				tasks, err := c.nodeTasks(ctx, node.Node, form)
				if err != nil || len(tasks) >= 50 {
					return
				}
				var match NodeTask
				for _, task := range tasks {
					if task.Node != node.Node || task.Type != "srvreload" || task.ID != "networking" || task.User != "root@pam" ||
						task.StartTime < latest.StartTime || task.StartTime > latest.EndTime || UPID(task.UPID).Node() != node.Node {
						continue
					}
					if match.UPID != "" && task.UPID != match.UPID {
						return // a concurrent manual root reload is indistinguishable from the SDN child
					}
					match = task
				}
				if match.UPID != "" && match.EndTime >= match.StartTime && match.Status != "" && match.Status != "RUNNING" {
					found[i] = match
				}
			})
		}
	}
	wg.Wait()
	out := make(map[string]NodeTask)
	for _, task := range found {
		if task.UPID != "" {
			out[task.Node] = task
		}
	}
	return members, out
}

// A task can print arbitrary output from interface hooks, including credentials. Only copy the stock failure
// line for the fixed ifreload command. Otherwise point the operator to the log on Proxmox itself.
var ifreloadFailure = regexp.MustCompile(`^(?:TASK ERROR: )?(command 'ifreload -a' failed: (?:exit code [0-9]{1,3}|got signal [0-9]{1,3}))$`)

// SDNReloadFailure reads the last line of a failed networking reload. The task status is Proxmox's copy of the
// failure summary and remains useful when the token cannot read its log.
func (c *Client) SDNReloadFailure(ctx context.Context, task NodeTask) string {
	path := "/nodes/" + url.PathEscape(task.Node) + "/tasks/" + url.PathEscape(task.UPID) + "/log"
	read := func(start string) (string, int) {
		var answer wholeAnswer
		var count int
		var lines []struct{ T string }
		if err := c.get(ctx, path, formVals{"start": start, "limit": "1"}.values(), &answer); err == nil {
			_ = json.Unmarshal(answer["total"], &count)
			if json.Unmarshal(answer["data"], &lines) == nil && len(lines) == 1 {
				return lines[0].T, count
			}
		}
		return "", 0
	}
	line, count := read("0")
	if count > 1 {
		line, _ = read(strconv.Itoa(count - 1))
	}
	for _, text := range []string{line, task.Status} {
		if match := ifreloadFailure.FindStringSubmatch(strings.TrimSpace(text)); match != nil {
			return match[1]
		}
	}
	return "network reload task failed; see the task log in Proxmox"
}
