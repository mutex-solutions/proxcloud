package pve

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	snap        string // the config of snapshot s1, "" = as the server's
	tasks       string
	rules       string
	refuse      string // the write that Proxmox refuses
	serverError bool
	cut         string // the write after which the API ends
	failRead    int    // the read of the configuration, counted from 1, that Proxmox does not answer
	onRefusal   func() // simulate a concurrent edit before the step back
	noTask      int    // so many starts get no task from a busy node
	hangs       bool   // the task of a change of the configuration never ends
}

func newOffOn(t *testing.T) (*offOn, context.Context) {
	ctx, end := context.WithCancel(t.Context())
	v := &offOn{status: "running", cfg: `{"name":"a","scsi0":"zfs:vm-101-disk-0,size=10G"}`, tasks: "[]", rules: "[]"}
	do := func(what, status string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			v.calls = append(v.calls, what)
			if v.refuse == "first start" && what == "start" {
				v.refuse = ""
				if v.onRefusal != nil {
					v.onRefusal()
				}
				fmt.Fprint(w, `{"data":"UPID:pve1:1:0:0:x:101:u:"}`)
				return
			}
			if what == "start" && v.noTask > 0 {
				v.noTask--
				if v.onRefusal != nil {
					v.onRefusal()
				}
				dies(busyNoTask)(w, r)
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
			if what == "config" && v.hangs {
				fmt.Fprint(w, `{"data":"UPID:pve1:2:0:0:x:101:u:"}`)
				return
			}
			if what == "config" {
				var cfg VMConfig
				_ = json.Unmarshal([]byte(v.cfg), &cfg)
				_ = r.ParseForm()
				for key := range r.PostForm {
					if key != "digest" && key != "delete" {
						cfg[key] = r.FormValue(key)
					}
				}
				for _, key := range strings.Split(r.FormValue("delete"), ",") {
					delete(cfg, key)
				}
				raw, _ := json.Marshal(cfg)
				v.cfg = string(raw)
			}
			if what == "rollback" && v.snap != "" {
				v.cfg = v.snap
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
		"GET /api2/json/nodes":             say(`{"data":[{"node":"pve1","status":"online","maxmem":1073741824},{"node":"pve2","status":"online","maxmem":8589934592}]}`),
		"GET /api2/json/cluster/resources": get(`{"data":[{"type":"qemu","vmid":101,"node":"pve1","pool":"tp-p1","status":"%","name":"a"}]}`, &v.status),
		"GET " + vm + "/status/current":    get(`{"data":{"status":"%","qmpstatus":"%","name":"a"}}`, &v.status, &v.status),
		"GET " + vm + "/config": func(w http.ResponseWriter, r *http.Request) {
			if v.failRead--; v.failRead == 0 {
				http.Error(w, "no", http.StatusInternalServerError)
				return
			}
			get(`{"data":%}`, &v.cfg)(w, r)
		},
		"GET " + vm + "/pending": say(`{"data":[]}`),
		"GET /api2/json/nodes/pve1/tasks/UPID:pve1:2:0:0:x:101:u:/status": say(`{"data":{"status":"running"}}`),
		"GET " + vm + "/snapshot": say(`{"data":[{"name":"s1","snaptime":1},{"name":"current","parent":"s1"}]}`),
		"GET " + vm + "/snapshot/s1/config": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"data":%s}`, cmp.Or(v.snap, v.cfg))
		},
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

// A server with an ISO is checked with many reads before a start. A read that fails, whichever it is, is no refusal: the
// next sync tries again. A refusal is the last word, whatever was not read before it. The cluster list says all the time
// that the server runs: only the node's own answer counts.
func TestStartStoppedRetainsRecordWhenAReadFails(t *testing.T) {
	for name, ha := range map[string]bool{"ISO": false, "ISO and protection": true} {
		t.Run(name, func(t *testing.T) {
			state, reads, failAt, refuse, refused := "stopped", 0, 0, false, false
			p := &movePVE{cfg: attachedConfig(), ha: ha}
			s, _, _ := moveFake(t, p)
			next := s.C.http.Transport
			s.C.http.Transport = observationRoundTrip(func(r *http.Request) (*http.Response, error) {
				status, data := http.StatusOK, any(nil)
				if r.Method == http.MethodGet {
					reads++
				}
				switch path := strings.TrimPrefix(r.URL.Path, "/api2/json"); {
				case r.Method == http.MethodGet && reads == failAt:
					status = http.StatusInternalServerError
				case path == "/storage/media": // asked when the list fails, and not for a token that only reads
					status = http.StatusForbidden
				case path == "/cluster/resources":
					data = []any{map[string]any{"type": "qemu", "vmid": 500, "node": "pve1", "name": "server", "status": "running", "pool": "tp-p1"}}
				case path == "/nodes/pve1/tasks":
					data = []any{}
				case path == "/nodes/pve1/qemu/500/status/current":
					data = map[string]any{"status": state, "name": "server", "tags": p.cfg.Str("tags")}
				case path == "/nodes/pve1/qemu/500/status/start" && refuse:
					status, refused = http.StatusBadRequest, true
				case path == "/nodes/pve1/qemu/500/status/start":
					state, data = "running", buildUPID
				default:
					return next.RoundTrip(r)
				}
				body, err := json.Marshal(map[string]any{"data": data})
				return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header), Request: r}, err
			})
			start := func() (bool, error) {
				reads, refused = 0, false
				_, done, err := s.StartStopped(t.Context(), "p1", "500", cloud.StartAgain{})
				return done, err
			}
			for failAt = 1; ; failAt++ {
				state = "stopped"
				done, err := start()
				if reads < failAt {
					if !done || err != nil || state != "running" || failAt < 15 {
						t.Fatalf("no read failed: done %v, %v, %s after %d reads", done, err, state, reads)
					}
					break
				}
				if done != (state == "running") {
					t.Fatalf("read %d failed: done %v, %v, the server is %s", failAt, done, err, state)
				}
				refuse, state = true, "stopped"
				if done, err := start(); done != refused || err == nil && refused {
					t.Fatalf("read %d failed and the start was refused (%v): done %v, %v", failAt, refused, done, err)
				}
				refuse = false
			}
			failAt, state = 0, "stopped"
			s.MediaOpen = func(context.Context) bool { return false }
			if done, err := start(); !done || !errors.As(err, new(*ConflictError)) || state != "stopped" {
				t.Fatalf("a refusal: done %v, %v, the server is %s", done, err, state)
			}
		})
	}
}

// So it is without an ISO, on a site that has a store for them.
func TestStartStoppedRetainsRecordWhenTheConfigIsNotRead(t *testing.T) {
	v, ctx := newOffOn(t)
	v.status, v.failRead = "stopped", 2
	v.s.Media, v.s.MediaStore = &discFake{}, "media"
	if _, done, err := v.s.StartStopped(ctx, "p1", "101", cloud.StartAgain{}); done || err == nil || len(v.calls) != 0 {
		t.Fatalf("done %v, %v, calls %v", done, err, v.calls)
	}
	if up, done, err := v.s.StartStopped(ctx, "p1", "101", cloud.StartAgain{}); !done || err != nil || up == "" || v.status != "running" {
		t.Fatalf("the next try: %q, done %v, %v", up, done, err)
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

// A busy node began no task for the start of a restore, a rollback or a resize: it is sent again a few times, to the same
// server, while it is off and may start. After the last one the record stays for the sync.
func TestStartAgainWaitsForABusyNode(t *testing.T) {
	shortCloneBackoff(t)
	const ours, theirs = `{"name":"a","smbios1":"uuid=ours"}`, `{"name":"b","smbios1":"uuid=theirs"}`
	starts := func(n int) string { return "keep rollback" + strings.Repeat(" start", n) }
	for _, tc := range []struct {
		name      string
		noTask    int
		onRefusal func(v *offOn)
		want      error // nil: see fails
		fails     bool
		was       string
	}{
		{name: "for a moment", noTask: 2, was: starts(3) + " served"},
		{name: "for long", noTask: 100, fails: true, want: errNoStartTask, was: starts(startTries)},
		{name: "it runs after all", noTask: 100, onRefusal: func(v *offOn) { v.status = "running" }, was: starts(1) + " served"},
		{name: "another VM has the number", noTask: 100, onRefusal: func(v *offOn) {
			if v.noTask < 99 {
				v.cfg = theirs
			}
		}, fails: true, want: ErrOtherVM, was: starts(2)},
		{name: "the project was suspended", noTask: 100, onRefusal: func(v *offOn) {
			v.s.MayStart = func(context.Context) error { return errors.New("suspended") }
		}, fails: true, was: starts(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, ctx := newOffOn(t)
			v.cfg, v.noTask = ours, tc.noTask
			if tc.onRefusal != nil {
				v.onRefusal = func() { tc.onRefusal(v) }
			}
			err := v.s.RollbackServerSnapshot(ctx, "p1", "101", "s1", func(string) bool { return false }, func(context.Context, VMConfig, VMConfig) error { return nil })
			if (err != nil) != tc.fails || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err %v", err)
			}
			if got := strings.Join(v.calls, " "); got != tc.was {
				t.Fatalf("calls %q, want %q", got, tc.was)
			}
		})
	}
}
