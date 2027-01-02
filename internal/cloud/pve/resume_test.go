package pve

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

// A create job's next run takes the server a stopped run named only if the vmid holds it: the server's name and the
// portal's tag, in the project's pool, on the VM whose uuid the run recorded. With none recorded such a server may be
// another create's, and it is left as it is. A node that is down cannot tell, so the run waits; and a project that takes
// no new usage any more keeps the server stopped.
func TestResumedServer(t *testing.T) {
	const vm = "/api2/json/nodes/pve1/qemu/500"
	for _, c := range []struct {
		name, tags, status, lock, listLock string
		vmPool, reqPool                    string
		nodeDown, refused                  bool
		want                               string // "server", "none", "busy" or "unproven"
		started                            int
		uuid                               string // the VM's ("ours" when empty)
		unrecorded                         bool   // the run recorded no uuid, else "ours"
	}{
		{name: "web-1", tags: TagManaged, status: "running", want: "server"},
		{name: "web-1", tags: TagManaged, status: "stopped", want: "server", started: 1},
		{name: "web-1", tags: TagManaged, status: "stopped", refused: true, want: "server"},
		{name: "web-2", tags: TagManaged, status: "running", want: "none"},
		{name: "web-1", tags: "", status: "running", want: "none"},
		{name: "web-1", tags: TagManaged, status: "running", nodeDown: true, want: "busy"},
		{name: "web-1", tags: TagManaged, status: "stopped", lock: "destroyed", want: "busy"},
		{name: "web-1", tags: TagManaged, status: "running", listLock: "destroyed", want: "busy"},
		{name: "web-1", tags: TagManaged, status: "stopped", unrecorded: true, want: "unproven"},
		{name: "web-2", tags: TagManaged, status: "running", unrecorded: true, want: "none"},
		{name: "web-1", tags: TagManaged, status: "running", unrecorded: true, nodeDown: true, want: "busy"},
		{name: "web-1", tags: TagManaged, status: "stopped", uuid: "theirs", want: "none"},
		{name: "web-1", tags: TagManaged, status: "stopped", vmPool: "appliances", reqPool: "appliances", want: "server", started: 1},
		{name: "web-1", tags: TagManaged, status: "stopped", reqPool: "appliances", want: "none"},
		{name: "web-1", tags: TagManaged, status: "stopped", vmPool: "appliances", want: "none"},
	} {
		t.Run(fmt.Sprintf("%s %q %s down=%v refused=%v uuid=%s unrecorded=%v lock=%s listLock=%s pool=%s requested=%s", c.name, c.tags, c.status, c.nodeDown, c.refused, c.uuid, c.unrecorded, c.lock, c.listLock, c.vmPool, c.reqPool), func(t *testing.T) {
			b := &buildCluster{name: c.name}
			ps := b.service(t, fakeRoutes{
				"GET " + vm + "/config":         say(fmt.Sprintf(`{"data":{"name":%q,"tags":%q,"smbios1":"uuid=%s","lock":%q}}`, c.name, c.tags, cmp.Or(c.uuid, "ours"), c.lock)),
				"GET " + vm + "/status/current": say(fmt.Sprintf(`{"data":{"status":%q,"name":%q}}`, c.status, c.name)),
				"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("type") == "node" {
						st := "online"
						if c.nodeDown {
							st = "offline"
						}
						fmt.Fprintf(w, `{"data":[{"type":"node","node":"pve1","status":%q}]}`, st)
						return
					}
					fmt.Fprintf(w, `{"data":[{"id":"qemu/500","type":"qemu","vmid":500,"node":"pve1","pool":%q,"name":%q,"lock":%q}]}`, cmp.Or(c.vmPool, "tp-p1"), c.name, c.listLock)
				},
			})
			req := buildReq
			req.Pool = c.reqPool
			if c.refused {
				req.StillWanted = func(context.Context) error { return errors.New("the project is suspended") }
			}
			recorded := "ours"
			if c.unrecorded {
				recorded = ""
			}
			cr, err := ps.ResumedServer(context.Background(), req, 500, recorded)
			got := "none"
			switch {
			case errors.Is(err, ErrBuildBusy):
				got = "busy"
			case errors.Is(err, ErrBuildUnproven):
				got = "unproven"
			case err != nil:
				t.Fatal(err)
			case cr != nil:
				got = "server"
			}
			if got != c.want || b.started != c.started {
				t.Fatalf("%s with %d starts, want %s with %d", got, b.started, c.want, c.started)
			}
			if cr != nil && (cr.ExternalID != "500" || cr.Data[DataCreateWarning] != nil) {
				t.Fatalf("row %s %+v", cr.ExternalID, cr.Data)
			}
		})
	}
}

