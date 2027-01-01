//go:build integration

package project

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
)

type speedFakeVM struct {
	tags    string
	running bool
	cards   []string // rates
	task    string   // the exit status of its change, "" = OK, "running" = it never ends
}

// speedFake is project p1 on one node, as far as its server inventory and a change of a card reach.
type speedFake struct {
	mu     sync.Mutex
	vms    map[int]*speedFakeVM
	writes []int // the VM of each change, in order
}

func (f *speedFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	power := func(vm *speedFakeVM) string {
		if vm.running {
			return "running"
		}
		return "stopped"
	}
	if rest, ok := strings.CutPrefix(path, "/nodes/n1/qemu/"); ok {
		idText, what, _ := strings.Cut(rest, "/")
		id, _ := strconv.Atoi(idText)
		vm := f.vms[id]
		switch r.Method + " " + what {
		case "GET config":
			cfg := map[string]any{"name": "vm-" + idText, "tags": vm.tags, "template": 0, "scsi0": "z:vm-" + idText + "-disk-0,size=8G",
				"smbios1": fmt.Sprintf("uuid=00000000-0000-4000-8000-%012d", id), "digest": fmt.Sprint(vm.tags, vm.cards)}
			for i, rate := range vm.cards {
				cfg[fmt.Sprint("net", i)] = speedFakeCard(id, i, rate)
			}
			reply(cfg)
		case "POST config":
			f.writes = append(f.writes, id)
			if vm.task == "" {
				for i := range vm.cards {
					if v := r.PostForm.Get(fmt.Sprint("net", i)); v != "" {
						_, vm.cards[i], _ = strings.Cut(v, ",rate=")
					}
				}
			}
			reply(fmt.Sprintf("UPID:n1:1:2:3:qmconfig:%d:t@pve:", id))
		case "GET status/current":
			reply(map[string]any{"status": power(vm), "qmpstatus": power(vm)})
		case "GET pending", "GET snapshot":
			reply([]any{})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
		return
	}
	if rest, ok := strings.CutPrefix(path, "/nodes/n1/tasks/"); ok {
		id, _ := strconv.Atoi(strings.Split(rest, ":")[6])
		switch end := f.vms[id].task; end {
		case "running":
			reply(map[string]any{"status": "running"})
		default:
			reply(map[string]any{"status": "stopped", "exitstatus": cmp.Or(end, "OK")})
		}
		return
	}
	rows, members := []any{}, []any{}
	for _, id := range slices.Sorted(maps.Keys(f.vms)) {
		vm := f.vms[id]
		rows = append(rows, map[string]any{"id": fmt.Sprint("qemu/", id), "type": "qemu", "vmid": id, "node": "n1", "pool": "pc-p1", "name": fmt.Sprint("vm-", id),
			"status": power(vm), "tags": vm.tags, "template": 0, "maxcpu": 1, "maxmem": 1 << 30, "maxdisk": 8 << 30})
		members = append(members, map[string]any{"id": fmt.Sprint("qemu/", id), "type": "qemu", "vmid": id, "node": "n1"})
	}
	switch path {
	case "/cluster/resources":
		reply(rows)
	case "/nodes":
		reply([]any{map[string]any{"node": "n1", "status": "online"}})
	case "/pools/pc-p1":
		reply(map[string]any{"poolid": "pc-p1", "members": members})
	case "/access/permissions":
		reply(map[string]any{r.Form.Get("path"): map[string]int{"VM.Audit": 1}})
	default:
		reply([]any{})
	}
}

func speedFakeCard(id, nic int, rate string) string {
	card := fmt.Sprintf("virtio=02:00:00:00:%02d:%02d,bridge=v1,firewall=1", nic, id%100)
	if rate != "" {
		card += ",rate=" + rate
	}
	return card
}

func (f *speedFake) took() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Sorted(slices.Values(f.writes))
	f.writes = nil
	return out
}

const mbps100, mbps50 = "11.920929", "5.960464"

