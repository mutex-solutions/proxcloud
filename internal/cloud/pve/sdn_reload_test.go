package pve

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
)

func TestSDNReloads(t *testing.T) {
	var phase atomic.Int64
	const reason = "command 'ifreload -a' failed: exit code 1"
	const failureUPID = "UPID:pve2:1:1:65:srvreload:networking:root@pam:"
	routes := map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/nodes": func(w http.ResponseWriter, _ *http.Request) {
			status := "online"
			if phase.Load() == 5 {
				status = "offline"
			}
			fmt.Fprintf(w, `{"data":[{"node":"pve1","status":"online"},{"node":"pve2","status":%q},{"node":"pve3","status":"online"}]}`, status)
		},
		"GET /api2/json/nodes/pve2/tasks/" + failureUPID + "/log": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("limit") != "1" {
				t.Error("asked for more than one line")
			}
			if r.URL.Query().Get("start") == "2" {
				if phase.Load() == 6 {
					fmt.Fprint(w, `{"total":3,"data":[{"t":"TASK ERROR: token=example-secret"}]}`)
					return
				}
				fmt.Fprintf(w, `{"total":3,"data":[{"t":%q}]}`, "TASK ERROR: "+reason)
				return
			}
			fmt.Fprint(w, `{"total":3,"data":[{"t":"starting reload"}]}`)
		},
	}
	for _, node := range []string{"pve1", "pve2", "pve3"} {
		routes["GET /api2/json/nodes/"+node+"/tasks"] = func(w http.ResponseWriter, r *http.Request) {
			step := phase.Load()
			if node == "pve2" && step == 5 {
				t.Error("asked the offline node")
			}
			q := r.URL.Query()
			if q.Get("source") != "all" {
				t.Error("asked for archived tasks only")
			}
			start := int64(100)
			if step == 2 {
				start = 200
			}
			rows := []NodeTask{}
			switch q.Get("typefilter") {
			case "reloadnetworkall":
				if node == "pve1" {
					rows = append(rows, NodeTask{Node: node, Type: "reloadnetworkall", User: "root@pam", Status: "OK", StartTime: start, EndTime: start + 2,
						UPID: fmt.Sprintf("UPID:%s:1:1:%X:reloadnetworkall::root@pam:", node, start)})
				}
			case "srvreload":
				if q.Get("since") != strconv.FormatInt(start, 10) || q.Get("until") != strconv.FormatInt(start+2, 10) {
					t.Errorf("reload query not scoped to apply: %v", q)
				}
				if node == "pve2" && step == 3 {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				child := NodeTask{Node: node, Type: "srvreload", ID: "networking", User: "root@pam", Status: "OK", StartTime: start + 1, EndTime: start + 4,
					UPID: fmt.Sprintf("UPID:%s:1:1:%X:srvreload:networking:root@pam:", node, start+1)}
				if node == "pve2" && step != 2 {
					child.Status = "failed" // log, not the task-list summary, supplies the reason
					manual := child
					manual.UPID = "UPID:pve2:2:2:69:srvreload:networking:root@pam:"
					manual.Status = "OK"
					manual.StartTime, manual.EndTime = start+5, start+6
					if step == 4 {
						manual.StartTime = start + 2 // genuinely ambiguous: refuse to guess
					}
					rows = append(rows, manual)
				}
				rows = append(rows, child)
			default:
				t.Errorf("unexpected task query: %s", r.URL)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": rows})
		}
	}
	_, c := fakePVE(t, routes)
	ctx := context.Background()
	wantMembers := map[string]struct{}{"pve1": {}, "pve2": {}, "pve3": {}}
	for _, tc := range []struct {
		phase int64
		want  map[string]string
	}{
		{1, map[string]string{"pve1": "OK", "pve2": "failed", "pve3": "OK"}},
		{2, map[string]string{"pve1": "OK", "pve2": "OK", "pve3": "OK"}},
		{3, map[string]string{"pve1": "OK", "pve3": "OK"}},
		{4, map[string]string{"pve1": "OK", "pve3": "OK"}},
		{5, map[string]string{"pve1": "OK", "pve3": "OK"}},
		{6, map[string]string{"pve1": "OK", "pve2": "failed", "pve3": "OK"}},
	} {
		phase.Store(tc.phase)
		members, results := c.SDNReloads(ctx)
		if !maps.Equal(members, wantMembers) {
			t.Fatalf("phase %d: members %v, want %v", tc.phase, members, wantMembers)
		}
		got := make(map[string]string)
		for node, row := range results {
			got[node] = row.Status
		}
		if !maps.Equal(got, tc.want) {
			t.Fatalf("phase %d: got %v, want %v", tc.phase, got, tc.want)
		}
		if tc.phase == 1 && c.SDNReloadFailure(ctx, results["pve2"]) != reason {
			t.Fatal("failed to read the last task log line")
		}
		if tc.phase == 6 && c.SDNReloadFailure(ctx, results["pve2"]) != "network reload task failed; see the task log in Proxmox" {
			t.Fatal("unsanitized task detail surfaced")
		}
	}
}

func TestSDNReloadMembershipWithoutTasks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   map[string]struct{}
	}{
		{"no apply", http.StatusOK, `{"data":[{"node":"pve1","status":"online"}]}`, map[string]struct{}{"pve1": {}}},
		{"empty", http.StatusOK, `{"data":[]}`, nil},
		{"unreadable", http.StatusForbidden, "", nil},
		{"unnamed", http.StatusOK, `{"data":[{"node":"pve1","status":"online"},{}]}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
				"GET /api2/json/nodes": func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				},
				"GET /api2/json/nodes/pve1/tasks": func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, `{"data":[]}`)
				},
			})
			c.closedNodes = func(context.Context) ([]string, error) { return []string{"pve1"}, nil } // still a member
			members, tasks := c.SDNReloads(context.Background())
			if !maps.Equal(members, tc.want) || len(tasks) != 0 {
				t.Fatalf("members %v, want %v; tasks %v, want none", members, tc.want, tasks)
			}
		})
	}
}