// RemoveBuild destroys only the clone that has the stopped run's build name, and waits for one that is locked.
func TestRemoveBuild(t *testing.T) {
	const buildName = "pc-build-1700000000-0123456789ab"
	for _, c := range []struct {
		listName, name, lock string
		vmPool, reqPool      string
		want                 int
		busy                 bool
	}{
		{listName: buildName, name: buildName, want: 500},
		{listName: "", name: buildName, want: 500},    // the list lags the clone: the recorded vmid and its config tell
		{listName: "", name: "web-1", want: 0},        // the vmid holds a VM that is not this build's
		{listName: buildName, name: "web-1", want: 0}, // renamed: a server now, not a build
		{listName: "pc-build-1700000000-ffffffffffff", name: "pc-build-1700000000-ffffffffffff", want: 0},
		{listName: buildName, name: buildName, lock: "clone", want: 500, busy: true},
		{listName: buildName, name: buildName, vmPool: "appliances", reqPool: "appliances", want: 500},
		{listName: buildName, name: buildName, reqPool: "appliances", want: 0},
		{listName: buildName, name: buildName, vmPool: "appliances", want: 0},
	} {
		b := &buildCluster{name: c.name, lock: c.lock}
		ps := b.service(t, fakeRoutes{
			"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("type") == "node" {
					fmt.Fprint(w, `{"data":[{"type":"node","node":"pve1","status":"online"}]}`)
					return
				}
				fmt.Fprintf(w, `{"data":[{"id":"qemu/500","type":"qemu","vmid":500,"node":"pve1","pool":%q,"name":%q,"lock":%q}]}`, cmp.Or(c.vmPool, "tp-p1"), c.listName, c.lock)
			},
		})
		var vmid int
		var err error
		if c.reqPool != "" {
			vmid, err = ps.RemoveBuildInPool(t.Context(), c.reqPool, buildName, 500)
		} else {
			vmid, err = ps.RemoveBuild(t.Context(), "p1", buildName, 500)
		}
		if vmid != c.want || errors.Is(err, ErrBuildBusy) != c.busy || (!c.busy && err != nil) {
			t.Fatalf("%+v: vmid %d, err %v", c, vmid, err)
		}
		if wantDeleted := c.want != 0 && !c.busy; (b.deleted == 1) != wantDeleted {
			t.Fatalf("%+v: %d destroys", c, b.deleted)
		}
	}
}

