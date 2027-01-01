package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// offOn is VM 101, and what was asked of it in order: "keep" and "served" are the record on the server's row.
type offOn struct {
	s           *Service
	calls       []string
	status      string
	cfg         string
	tasks       string
	rules       string
	refuse      string // the write that Proxmox refuses
	serverError bool
	cut         string // the write after which the API ends
}

func newOffOn(t *testing.T) (*offOn, context.Context) {
	ctx, end := context.WithCancel(t.Context())
	v := &offOn{status: "running", cfg: `{"name":"a","scsi0":"zfs:vm-101-disk-0,size=10G"}`, tasks: "[]", rules: "[]"}
	do := func(what, status string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			v.calls = append(v.calls, what)
			if v.refuse == "first start" && what == "start" {
				v.refuse = ""
				fmt.Fprint(w, `{"data":"UPID:pve1:1:0:0:x:101:u:"}`)
				return
			}
			if v.refuse == what {
				status := http.StatusBadRequest
				if v.serverError {
					status = http.StatusInternalServerError
				}
				http.Error(w, "no", status)
				return
			}
			if what == "config" {
				var cfg VMConfig
				_ = json.Unmarshal([]byte(v.cfg), &cfg)
				for _, key := range []string{"cores", "memory", "tags"} {
					cfg[key] = r.FormValue(key)
				}
				for _, key := range strings.Split(r.FormValue("delete"), ",") {
					delete(cfg, key)
				}
				raw, _ := json.Marshal(cfg)
				v.cfg = string(raw)
			}
			if status != "" {
				v.status = status
			}
			if v.cut == what {
				end()
			}
			fmt.Fprint(w, `{"data":"UPID:pve1:0:0:0:x:101:u:"}`)
		}
	}
	const vm = "/api2/json/nodes/pve1/qemu/101"
	get := func(format string, args ...*string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			out := format
			for _, a := range args {
				out = strings.Replace(out, "%", *a, 1)
			}
			fmt.Fprint(w, out)
		}
	}
	_, c := fakePVE(t, fakeRoutes{
		"GET /api2/json/nodes":                                            say(`{"data":[{"node":"pve1","status":"online","maxmem":1073741824},{"node":"pve2","status":"online","maxmem":8589934592}]}`),
		"GET /api2/json/cluster/resources":                                get(`{"data":[{"type":"qemu","vmid":101,"node":"pve1","pool":"tp-p1","status":"%","name":"a"}]}`, &v.status),
		"GET " + vm + "/status/current":                                   get(`{"data":{"status":"%","qmpstatus":"%","name":"a"}}`, &v.status, &v.status),
		"GET " + vm + "/config":                                           get(`{"data":%}`, &v.cfg),
		"GET " + vm + "/snapshot":                                         say(`{"data":[{"name":"s1","snaptime":1},{"name":"current","parent":"s1"}]}`),
		"GET " + vm + "/snapshot/s1/config":                               get(`{"data":%}`, &v.cfg),
		"GET " + vm + "/firewall/rules":                                   get(`{"data":%}`, &v.rules),
		"GET /api2/json/nodes/pve1/tasks":                                 get(`{"data":%}`, &v.tasks),
		"GET /api2/json/nodes/pve1/tasks/UPID:pve1:0:0:0:x:101:u:/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
		"GET /api2/json/nodes/pve1/tasks/UPID:pve1:1:0:0:x:101:u:/status": say(`{"data":{"status":"stopped","exitstatus":"start failed"}}`),
		"POST " + vm + "/status/shutdown":                                 do("shutdown", "stopped"),
		"POST " + vm + "/status/start":                                    do("start", "running"),
		"POST " + vm + "/config":                                          do("config", ""),
		"POST " + vm + "/snapshot/s1/rollback":                            do("rollback", "stopped"),
	})
	v.s = &Service{C: c, PoolPrefix: "tp-", StartAgain: func(_ context.Context, rec *cloud.StartAgain) error {
		if rec == nil {
			v.calls = append(v.calls, "served")
		} else {
			v.calls = append(v.calls, "keep")
		}
		return nil
	}}
	return v, ctx
}

// A server that ran runs again after a resize or a rollback, also when Proxmox refuses the new configuration. When the API
// ends in between, the record of the start stays on the server's row for the sync.
func TestStoppedServerIsStartedAgain(t *testing.T) {
	resize := func(ctx context.Context, s *Service) error {
		return s.ResizeServer(ctx, "p1", "101", ServerSpec{Slug: "s", VCPUs: 1, RAMMb: 512}, 10, nil)
	}
	rollback := func(ctx context.Context, s *Service) error {
		return s.RollbackServerSnapshot(ctx, "p1", "101", "s1", func(string) bool { return false }, func(context.Context, VMConfig, VMConfig) error { return nil })
	}
	for _, tc := range []struct {
		name             string
		do               func(context.Context, *Service) error
		off              bool
		refuse, cut, was string
		fails            bool
	}{
		{name: "resize", do: resize, was: "keep shutdown config start served"},
		{name: "resize of a server that is off", do: resize, off: true, was: "config"},
		{name: "resize refused", do: resize, refuse: "config", fails: true, was: "keep shutdown config start served"},
		{name: "resize, both starts refused", do: resize, refuse: "start", fails: true, was: "keep shutdown config start config start served"},
		{name: "resize cut after the shutdown", do: resize, cut: "shutdown", fails: true, was: "keep shutdown"},
		{name: "rollback", do: rollback, was: "keep rollback start served"},
		{name: "rollback cut", do: rollback, cut: "rollback", fails: true, was: "keep rollback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, ctx := newOffOn(t)
			v.refuse, v.cut = tc.refuse, tc.cut
			if tc.off {
				v.status = "stopped"
			}
			if err := tc.do(ctx, v.s); (err != nil) != tc.fails {
				t.Fatalf("err %v", err)
			}
			if got := strings.Join(v.calls, " "); got != tc.was {
				t.Fatalf("calls %q, want %q", got, tc.was)
			}
		})
	}
	t.Run("not stopped without the record", func(t *testing.T) {
		v, ctx := newOffOn(t)
		v.s.StartAgain = func(context.Context, *cloud.StartAgain) error { return errors.New("no database") }
		if resize(ctx, v.s) == nil || rollback(ctx, v.s) == nil || len(v.calls) != 0 {
			t.Fatalf("calls %v", v.calls)
		}
	})
}

