package project

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// liveHost is a Proxmox host that keeps what it is sent for the one VM 150, cloned from template 9010.
type liveHost struct {
	sync.Mutex
	cfg     map[string]any // nil without the VM
	status  string
	options map[string]any
	sets    []map[string]any
	entries []map[string]any
	rules   []map[string]any
	check   func() // runs with the guest's own check, right before the VM gets its registration
}

func (l *liveHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.Lock()
	defer l.Unlock()
	_ = r.ParseForm()
	form := map[string]any{}
	for k := range r.Form {
		form[k] = r.Form.Get(k)
	}
	const image = "pc-runner-image;pc-img-ubuntu-2404-runner;pc-v-202612301200"
	const task = "UPID:pve1:task"
	template := map[string]any{"type": "qemu", "node": "pve1", "vmid": 9010, "maxdisk": 8 << 30, "pool": "pc-templates", "template": 1, "tags": image}
	var data any
	route, vm := r.Method+" "+strings.TrimPrefix(r.URL.Path, "/api2/json"), false
	if rest, ok := strings.CutPrefix(r.URL.Path, "/api2/json/nodes/pve1/qemu/150"); ok {
		route, vm = r.Method+" vm"+rest, true
	}
	if vm && l.cfg == nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	switch route {
	case "GET /nodes/pve1/certificates/info":
		data = []any{map[string]any{"filename": "pve-root-ca.pem", "fingerprint": strings.Repeat("a", 64)}}
	case "GET /nodes":
		data = []any{map[string]any{"node": "pve1", "status": "online"}}
	case "GET /pools/proxcloud-runners":
		members := []any{}
		if l.cfg != nil {
			members = append(members, map[string]any{"type": "qemu", "node": "pve1", "vmid": 150})
		}
		data = map[string]any{"poolid": "proxcloud-runners", "members": members}
	case "GET /cluster/nextid":
		data = "150"
	case "GET /cluster/resources":
		switch r.Form.Get("type") {
		case "vm":
			data = []any{template}
		case "node":
			data = []any{map[string]any{"type": "node", "node": "pve1", "status": "online"}}
		case "storage":
			data = []any{map[string]any{"type": "storage", "node": "pve1", "storage": "runner", "status": "available", "maxdisk": 500 << 30, "disk": 0}}
		}
	case "GET /storage":
		data = []any{map[string]any{"storage": "runner", "type": "lvmthin", "content": "images"}}
	case "GET /nodes/pve1/storage/runner/content", "GET /cluster/firewall/groups", "GET /cluster/firewall/ipset", "GET /nodes/pve1/qemu/9010/firewall/rules":
		data = []any{}
	case "GET /nodes/pve1/qemu/9010/config":
		data = map[string]any{"template": 1, "tags": image, "scsihw": "virtio-scsi-single", "scsi0": "runner:base-9010-disk-0,size=8G"}
	case "POST /nodes/pve1/qemu/9010/clone":
		l.cfg = map[string]any{"name": form["name"], "digest": "d", "boot": "order=scsi0", "scsihw": "virtio-scsi-single", "scsi0": "runner:vm-150-disk-1,size=8G", "ide2": "runner:vm-150-cloudinit,media=cdrom", "smbios1": "uuid=owned"}
		l.status, data = "stopped", task
	case "GET /nodes/pve1/tasks/" + task + "/status":
		data = map[string]any{"status": "stopped", "exitstatus": "OK"}
	case "GET /cluster/firewall/options":
		data = map[string]any{"enable": 1}
	case "GET /nodes/pve1/firewall/options":
		data = map[string]any{"nftables": 1}
	case "GET /cluster/sdn/zones":
		data = []any{map[string]any{"zone": "pcrunzon", "type": "simple", "nodes": "pve1"}}
	case "GET /cluster/sdn/vnets/pcrunnet":
		data = map[string]any{"vnet": "pcrunnet", "zone": "pcrunzon"}
	case "GET /cluster/sdn/vnets/pcrunnet/subnets":
		data = []any{map[string]any{"cidr": "10.55.0.0/24", "gateway": "10.55.0.1", "snat": 1}}
	case "GET vm/config":
		data = l.cfg
	case "POST vm/config":
		for k := range strings.SplitSeq(r.Form.Get("delete"), ",") {
			delete(l.cfg, k)
		}
		delete(form, "delete")
		for k, v := range form {
			l.cfg[k] = v
		}
		data = task
	case "PUT vm/resize":
		l.cfg["scsi0"], data = "runner:vm-150-disk-1,size="+r.Form.Get("size"), task
	case "GET vm/status/current":
		data = map[string]any{"status": l.status}
	case "POST vm/status/start":
		l.status, data = "running", task
	case "DELETE vm":
		l.cfg, data = nil, task
	case "GET vm/firewall/options":
		data = l.options
	case "PUT vm/firewall/options":
		l.options = form
	case "GET vm/firewall/ipset":
		data = slices.Clone(l.sets)
	case "POST vm/firewall/ipset":
		l.sets = append(l.sets, form)
	case "GET vm/firewall/ipset/ipfilter-net0":
		data = slices.Clone(l.entries)
	case "POST vm/firewall/ipset/ipfilter-net0":
		l.entries = append(l.entries, form)
	case "GET vm/firewall/rules":
		for i := range l.rules {
			l.rules[i]["pos"] = i
		}
		data = l.rules
	case "POST vm/firewall/rules": // on top, whatever position was asked for
		form["enable"] = 1
		l.rules = slices.Insert(l.rules, 0, form)
	case "POST vm/agent/exec":
		if strings.Contains(r.Form.Get("command"), "pc-runner-check") {
			l.check()
		}
		data = map[string]any{"pid": 7}
	case "GET vm/agent/exec-status":
		data = map[string]any{"exited": 1, "exitcode": 0}
	case "POST vm/agent/file-write":
	default:
		http.Error(w, "unexpected "+route, http.StatusNotImplemented)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

// measuredSite reads the node of liveHost for each admission and leases one address.
type measuredSite struct{ c *pve.Client }

func (m measuredSite) ResolveRunner(ctx context.Context, _, _ string, _ runners.Config, b runners.Binding) (runners.Admission, error) {
	rows, err := m.c.ClusterResources(ctx, "vm")
	if err != nil {
		return runners.Admission{}, err
	}
	stores, err := m.c.DetectStorage(ctx)
	return runners.Admission{Binding: b, PoolLimit: 10, SiteLimit: 10, Effective: 2, ScaleSetID: 42, VMQualified: true, OpenUntil: time.Now().Add(time.Hour),
		Candidate: runners.Candidate{Node: "pve1", Images: rows, RootStore: stores["runner"], MaxCreating: 1}}, err
}

func (measuredSite) Resolve(_ context.Context, _ runners.Pool, v runners.VM) (pve.RunnerAttachment, error) {
	return pve.RunnerAttachment{Slot: v.ID, Cluster: v.Cluster, UUID: v.UUID, Lease: "lease", CIDR: "10.55.0.0/24", IP: "10.55.0.3", Gateway: "10.55.0.1", Resolver: "1.1.1.1", Deny: "198.51.100.1/32", MAC: "02:00:00:00:00:01"}, nil
}

func (measuredSite) Release(context.Context, runners.Pool, runners.VM) error { return nil }

// All pools of an installation share 5,000 requests per hour. One VM, from its reservation to its removal, may spend only
// a small part of them, and a group that is opened to public repositories meanwhile still gets no registration.
func TestRunnerVMRequestsToGitHub(t *testing.T) {
	for name, open := range map[string]bool{"private group": false, "group opened before the mint": true} {
		t.Run(name, func(t *testing.T) {
			s := newRunnerSite(t)
			s.register("g1")
			revision := s.connect()
			s.host()
			host := &liveHost{}
			backend := httptest.NewServer(host)
			t.Cleanup(backend.Close)
			ps, err := pve.NewService(pve.Config{APIURL: backend.URL, TokenID: "t", Secret: "s"}, "compute", "pc-")
			s.must(err)
			s.h.pveFor = func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
			site := measuredSite{ps.C}
			s.h.SetRunnerGate(site)
			s.h.SetRunnerRuntime(site, s.h.SDKRunnerRegistrar())
			s.must(s.h.ConfigureRunnerController(true, s.h.RunnerRuntimeConfigured))
			p := s.active("pool", 14, revision)
			_, err = runners.NewStore(s.db).Change(t.Context(), "p", "pool", func(p *runners.Pool, _ int) error { p.Assigned = 1; return nil })
			s.must(err)

			// GitHub's side of one just-in-time runner, and a count of what the installation's hourly quota pays for.
			var mu sync.Mutex
			spent, mints, registered, public := 0, 0, "", false
			host.check = func() { mu.Lock(); public = open; mu.Unlock() }
			github := http.DefaultTransport
			http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				if r.URL.Host == "api.github.com" && strings.HasPrefix(r.URL.Path, "/orgs/") {
					spent++
				}
				status, body := 200, ""
				runner := fmt.Sprintf(`{"id":73,"name":%q,"runnerScaleSetId":42}`, registered)
				switch path := r.URL.Path; {
				case path == "/orgs/acme/actions/runner-groups/99" && public:
					body = `{"id":99,"name":"Default","inherited":false,"allows_public_repositories":true}`
				case path == "/orgs/acme/actions/runners/73":
					body = fmt.Sprintf(`{"id":73,"name":%q,"status":"online","busy":false}`, registered)
				case path == "/_apis/runtime/runnerscalesets/42":
					body = fmt.Sprintf(`{"id":42,"name":%q,"runnerGroupId":99,"runnerGroupName":"Default","labels":[{"name":%q}],"RunnerSetting":{"disableUpdate":true}}`, p.Name, p.Name)
				case path == "/_apis/runtime/runnerscalesets/42/generatejitconfig":
					var ask struct{ Name string }
					_ = json.NewDecoder(r.Body).Decode(&ask)
					mints++
					registered = ask.Name
					body = fmt.Sprintf(`{"runner":{"id":73,"name":%q,"runnerScaleSetId":42},"encodedJITConfig":"job"}`, registered)
				case path == "/_apis/distributedtask/pools/0/agents" && registered == "":
					body = `{"count":0,"value":[]}`
				case path == "/_apis/distributedtask/pools/0/agents":
					body = `{"count":1,"value":[` + runner + `]}`
				case path == "/_apis/distributedtask/pools/0/agents/73" && registered == "":
					status, body = 404, `{"typeName":"GitHub.DistributedTask.WebApi.AgentNotFoundException, GitHub.DistributedTask.WebApi","message":"gone"}`
				case path == "/_apis/distributedtask/pools/0/agents/73":
					body = runner
				default:
					return github.RoundTrip(r)
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}, nil
			})
			t.Cleanup(func() { http.DefaultTransport = github })

			pending := func() bool {
				work, err := runners.NewStore(s.db).RunnerWork(t.Context(), "", 5)
				if err != nil || len(work) != 1 {
					t.Fatal(work, err)
				}
				return work[0].Pending
			}
			if pending() {
				t.Fatal("a pool without a VM keeps the worker for VMs on their way")
			}
			v, err := s.h.ReserveRunner(t.Context(), "p", "pool")
			s.must(err)
			if !pending() {
				t.Fatal("a pool whose VM starts must wait for quiet pools")
			}
			served, last := false, error(nil)
			for range 20 {
				last = s.h.ReconcileRunnerVM(t.Context(), "p", "pool", v.ID)
				if ok, err := s.db.C("runner_vm").Get(t.Context(), v.ID, &v); err != nil || !ok {
					t.Fatal("no runner VM", err)
				}
				if v.State == runners.Gone || open && v.Runtime == runners.MintIntent {
					break
				}
				if v.State == runners.Idle { // the VM takes its one job, GitHub drops the runner and the guest powers off
					served = true
					mu.Lock()
					registered = ""
					mu.Unlock()
				}
				if v.State == runners.Idle || v.State == runners.Removing {
					host.Lock()
					host.status = "stopped"
					host.Unlock()
				}
			}
			t.Logf("%d requests of the hourly quota", spent)
			if open { // the pool's drain removes the VM
				if v.Runtime != runners.MintIntent || v.RunnerID != 0 || mints != 0 {
					t.Fatalf("a runner of a public group got %d registrations: %+v", mints, v)
				}
				return
			}
			if v.State != runners.Gone || !served || mints != 1 {
				t.Fatalf("served %t with %d registrations, last pass %v: %+v", served, mints, last, v)
			}
			if spent > 40 {
				t.Errorf("one VM spent %d requests of the installation's hourly quota", spent)
			}
		})
	}
}