// A clone is in no pool, and hidden from the token, until its task ends: the next run waits for the task, and names a clone
// that was cut off to the operator instead of waiting for it. It destroys only what the pool has under the build name.
func TestRemoveStoppedClone(t *testing.T) {
	const buildName = "pc-build-1700000000-0123456789ab"
	const hidden, there, free = "hidden", "there", "free"
	for name, c := range map[string]struct {
		task   string // the answer of the task's status
		code   int    // and its HTTP status (0 = 200)
		vm     string // config of the vmid, or hidden, there (whole and in the pool), free
		busy   bool
		failed bool
		left   bool
		want   int
	}{
		"at work":                             {task: `{"data":{"status":"running"}}`, vm: hidden, busy: true},
		"its node is down":                    {code: 595, vm: hidden, busy: true},
		"not to be read":                      {code: 500, vm: hidden, failed: true},
		"done":                                {task: `{"data":{"status":"stopped","exitstatus":"OK"}}`, vm: there, want: 500},
		"cut off, not seen":                   {task: `{"data":{"status":"stopped","exitstatus":"unexpected status"}}`, vm: hidden, left: true},
		"cut off, the task's log is lost":     {code: 400, task: `{"data":null,"errors":{"upid":"no such task"}}`, vm: hidden, left: true},
		"cut off before its first disk":       {task: `{"data":{"status":"stopped","exitstatus":"unexpected status"}}`, vm: `{"lock":"clone"}`, left: true},
		"cut off after its first disk":        {task: `{"data":{"status":"stopped","exitstatus":"unexpected status"}}`, vm: `{"lock":"clone","name":"` + buildName + `"}`, left: true},
		"failed, and another clone has it":    {task: `{"data":{"status":"stopped","exitstatus":"clone failed"}}`, vm: `{"lock":"clone","name":"pc-build-1700000000-ffffffffffff"}`},
		"failed, and another server has it":   {task: `{"data":{"status":"stopped","exitstatus":"clone failed"}}`, vm: `{"name":"web-2"}`},
		"failed, its number was taken":        {task: `{"data":{"status":"stopped","exitstatus":"unable to create VM 500: config file already exists"}}`, vm: hidden},
		"failed, and it removed what it made": {task: `{"data":{"status":"stopped","exitstatus":"clone failed"}}`, vm: free},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(prev)
			b := &buildCluster{name: buildName}
			routes := fakeRoutes{
				"GET /api2/json/nodes/pve1/tasks/" + buildUPID + "/status": func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(cmp.Or(c.code, http.StatusOK))
					fmt.Fprint(w, c.task)
				},
			}
			if c.vm != there {
				routes["GET /api2/json/cluster/resources"] = say(`{"data":[]}`)
				routes["GET /api2/json/nodes/pve1/qemu/500/config"] = say(`{"data":` + c.vm + `}`)
			}
			if c.vm == hidden {
				routes["GET /api2/json/nodes/pve1/qemu/500/config"] = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }
			}
			if c.vm != free {
				routes["GET /api2/json/cluster/nextid"] = func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"errors":{"vmid":"VM 500 already exists"}}`)
				}
			}
			vmid, err := b.service(t, routes).RemoveStoppedClone(t.Context(), "p1", buildName, 500, buildUPID)
			if errors.Is(err, ErrBuildBusy) != c.busy || (err != nil) != (c.busy || c.failed) || err == nil && vmid != c.want || (b.deleted == 1) != (c.want != 0) {
				t.Fatalf("vmid %d, %v, %d destroys", vmid, err, b.deleted)
			}
			if got := strings.Contains(log.String(), "alert=pve_clone_left vmid=500"); got != c.left {
				t.Fatalf("named to the operator: %v, want %v; log:\n%s", got, c.left, log.String())
			}
		})
	}
}

// A create that knows its clone's uuid names it: another VM under the same build name and number is not touched, not before
// the stop and not when it takes the clone's place during it.
func TestRemoveBuildHoldsToTheRecordedUUID(t *testing.T) {
	const buildName = "pc-build-1700000000-0123456789ab"
	for name, c := range map[string]struct {
		uuid, after      string // the VM's, and from the stop on
		pending          string // what its config says for the next start, when that is another one
		want             int
		stopped, deleted int
	}{
		"its own":              {uuid: "mine", after: "mine", want: 500, stopped: 1, deleted: 1},
		"another VM":           {uuid: "other", after: "other"},
		"no uuid to be seen":   {},
		"replaced by the stop": {uuid: "mine", after: "other", want: 500, stopped: 1},
		"ours only pending":    {uuid: "other", after: "other", pending: "mine"},
		"ours pending, later":  {uuid: "mine", after: "other", pending: "mine", want: 500, stopped: 1},
		"another one pending":  {uuid: "mine", after: "mine", pending: "other", want: 500, stopped: 1, deleted: 1},
	} {
		t.Run(name, func(t *testing.T) {
			b := &buildCluster{name: buildName}
			ps := b.service(t, fakeRoutes{
				"GET /api2/json/cluster/resources": say(`{"data":[{"id":"qemu/500","type":"qemu","vmid":500,"node":"pve1","pool":"tp-p1","name":"` + buildName + `"}]}`),
				"GET /api2/json/nodes/pve1/qemu/500/config": func(w http.ResponseWriter, r *http.Request) {
					b.mu.Lock()
					defer b.mu.Unlock()
					uuid := c.uuid
					if b.stopped > 0 {
						uuid = c.after
					}
					if c.pending != "" && r.URL.Query().Get("current") != "1" {
						uuid = c.pending
					}
					fmt.Fprintf(w, `{"data":{"name":%q,"smbios1":"uuid=%s"}}`, buildName, uuid)
				},
			})
			vmid, err := ps.RemoveBuild(WithServerIdentity(t.Context(), "mine"), "p1", buildName, 500)
			if err != nil || vmid != c.want || b.stopped != c.stopped || b.deleted != c.deleted {
				t.Fatalf("vmid %d, %v, %d stops, %d destroys", vmid, err, b.stopped, b.deleted)
			}
		})
	}
}

func TestRemoveBuildInPoolRequiresBuildName(t *testing.T) {
	b := &buildCluster{}
	s := b.service(t, fakeRoutes{
		"GET /api2/json/cluster/resources": func(w http.ResponseWriter, _ *http.Request) {
			t.Error("looked up VMs without a build name")
			fmt.Fprint(w, `{"data":[]}`)
		},
	})
	id, err := s.RemoveBuildInPool(t.Context(), "appliances", "", 501)
	if id != 0 || err == nil || b.stopped != 0 || b.deleted != 0 {
		t.Fatalf("remove without a build name: id %d, error %v, %d stops and %d deletes", id, err, b.stopped, b.deleted)
	}
}

func TestRemoveLBCreateSlot(t *testing.T) {
	const buildName = "pc-build-1700000000-0123456789ab"
	req := buildReq
	req.LoadBalancerID = "abcdef"
	for _, tc := range []struct {
		name, recorded, liveUUID, tags string
		vmName                         string // req.Name when empty
		dead, hidden, busy, deleted    bool
		lost                           bool // the balancer's lease ends during the stop
	}{
		{name: "reused before clone", liveUUID: "theirs"},
		{name: "reused after clone", recorded: "ours", liveUUID: "theirs", dead: true},
		{name: "reused under the build name", recorded: "ours", liveUUID: "theirs", vmName: buildName, dead: true},
		{name: "held but not listed", recorded: "ours", hidden: true, dead: true, busy: true},
		{name: "same VM without tag", recorded: "ours", liveUUID: "ours", dead: true, busy: true},
		{name: "published during retry", recorded: "ours", liveUUID: "ours", tags: LBTag(req.LoadBalancerID), busy: true},
		{name: "published before exhaustion", recorded: "ours", liveUUID: "ours", tags: LBTag(req.LoadBalancerID), dead: true, deleted: true},
		{name: "lease lost during the stop", recorded: "ours", liveUUID: "ours", tags: LBTag(req.LoadBalancerID), dead: true, lost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b := &buildCluster{name: cmp.Or(tc.vmName, req.Name)}
			routes := fakeRoutes{
				"GET /api2/json/cluster/nextid": func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"errors":{"vmid":"VM 500 already exists"}}`)
				},
				"GET /api2/json/nodes/pve1/qemu/500/config": say(fmt.Sprintf(`{"data":{"name":%q,"tags":%q,"smbios1":"uuid=%s"}}`, b.name, tc.tags, tc.liveUUID)),
			}
			if tc.hidden {
				routes["GET /api2/json/cluster/resources"] = say(`{"data":[]}`)
			}
			if tc.lost {
				routes["POST /api2/json/nodes/pve1/qemu/500/status/stop"] = func(w http.ResponseWriter, _ *http.Request) {
					cancel()
					fmt.Fprint(w, `{"data":null}`)
				}
			}
			err := b.service(t, routes).RemoveLBCreateSlot(ctx, req, buildName, 500, tc.recorded, tc.dead)
			var left *VMLeftError
			if tc.lost && errors.As(err, &left) { // the next holder has the VM
				err = nil
			} else if tc.lost {
				t.Fatalf("cleanup went on without the lease: %v", err)
			}
			if (tc.busy && !errors.Is(err, ErrBuildBusy)) || (!tc.busy && err != nil) || (b.deleted == 1) != tc.deleted || b.started != 0 {
				t.Fatalf("cleanup: stopped=%d deleted=%d started=%d (%v)", b.stopped, b.deleted, b.started, err)
			}
		})
	}
}

