//go:build integration

package project

import (
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestCustomerGatewayServerCreate(t *testing.T) {
	ctx := t.Context()
	const vnet, guestDNS = "xfw12345", "203.0.113.53"
	db, jobs, fake, h, url := newServerJobISO(t, 4)
	config := pgdoc.M{
		"config.media":    pgdoc.M{"storage": "media", "offered": true},
		"config.network":  pgdoc.M{"customerGateway": true, "publicNetworks": []any{pgdoc.M{"id": "vmbr1", "cidr": "198.51.100.0/24", "gateway": "198.51.100.1", "ranges": []string{"198.51.100.10-198.51.100.10"}}}},
		"config.guestDns": []string{guestDNS},
	}
	if _, err := db.C("externalService").SetByID(ctx, "svc", config, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("flavor").InsertOne(ctx, pgdoc.M{"_id": "s1", "slug": "s1", "name": "s1", "active": true, "vcpus": 1, "ramMb": 512, "diskGb": 10}); err != nil {
		t.Fatal(err)
	}
	for bridge, owner := range map[string]string{vnet: "p1", "v12345": "p1", "xfw67890": "other"} {
		_, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", Type: cloud.TypeNetwork, ProjectID: owner, ExternalID: bridge,
			Data: map[string]any{"network": map[string]any{"vnet": bridge}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	fake.set(func(f *buildFake) {
		f.reads["/api2/json/cluster/sdn/vnets"] = []pve.SDNVnet{{Vnet: vnet, Zone: "overlay", Alias: "st:p1:test"}}
		f.reads["/api2/json/cluster/sdn/zones"] = []map[string]any{{"zone": "overlay", "type": "evpn"}}
		f.reads["/api2/json/cluster/sdn/vnets/"+vnet+"/subnets"] = []pve.SDNSubnet{{CIDR: "192.0.2.0/24"}}
		f.reads["/api2/json/cluster/firewall/groups"] = []pve.FirewallGroup{{Group: "gexample", Comment: "st:p1:example"}}
		f.reads["/api2/json/nodes"] = []map[string]any{{"node": "pve1", "status": "online", "maxcpu": 16, "maxmem": 16 << 30}}
		f.reads["/api2/json/storage"] = append(f.reads["/api2/json/storage"].([]any), map[string]any{"storage": "local", "content": "images", "type": "lvmthin"})
		f.reads["/api2/json/cluster/resources?type=storage"] = []pve.ClusterResource{{Type: "storage", Node: "pve1", Storage: "local", Status: "available", MaxDisk: 1 << 40}}
		f.reads["/api2/json/cluster/status"] = []map[string]any{{"type": "node", "name": "pve1", "ip": "203.0.113.11"}}
		f.reads["/api2/json/nodes/pve1/network"] = []map[string]any{{"iface": "vmbr0", "address": "203.0.113.11"}, {"iface": "vmbr1"}}
	})
	db2, jobs2 := processDB(ctx, t, db)
	defer db2.Close(ctx)
	h2 := serverJobHandler(ctx, t, db2, jobs2, url)
	h2.SetPVEMedia(media.NewRepo(db2), "")
	ps, _ := h.pveFor(nil)
	for _, pair := range []struct {
		h  *Handler
		db *pgdoc.DB
	}{{h, db}, {h2, db2}} {
		pair.h.SetSDNLock(lock.New(pair.db))
		pair.h.SetPVEFlavors(pveflavor.New(pair.db))
		pair.h.pveFor = func(es *externalservice.ExternalService) (*pve.Service, error) {
			s, err := pve.NewService(pve.Config{APIURL: url, TokenID: "t", Secret: "s", GuestDNS: es.PVEGuestDNS()}, es.ID, "pc-")
			if err == nil {
				s.Media, s.MediaStore, s.MediaProfiles, s.MediaOpen = pair.h.mediaRepo, ps.MediaStore, ps.MediaProfiles, ps.MediaOpen
				s.FirewallLock = lock.New(pair.db).HoldWork
			}
			return s, err
		}
	}
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := h.svc.GetProjectByID(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{
		"name": "gateway", "flavorId": "s1", "gateway": true, "networkIds": []any{vnet},
		"source": map[string]any{"type": "media", "mediaId": serverJobDisc}, "hardware": map[string]any{"profile": "uefi"},
		"rootVolume": map[string]any{"sizeGiB": 10, "type": "fast"}, "securityGroupIds": []any{"gexample"},
	}
	wantFailure := func(err error, status int, text string) {
		t.Helper()
		var he *httpx.HTTPError
		if !errors.As(err, &he) || he.Status != status || !strings.Contains(he.Msg, text) {
			t.Fatalf("want %d %q: %v", status, text, err)
		}
	}
	for _, tc := range []struct {
		key, msg string
		value    any
	}{
		{"gateway", "true or false", "true"},
		{"gateway", "true or false", nil},
		{"source", "installed from an ISO", nil},
		{"networkIds", "this project's networks", []any{"v12345"}},
		{"networkIds", "this project's networks", []any{"xfw67890"}},
		{"egressPolicy", "cannot use egressPolicy deny", "deny"},
	} {
		in := maps.Clone(data)
		if tc.key == "source" {
			delete(in, tc.key)
			in["imageId"] = "debian"
		} else {
			in[tc.key] = tc.value
		}
		_, _, _, err := h.pvePlanServer(ctx, nil, proj, es, in, nil)
		wantFailure(err, http.StatusBadRequest, tc.msg)
	}
	off := *es
	off.Config = maps.Clone(es.Config)
	delete(off.Config, "network")
	_, _, _, err = h.pvePlanServer(ctx, nil, proj, &off, data, nil)
	wantFailure(err, http.StatusConflict, "not enabled")

	// Track firewall writes on the fake. Only rules need state for create's readback;
	// record the exact filter forms to verify the private/public card separation.
	writeSteps := map[int][]string{}
	rules := map[int][]pve.FirewallRule{}
	failAt := ""
	var noSets atomic.Bool // the cluster's IP sets cannot be read
	fake.set(func(f *buildFake) {
		f.reads["/api2/json/cluster/firewall/ipset"] = []pve.IPSet{}
		f.gate = func(r *http.Request) bool {
			if noSets.Load() && r.URL.Path == "/api2/json/cluster/firewall/ipset" {
				return false
			}
			m := fakeVMPath.FindStringSubmatch(r.URL.Path)
			if m == nil || r.Method == http.MethodGet {
				return true
			}
			id, _ := strconv.Atoi(m[1])
			allowed := true
			fake.set(func(f *buildFake) {
				step := ""
				switch m[2] {
				case "/firewall/rules":
					step = "rule"
					if r.Form.Get("type") == "group" {
						step = "group"
					}
					if step != failAt {
						rule := pve.FirewallRule{Type: r.Form.Get("type"), Action: r.Form.Get("action"), Source: r.Form.Get("source"), Dest: r.Form.Get("dest"),
							Iface: r.Form.Get("iface"), Comment: r.Form.Get("comment"), Enable: 1, Digest: "rules"}
						rules[id] = append([]pve.FirewallRule{rule}, rules[id]...)
						for i := range rules[id] {
							rules[id][i].Pos = i
						}
						f.reads[r.URL.Path] = rules[id]
					}
				case "/firewall/ipset":
					sets, _ := f.reads[r.URL.Path].([]pve.IPSet)
					f.reads[r.URL.Path] = append(sets, pve.IPSet{Name: r.Form.Get("name")})
				case "/firewall/ipset/ipfilter-net0", "/firewall/ipset/ipfilter-net1":
					if r.Method == http.MethodDelete {
						base, name, _ := strings.Cut(r.URL.Path, "/ipfilter-")
						sets, _ := f.reads[base].([]pve.IPSet)
						f.reads[base] = slices.DeleteFunc(sets, func(s pve.IPSet) bool { return s.Name == "ipfilter-"+name })
						delete(f.reads, r.URL.Path)
						break
					}
					step = strings.TrimPrefix(m[2], "/firewall/ipset/ipfilter-") + "=" + r.Form.Get("cidr")
					entries, _ := f.reads[r.URL.Path].([]pve.IPSet)
					f.reads[r.URL.Path] = append(entries, pve.IPSet{CIDR: strings.TrimSuffix(r.Form.Get("cidr"), "/32")})
				case "/firewall/options":
					step = "options"
				case "/status/start":
					step = "start"
				case "":
					if r.Method == http.MethodDelete {
						delete(rules, id)
						delete(f.reads, r.URL.Path+"/firewall/rules")
						delete(f.reads, r.URL.Path+"/firewall/ipset")
						delete(f.reads, r.URL.Path+"/firewall/ipset/ipfilter-net0")
					}
				}
				if step != "" {
					writeSteps[id] = append(writeSteps[id], step)
					allowed = step != failAt
				}
			})
			return allowed
		}
	})
	actor := &user.User{Sub: "tenant"}
	queue := func(handler *Handler) *cloud.CloudResource {
		t.Helper()
		row, err := handler.pveQueueServer(ctx, actor, proj, es, data)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	claim := func(store *durablejobs.Store) *durablejobs.Job {
		t.Helper()
		job, err := store.ClaimKinds(ctx, time.Minute, []string{durablejobs.ServerCreate})
		if err != nil || job == nil {
			t.Fatalf("claim: %v %v", job, err)
		}
		return job
	}
	leases := func() []PublicIP {
		t.Helper()
		held, err := h.publicIPs.InNetwork(ctx, es.ID, vnet)
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	for _, step := range []string{"rule", "group", "net0=0.0.0.0/1", "net0=128.0.0.0/1", "options"} {
		fake.set(func(*buildFake) { failAt = step; clear(writeSteps) })
		row := queue(h)
		if err := h.runServerJob(ctx, jobs, claim(jobs)); err != nil {
			t.Fatal(err)
		}
		if got, err := h.cloud.FindByID(ctx, row.ID); err != nil || got == nil || !serverCreateFailedRow(got) {
			t.Fatalf("failure at %s: row %v, err %v", step, got, err)
		}
		if !slices.Contains(writeSteps[500], step) || slices.Contains(writeSteps[500], "start") || len(fake.pool("pc-p1")) != 0 || len(leases()) != 0 {
			t.Fatalf("failure at %s: want this step attempted, no start, VM or address; writes %v", step, writeSteps)
		}
	}
	// The address of an undone build cannot go at once, and the database refuses the first note of it: the next create
	// that was let in before takes it back itself.
	if _, err := db.Pool.Exec(ctx, `CREATE SEQUENCE notes; CREATE FUNCTION once() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN IF nextval('notes') = 1 THEN RAISE EXCEPTION 'no'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER once BEFORE UPDATE ON "pvePublicIp" FOR EACH ROW EXECUTE FUNCTION once()`); err != nil {
		t.Fatal(err)
	}
	fake.set(func(*buildFake) { failAt = "options" })
	queue(h)
	next := queue(h)
	h.publicIPs.leave = h.leaveMemberSets
	noSets.Store(true)
	if err := h.runServerJob(ctx, jobs, claim(jobs)); err != nil {
		t.Fatal(err)
	}
	if held := leases(); len(held) != 1 || !held[0].VMGone {
		t.Fatalf("leases of an undone build: %+v", held)
	}
	noSets.Store(false)
	fake.set(func(*buildFake) { clear(writeSteps) })
	if err := h.runServerJob(ctx, jobs, claim(jobs)); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(writeSteps[500], "net0=0.0.0.0/1") || len(leases()) != 0 {
		got, _ := h.cloud.FindByID(ctx, next.ID)
		t.Fatalf("the next create did not get the address: row %v, writes %v, leases %v", got, writeSteps, leases())
	}
	fake.set(func(*buildFake) { failAt = ""; clear(writeSteps) })
	a, b := queue(h), queue(h2)
	j1, j2 := claim(jobs), claim(jobs2)
	ended := make(chan error, 2)
	go func() { ended <- h.runServerJob(ctx, jobs, j1) }()
	go func() { ended <- h2.runServerJob(ctx, jobs2, j2) }()
	for range 2 {
		if err := <-ended; err != nil {
			t.Fatal(err)
		}
	}
	var winner *cloud.CloudResource
	failed := 0
	for _, row := range []*cloud.CloudResource{a, b} {
		got, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || got == nil {
			t.Fatalf("row: %v %v", got, err)
		}
		server := got.Data["server"].(map[string]any)
		if server["status"] == "ACTIVE" && server["gateway"] == true {
			winner = got
		} else if fault, _ := server["fault"].(map[string]any); fault["message"] == gatewayTaken().Msg {
			failed++
		}
	}
	held := leases()
	if winner == nil || failed != 1 || len(held) != 1 || held[0].ServerID != winner.ExternalID || held[0].IP != "192.0.2.1" || held[0].IsPublic() {
		t.Fatalf("winner %v, gateway conflicts %d, leases %v", winner, failed, held)
	}
	id, _ := strconv.Atoi(winner.ExternalID)
	vm := fake.pool("pc-p1")[id]
	if want := []string{"rule", "rule", "rule", "group", "net0=0.0.0.0/1", "net0=128.0.0.0/1", "options", "options", "start"}; !slices.Equal(writeSteps[id], want) {
		t.Fatalf("writes at create: %v, want %v", writeSteps[id], want)
	}
	if vm.config["ipconfig0"] != "ip=192.0.2.1/24" || vm.config["nameserver"] != guestDNS || !pve.HasTag(vm.tags, pve.TagGateway) || rules[id][0].Iface != "net1" {
		t.Fatalf("VM config %v, tags %s, rules %v", vm.config, vm.tags, rules[id])
	}
	_, err = h.pveQueueServer(ctx, actor, proj, es, data)
	wantFailure(err, http.StatusConflict, gatewayTaken().Msg)
	if usage := pveUsageOf([]cloud.CloudResource{*winner}, es.ID); usage.Servers != 1 || usage.DiskGb != 11 {
		t.Fatalf("gateway usage: %+v", usage)
	}

	for _, action := range []string{"ATTACH_PUBLIC_NETWORK", "DETACH_PUBLIC_NETWORK"} {
		fake.set(func(*buildFake) { clear(writeSteps) })
		out := httptest.NewRecorder()
		h.pvePublicNetworkAction(out, httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx), actor, proj, es, winner, action, map[string]any{"networkId": "vmbr1"})
		if out.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", action, out.Code, out.Body)
		}
		vm := fake.pool("pc-p1")[id]
		if vm.config["ipconfig0"] != "ip=192.0.2.1/24" || slices.ContainsFunc(writeSteps[id], func(s string) bool {
			return strings.HasPrefix(s, "net0=") && s != "net0=0.0.0.0/1" && s != "net0=128.0.0.0/1"
		}) {
			t.Fatalf("%s changed private settings: %v, %v", action, vm.config, writeSteps[id])
		}
		allocated, err := h.publicIPs.ForServer(ctx, es.ID, winner.ExternalID)
		if err != nil {
			t.Fatal(err)
		}
		if action == "DETACH_PUBLIC_NETWORK" {
			if vm.config["net1"] != nil || len(allocated) != 1 {
				t.Fatalf("detach kept the public card or lease: %v, %v", vm.config, allocated)
			}
		} else if !slices.Contains(writeSteps[id], "net1=198.51.100.10/32") || len(allocated) != 2 ||
			!slices.ContainsFunc(allocated, func(ip PublicIP) bool { return ip.IsPublic() }) {
			t.Fatalf("attach did not pin and count one public IP: %v, %v", writeSteps[id], allocated)
		}
	}

	// Separate API processes see the same stopped server and submit both actions.
	base := "/api2/json/nodes/pve1/qemu/" + winner.ExternalID + "/firewall/ipset/"
	fake.set(func(f *buildFake) {
		f.vms[id].status = "stopped"
		f.reads[base+"ipfilter-net0"] = []pve.IPSet{{CIDR: "192.0.2.1"}}
		clear(writeSteps)
	})
	other, err := h2.cloud.FindByID(ctx, winner.ID)
	if err != nil || other == nil {
		t.Fatal(err)
	}
	actions := make(chan *httptest.ResponseRecorder, 2)
	act := func(handler *Handler, server *cloud.CloudResource, action string) {
		out := httptest.NewRecorder()
		handler.pveAction(out, httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx), actor, proj, es, server, action, map[string]any{"networkId": "vmbr1"})
		actions <- out
	}
	go act(h2, other, "START")
	go act(h, winner, "ATTACH_PUBLIC_NETWORK")
	for range 2 {
		if out := <-actions; out.Code != http.StatusOK {
			t.Errorf("concurrent start/attach: %d %s", out.Code, out.Body)
		}
	}
	fake.set(func(f *buildFake) {
		private, _ := f.reads[base+"ipfilter-net0"].([]pve.IPSet)
		public, _ := f.reads[base+"ipfilter-net1"].([]pve.IPSet)
		if f.vms[id].status != "running" || !slices.Contains(writeSteps[id], "start") || len(private) != 2 || private[0].CIDR != "0.0.0.0/1" ||
			private[1].CIDR != "128.0.0.0/1" || len(public) != 1 || public[0].CIDR != "198.51.100.10" {
			t.Errorf("concurrent start/attach: private %v public %v writes %v", private, public, writeSteps[id])
		}
	})

	// The number of the gateway went to another server: the row of the old one changes no group of it.
	fake.set(func(f *buildFake) {
		f.vms[id].config["smbios1"] = "uuid=00000000-0000-4000-8000-00000000dead"
		clear(writeSteps)
	})
	for _, action := range []string{"ADD_SECURITY_GROUP", "REMOVE_SECURITY_GROUP"} {
		out := httptest.NewRecorder()
		h.pveAction(out, httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx), actor, proj, es, winner, action, map[string]any{"securityGroup": "gexample"})
		if out.Code != http.StatusConflict || !strings.Contains(out.Body.String(), "identity changed") {
			t.Errorf("%s on a reused number: %d %s", action, out.Code, out.Body)
		}
	}
	fake.set(func(f *buildFake) {
		if len(writeSteps[id]) != 0 {
			t.Errorf("group writes on a reused number: %v", writeSteps[id])
		}
		f.vms[id].config["smbios1"] = "uuid=" + f.vms[id].uuid
		// Proxmox fills in the MACs on create and attach. Inventory checks both cards.
		f.vms[id].config["net0"] = "virtio=BC:24:11:00:00:01,bridge=" + vnet + ",firewall=1"
		f.vms[id].config["net1"] = "virtio=BC:24:11:00:00:02,bridge=vmbr1,firewall=1"
	})

	const pausedNet = "xfw24680"
	if _, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: es.ID, Type: cloud.TypeNetwork, ProjectID: proj.ID, ExternalID: pausedNet,
		Data: map[string]any{"network": map[string]any{"vnet": pausedNet}}}); err != nil {
		t.Fatal(err)
	}
	fake.set(func(f *buildFake) {
		f.reads["/api2/json/cluster/sdn/vnets/"+pausedNet+"/subnets"] = []pve.SDNSubnet{{CIDR: "192.0.2.128/25"}}
	})
	data["networkIds"] = []any{pausedNet}
	// The first process stopped after the destroy but before returning the gateway address.
	// The number is either free or already taken by the gateway on the first network.
	for _, vmid := range []int{699, id} {
		row := queue(h)
		name := pve.NewBuildName()
		if ok, err := h.serverBuilds.SetByID(ctx, row.ExternalID, pgdoc.M{"buildName": name, "vmid": vmid, "uuidBuild": name,
			"uuid": "00000000-0000-4000-8000-000000000699", "started": time.Now().UTC()}, nil); err != nil || !ok {
			t.Fatalf("record build: %v %v", ok, err)
		}
		pool := GatewayPool(pausedNet, "192.0.2.128/25")
		if _, err := h.publicIPs.Allocate(allocateFor(ctx, row.ID), es.ID, proj.ID, strconv.Itoa(vmid), privateNIC, *pool); err != nil {
			t.Fatal(err)
		}
		job := claim(jobs2)
		stale := *job
		stale.Epoch--
		if err := h.runServerJob(ctx, jobs, &stale); !errors.Is(err, durablejobs.ErrLeaseLost) {
			t.Fatalf("stale job: %v", err)
		}
		if left, err := h.publicIPs.ForRow(ctx, proj.ID, row.ID); err != nil || len(left) != 1 {
			t.Fatalf("stale job changed the address: %v %v", left, err)
		}
		job.Attempts = job.MaxAttempts
		if err := h2.runServerJob(ctx, jobs2, job); err != nil {
			t.Fatal(err)
		}
		if got, err := h.cloud.FindByID(ctx, row.ID); err != nil || got == nil || got.Data["createFailure"] != "media_build_unsettled" {
			t.Fatalf("unsettled build: %v %v", got, err)
		}
		if left, err := h.publicIPs.ForRow(ctx, proj.ID, row.ID); err != nil || len(left) != 0 || len(leases()) != 1 {
			t.Fatalf("after build %d: held %v, other gateway %v, err %v", vmid, left, leases(), err)
		}
	}

	// A new gateway can be ordered, but must still honor suspension before it can create a VM.
	row := queue(h)
	if _, err := db.C("project").SetByID(ctx, proj.ID, pgdoc.M{"status": StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.runServerJob(ctx, jobs, claim(jobs)); err != nil {
		t.Fatal(err)
	}
	if got, err := h.cloud.FindByID(ctx, row.ID); err != nil || got == nil || !serverCreateFailedRow(got) || len(fake.pool("pc-p1")) != 1 {
		t.Fatalf("suspended project create: %v %v", got, err)
	}
}