func speedPass(t *testing.T, f *speedFake) (db *pgdoc.DB, ps *pve.Service, pass func(context.Context) error) {
	t.Helper()
	db, _ = serverJobDB(t.Context(), t, map[string]int{"p1": 5})
	setSpeedProject(t, db, StatusEnabled, []any{pgdoc.M{"serviceId": "svc"}})
	flavors := pveflavor.New(db)
	for _, fl := range []pveflavor.Flavor{{Slug: "s", NetworkMbps: new(100)}, {Slug: "free", NetworkMbps: new(0)}, {Slug: "plain"}} {
		fl.VCPUs, fl.RAMMb = 1, 512
		if err := flavors.Save(t.Context(), &fl); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "u@pve!t", Secret: "k"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	ps.NetworkSpeeds, ps.FirewallLock = NetworkSpeeds(db, flavors, "svc"), lock.New(db).HoldWork
	return db, ps, func(ctx context.Context) error {
		t.Helper()
		prov := ps.ServerSyncProvider("r", "p1", nil)
		if _, err := prov.List(t.Context()); err != nil {
			t.Fatal(err)
		}
		return ReconcileNetworkSpeeds(ctx, db, ps, prov, "svc", "p1")
	}
}

func setSpeedProject(t *testing.T, db *pgdoc.DB, status string, services any) {
	t.Helper()
	if _, err := db.C("project").SetByID(t.Context(), "p1", pgdoc.M{"status": status, "services": services}, nil); err != nil {
		t.Fatal(err)
	}
}

// The project is read again under the server's lock: the sync's copy is from before its inventory.
func TestNetworkSpeedPassReadsTheProjectAgain(t *testing.T) {
	f := &speedFake{vms: map[int]*speedFakeVM{101: {tags: "fl-s;proxcloud", running: true, cards: []string{""}}}}
	db, _, pass := speedPass(t, f)
	attached := []any{pgdoc.M{"serviceId": "svc"}}
	for _, tc := range []struct {
		name, status string
		services     any
		fails        bool
	}{
		{"suspended", StatusDisabled, attached, false},
		{"without the provider", StatusEnabled, []any{pgdoc.M{"serviceId": "other"}}, false},
		{"not readable", StatusEnabled, "broken", true},
	} {
		setSpeedProject(t, db, tc.status, tc.services)
		if err := pass(t.Context()); (err != nil) != tc.fails || f.took() != nil {
			t.Fatalf("%s: written, or %v", tc.name, err)
		}
	}
	setSpeedProject(t, db, StatusEnabled, attached)
	if err := pass(t.Context()); err != nil || !slices.Equal(f.took(), []int{101}) {
		t.Fatal("an enabled project was not written", err)
	}
	f.vms[101].cards[0] = ""
	if _, err := db.C("project").DeleteByID(t.Context(), "p1"); err != nil {
		t.Fatal(err)
	}
	if err := pass(t.Context()); err != nil || f.took() != nil {
		t.Fatal("a server of a deleted project was written", err)
	}
}

func TestNetworkSpeedPass(t *testing.T) {
	f := &speedFake{vms: map[int]*speedFakeVM{
		101: {tags: "fl-s;proxcloud", running: true, cards: []string{mbps100}},
		102: {tags: "fl-s;proxcloud", running: true, cards: []string{mbps50}},
		103: {tags: "fl-plain;proxcloud", cards: []string{"7"}},
		104: {tags: "fl-free;proxcloud", cards: []string{"7"}},
		105: {tags: "fl-s;proxcloud", cards: []string{""}}, // an action runs on it
		106: {tags: "fl-s;proxcloud", cards: []string{""}}, // being rebuilt
		107: {tags: "fl-s;pc-k8s-abc;proxcloud", running: true, cards: []string{""}},
		108: {tags: "fl-s;pc-k8s-abc;proxcloud", cards: []string{""}},
		109: {tags: "fl-s;pc-lb-abc;proxcloud", running: true, cards: []string{mbps100, mbps50}},
		110: {tags: "fl-s;proxcloud"},
	}}
	db, ps, pass := speedPass(t, f)
	ctx := t.Context()
	_, release, held, err := ps.HoldServer(ctx, 105, 0)
	if err != nil || !held {
		t.Fatal(held, err)
	}
	if err := db.C("pveServerRebuild").Upsert(ctx, "row", pgdoc.M{"serviceId": "svc", "projectId": "p1", "externalId": "106"}); err != nil {
		t.Fatal(err)
	}
	if err := pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.took(); !slices.Equal(got, []int{102, 104, 107, 109}) {
		t.Fatalf("wrote %v", got)
	}
	for id, want := range map[int][]string{102: {mbps100}, 103: {"7"}, 104: {""}, 107: {mbps100}, 109: {mbps100, mbps100}} {
		if got := f.vms[id].cards; !slices.Equal(got, want) {
			t.Errorf("server %d has %q, want %q", id, got, want)
		}
	}
	release()
	if _, err := db.C("pveServerRebuild").DeleteByID(ctx, "row"); err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]int{{105, 106}, nil} { // what was left out, then nothing
		if err := pass(ctx); err != nil {
			t.Fatal(err)
		}
		if got := f.took(); !slices.Equal(got, want) {
			t.Fatalf("wrote %v, want %v", got, want)
		}
	}
	ps.FirewallLock, f.vms[102].cards[0] = nil, ""
	if err := pass(ctx); err == nil || f.took() != nil {
		t.Fatal("written without the server's lock", err)
	}
	ps.NetworkSpeeds = nil
	if err := pass(ctx); err != nil || f.took() != nil {
		t.Fatal("written without a policy", err)
	}
}

func TestNetworkSpeedPassGoesOnAfterAServerThatHangsOrFails(t *testing.T) {
	old := serverSpeedTimeout
	serverSpeedTimeout = 500 * time.Millisecond
	t.Cleanup(func() { serverSpeedTimeout = old })
	all := []int{101, 102, 103, 104}
	f := &speedFake{vms: map[int]*speedFakeVM{}}
	for _, id := range all {
		f.vms[id] = &speedFakeVM{tags: "fl-s;proxcloud", running: true, cards: []string{""}}
	}
	f.vms[101].task, f.vms[103].task = "running", "no such bridge"
	_, ps, pass := speedPass(t, f)
	err := pass(t.Context())
	_, release, held, lerr := ps.HoldServer(t.Context(), 101, 0)
	if lerr != nil || !held {
		t.Fatal("the server that hung is still locked", lerr)
	}
	release()
	if got := f.took(); !slices.Equal(got, all) || err == nil || !strings.Contains(err.Error(), "server 101") || !strings.Contains(err.Error(), "no such bridge") {
		t.Fatalf("wrote %v: %v", got, err)
	}
	if f.vms[102].cards[0] != mbps100 || f.vms[104].cards[0] != mbps100 {
		t.Fatal("the other servers did not follow")
	}
	ended, end := context.WithCancel(t.Context())
	end()
	if err := pass(ended); err == nil || f.took() != nil {
		t.Fatal("went on after the end of the sync", err)
	}
	f.vms[101].task, f.vms[103].task = "", ""
	if err := pass(t.Context()); err != nil || !slices.Equal(f.took(), []int{101, 103}) {
		t.Fatal("a pass that was cut off did not go on", err)
	}
}