// A node that goes down during an appliance's clone leaves a VM with the lock of a clone, in no pool, that no wait removes.
// Nothing was allocated for it, so the slot ends, also while the node is still down, and the operator gets the number. A
// clone that is in the pool is the sweep's (RemoveStaleBuilds).
func TestRemoveLBCreateSlotEndsACloneThatWasCutOff(t *testing.T) {
	const (
		buildName = "pc-build-1700000000-0123456789ab"
		cut       = `{"data":{"name":"` + buildName + `","lock":"clone"}}`
		none      = `{"data":[]}`
		listed    = `{"data":[{"id":"qemu/500","type":"qemu","vmid":500,"node":"pve1","name":"` + buildName + `","lock":"clone"}]}`
		pooled    = `{"data":[{"id":"qemu/500","type":"qemu","vmid":500,"node":"pve1","pool":"tp-p1","name":"` + buildName + `"}]}`
	)
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			fmt.Fprint(w, `{"data":null}`)
		}
	}
	req := buildReq
	req.LoadBalancerID = "abcdef"
	for _, tc := range []struct {
		name, uuid, list string
		config, tasks    http.HandlerFunc
		busy, quiet      bool
		down             bool // the cluster calls the node offline
	}{
		{name: "hidden", list: none, config: status(http.StatusForbidden), tasks: say(none)},
		{name: "seen in no pool", list: listed, config: say(cut), tasks: say(none)},
		{name: "still cloned", list: none, config: status(http.StatusForbidden), tasks: say(`{"data":[{"type":"qmclone","id":"9000"}]}`), busy: true},
		{name: "whole", list: none, config: say(`{"data":{"name":"` + buildName + `"}}`), tasks: say(none), busy: true},
		{name: "the node is down", list: none, config: status(595), tasks: status(595)},
		{name: "the node is down and the VM is hidden", list: none, config: status(http.StatusForbidden), tasks: status(595)},
		{name: "whole, the node does not answer", list: pooled, config: status(595), tasks: status(595)},
		{name: "whole, the node is down", list: pooled, config: status(595), tasks: status(595), down: true, quiet: true},
		{name: "whole and recorded, the node does not answer", uuid: "ours", list: none, config: status(595), tasks: status(595), busy: true},
		{name: "whole and recorded, the node is down", uuid: "ours", list: pooled, config: status(595), tasks: status(595), down: true, busy: true},
		{name: "the tasks cannot be read", list: none, config: status(http.StatusForbidden), tasks: status(http.StatusInternalServerError), busy: true},
		{name: "its clone had ended", uuid: "ours", list: none, config: status(http.StatusForbidden), tasks: say(none), busy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)
			b := &buildCluster{}
			s := b.service(t, fakeRoutes{
				"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("type") == "node" {
						fmt.Fprintf(w, `{"data":[{"type":"node","node":"pve1","status":%q}]}`, map[bool]string{true: "offline", false: "online"}[tc.down])
						return
					}
					fmt.Fprint(w, tc.list)
				},
				"GET /api2/json/cluster/nextid": func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"errors":{"vmid":"VM 500 already exists"}}`)
				},
				"GET /api2/json/nodes/pve1/qemu/500/config": tc.config,
				"GET /api2/json/nodes/pve1/tasks":           tc.tasks,
			})
			for _, dead := range []bool{false, true} {
				if err := s.RemoveLBCreateSlot(t.Context(), req, buildName, 500, tc.uuid, dead); errors.Is(err, ErrBuildBusy) != tc.busy || !tc.busy && err != nil {
					t.Fatalf("dead %v: %v, want busy %v", dead, err, tc.busy)
				}
			}
			if out := logged.String(); strings.Contains(out, "pve_clone_left") == (tc.busy || tc.quiet) || !tc.busy && !tc.quiet && !strings.Contains(out, "vmid=500") || b.stopped+b.deleted != 0 {
				t.Fatalf("%d stops, %d destroys, the log says:\n%s", b.stopped, b.deleted, out)
			}
		})
	}
}