// StartStopped starts a server only when nothing works on it, it has its disks and its groups are those from before.
func TestStartStopped(t *testing.T) {
	const web = `[{"pos":0,"type":"group","action":"gwebwebw","enable":1}]`
	groups := groupsKey([]FirewallRule{groupRef("gwebwebw")})
	for _, tc := range []struct {
		name                                       string
		status, cfg, tasks, rules, groups, refused string
		started, done, fails                       bool
	}{
		{name: "off", started: true, done: true},
		{name: "off, with its groups", rules: web, groups: groups, started: true, done: true},
		{name: "off, with other groups", groups: groups, done: true, fails: true},
		{name: "runs already", status: "running", done: true},
		{name: "a task still runs", tasks: `[{"upid":"UPID:pve1:0:0:0:qmrestore:101:u:","type":"qmrestore","id":"101"}]`},
		{name: "locked", cfg: `{"name":"a","lock":"rollback","scsi0":"zfs:vm-101-disk-0,size=10G"}`},
		{name: "its disks are gone", cfg: `{"memory":"128"}`, done: true, fails: true},
		{name: "Proxmox refuses", refused: "start", started: true, done: true, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, ctx := newOffOn(t)
			v.status, v.refuse = "stopped", tc.refused
			for to, from := range map[*string]string{&v.status: tc.status, &v.cfg: tc.cfg, &v.tasks: tc.tasks, &v.rules: tc.rules} {
				if from != "" {
					*to = from
				}
			}
			up, done, err := v.s.StartStopped(ctx, "p1", "101", cloud.StartAgain{Groups: tc.groups})
			if done != tc.done || (err != nil) != tc.fails || slices.Contains(v.calls, "start") != tc.started || (up != "") != (tc.started && !tc.fails) {
				t.Fatalf("task %q, done %v, %v, calls %v", up, done, err, v.calls)
			}
		})
	}
}

func TestResizeHostRoomAndRefusedStart(t *testing.T) {
	v, ctx := newOffOn(t)
	v.cfg = `{"cores":"1","memory":"512","tags":"fl-small;other"}`
	original := v.cfg
	spec := ServerSpec{Slug: "large", VCPUs: 2, RAMMb: 1025, DiskGb: 20}
	var conflict *ConflictError
	if err := v.s.ResizeServer(ctx, "p1", "101", spec, 10, nil); !errors.As(err, &conflict) || !strings.Contains(conflict.Msg, "RAM") || len(v.calls) != 0 {
		t.Fatal(err, v.calls)
	}
	// The host fits exactly, but the first start still fails.
	spec.RAMMb, spec.DiskGb, v.refuse = 1024, 0, "first start"
	if err := v.s.ResizeServer(ctx, "p1", "101", spec, 10, nil); !errors.As(err, &conflict) || v.status != "running" || v.cfg != original ||
		strings.Join(v.calls, " ") != "keep shutdown config start config start served" {
		t.Fatal(err, v.calls, v.status, v.cfg)
	}
}

func TestStartAgainRetainsRecordAfterHTTP500(t *testing.T) {
	v, ctx := newOffOn(t)
	v.refuse, v.serverError = "start", true
	if err := v.s.ResizeServer(ctx, "p1", "101", ServerSpec{Slug: "s", VCPUs: 1, RAMMb: 512}, 10, nil); err == nil || strings.Join(v.calls, " ") != "keep shutdown config start" {
		t.Fatalf("after the failed start: %v, calls %v", err, v.calls)
	}
	if _, done, err := v.s.StartStopped(ctx, "p1", "101", cloud.StartAgain{}); done || err == nil {
		t.Fatalf("retry after another HTTP 500: done %v, %v", done, err)
	}
	v.refuse = ""
	if _, done, err := v.s.StartStopped(ctx, "p1", "101", cloud.StartAgain{}); !done || err != nil {
		t.Fatalf("retry after Proxmox recovered: done %v, %v", done, err)
	}
}

// The sync starts a server after a restore that nobody saw end only once its outbound policy is set.
func TestStartStoppedSetsTheOutboundPolicy(t *testing.T) {
	v, ctx := newOffOn(t)
	v.status = "stopped"
	groups := groupsKey(nil)
	fails := errors.New("no answer")
	v.s.RestoreEgress = func(context.Context, *ClusterResource) error { v.calls = append(v.calls, "egress"); return fails }
	if _, done, err := v.s.StartStopped(ctx, "p1", "101", cloud.StartAgain{Groups: groups}); done || !errors.Is(err, fails) || !slices.Equal(v.calls, []string{"egress"}) {
		t.Fatalf("not set: done %v, %v, calls %v", done, err, v.calls)
	}
	fails = nil
	if _, done, err := v.s.StartStopped(ctx, "p1", "101", cloud.StartAgain{Groups: groups}); !done || err != nil || !slices.Equal(v.calls, []string{"egress", "egress", "start"}) {
		t.Fatalf("set: done %v, %v, calls %v", done, err, v.calls)
	}
}
