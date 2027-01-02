//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// netPVE is syncWire with VMs whose NICs, addresses and ip filters are written and read as Proxmox keeps them. Network
// v1 of project p1 has fixed addresses.
type netPVE struct {
	*syncWire
	cfg  map[int]map[string]string
	sets map[int]map[string][]string
	// booting guests do not take a new network card: it waits in waiting, and everything else of the write lands.
	booting bool
	waiting map[string]string
	// onConfig, when set, is asked about each write of a config, without the lock held. True refuses the write.
	onConfig func(form url.Values) bool
	// noSets: the cluster's IP sets cannot be read.
	noSets            atomic.Bool
	sdn               *sdnSite
	beforeConfigWrite func(int, map[string]string)
	unreadable        int
}

func (f *netPVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	write := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	if f.sdn != nil && (strings.HasPrefix(path, "/cluster/sdn") || strings.HasPrefix(path, "/nodes/pve1/tasks/") || strings.HasPrefix(path, "/pools/") && r.Method == http.MethodDelete) {
		f.sdn.ServeHTTP(w, r)
		return
	}
	switch path {
	case "/cluster/nextid":
		text := r.URL.Query().Get("vmid")
		id, _ := strconv.Atoi(text)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.vms[id] == nil {
			write(text)
		} else {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": map[string]string{"vmid": "VM " + text + " already exists"}})
		}
		return
	case "/nodes":
		write([]any{map[string]any{"node": "n1", "status": "online", "maxcpu": 16, "maxmem": int64(48 << 30)}})
		return
	case "/cluster/firewall/ipset":
		if f.noSets.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	case "/cluster/firewall/options":
		write(map[string]any{"enable": 1})
		return
	case "/cluster/sdn/vnets":
		write([]pve.SDNVnet{{Vnet: "v1", Zone: "z1", Alias: pve.OwnershipAlias("p1", "net")}})
		return
	case "/cluster/sdn/zones":
		write([]pve.SDNZone{{Zone: "z1", Type: "simple"}})
		return
	case "/cluster/sdn/vnets/v1/subnets":
		write([]any{map[string]any{"cidr": "10.0.0.0/24", "gateway": "10.0.0.1"}})
		return
	}
	vmPath, ok := strings.CutPrefix(path, "/nodes/n1/qemu/")
	idText, rest, _ := strings.Cut(vmPath, "/")
	id, _ := strconv.Atoi(idText)
	f.mu.Lock()
	cfg := f.cfg[id]
	if !ok || cfg == nil {
		f.mu.Unlock()
		f.syncWire.ServeHTTP(w, r)
		return
	}
	defer f.mu.Unlock()
	_ = r.ParseForm()
	if f.onConfig != nil && rest == "config" && r.Method != http.MethodGet {
		ask := f.onConfig
		f.mu.Unlock()
		refused := ask(r.PostForm)
		f.mu.Lock()
		if refused {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	set, inSet := strings.CutPrefix(rest, "firewall/ipset")
	set = strings.TrimPrefix(set, "/")
	name, entry, _ := strings.Cut(set, "/")
	if r.Method != http.MethodGet {
		f.writes = append(f.writes, r.Method+" "+path)
	}
	switch {
	case rest == "" && r.Method == http.MethodDelete:
		delete(f.vms, id)
		delete(f.cfg, id)
		delete(f.sets, id)
		write(fmt.Sprintf("UPID:n1:00000001:00000002:00000003:qmdestroy:%d:t@pve:", id))
	case rest == "status/stop":
		f.vms[id].power = "stopped"
		write(fmt.Sprintf("UPID:n1:00000001:00000002:00000003:qmstop:%d:t@pve:", id))
	case rest == "status/current" && r.Method == http.MethodGet:
		vm := f.vms[id]
		status, qmp := vm.power, vm.power
		if status == "" || status == "paused" {
			status = "running"
		}
		if qmp == "" {
			qmp = status
		}
		write(map[string]any{"name": fmt.Sprintf("vm-%d", id), "tags": vm.tags, "lock": vm.lock,
			"status": status, "qmpstatus": qmp, "cpus": 2, "maxmem": int64(2 << 30), "maxdisk": int64(8 << 30)})
	case rest == "config" && r.Method == http.MethodGet:
		if f.unreadable == id {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		out := map[string]any{"name": fmt.Sprintf("vm-%d", id), "smbios1": fmt.Sprintf("uuid=11111111-1111-4111-8111-%012d", id), "tags": f.vms[id].tags,
			"template": 0, "scsi0": fmt.Sprintf("z:vm-%d-disk-0,size=8G", id)}
		if lock := f.vms[id].lock; lock != "" {
			out["lock"] = lock
		}
		for k, v := range cfg {
			out[k] = v
		}
		out["digest"] = fmt.Sprint(f.vms[id].tags, cfg)
		write(out)
	case rest == "pending":
		out := []any{}
		for k, v := range f.waiting {
			out = append(out, map[string]any{"key": k, "pending": v})
		}
		write(out)
	case rest == "config":
		if hook := f.beforeConfigWrite; hook != nil {
			f.beforeConfigWrite = nil
			hook(id, cfg)
		}
		if d := r.PostForm.Get("digest"); d != "" && d != fmt.Sprint(f.vms[id].tags, cfg) {
			write(fmt.Sprintf("UPID:n1:00000001:00000002:00000003:qmconfig:%d:stale@pve:", id))
			return
		}
		for _, k := range strings.Split(r.PostForm.Get("revert"), ",") {
			delete(f.waiting, k)
		}
		for _, k := range strings.Split(r.PostForm.Get("delete"), ",") {
			delete(cfg, k)
		}
		for k := range r.PostForm {
			if k == "revert" || k == "delete" || k == "digest" {
				continue
			}
			if k == "net1" && f.booting {
				f.waiting = map[string]string{k: r.PostForm.Get(k)}
				continue
			}
			cfg[k] = strings.Replace(r.PostForm.Get(k), "virtio,", fmt.Sprintf("virtio=BC:24:11:00:01:%02d,", id%100), 1) // Proxmox gives a NIC its address
		}
		write(fmt.Sprintf("UPID:n1:00000001:00000002:00000003:qmconfig:%d:t@pve:", id))
	case rest == "firewall/options" || rest == "firewall/rules" && r.Method != http.MethodGet:
		write(map[string]any{})
	case inSet && r.Method == http.MethodGet:
		out := []any{}
		if set == "" {
			for n := range f.sets[id] {
				out = append(out, map[string]any{"name": n, "comment": "proxcloud anti-spoof"})
			}
		}
		for _, c := range f.sets[id][name] {
			out = append(out, map[string]any{"cidr": c})
		}
		write(out)
	case inSet && r.Method == http.MethodPost && set == "":
		f.sets[id][r.PostForm.Get("name")] = nil
		write(nil)
	case inSet && r.Method == http.MethodPost:
		f.sets[id][name] = append(f.sets[id][name], strings.TrimSuffix(r.PostForm.Get("cidr"), "/32"))
		write(nil)
	case inSet && entry == "":
		delete(f.sets[id], name)
		write(nil)
	case inSet:
		f.sets[id][name] = slices.DeleteFunc(f.sets[id][name], func(c string) bool { return c == strings.TrimSuffix(entry, "/32") })
		write(nil)
	default:
		f.mu.Unlock()
		f.syncWire.ServeHTTP(w, r)
		f.mu.Lock()
	}
}

// add makes a VM. nics are config keys and values.
func (f *netPVE) add(id int, pool, tags string, nics ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vms[id] = &syncVM{pool: pool, tags: tags, power: "stopped"}
	f.cfg[id], f.sets[id] = map[string]string{}, map[string][]string{}
	for i := 0; i < len(nics); i += 2 {
		f.cfg[id][nics[i]] = nics[i+1]
	}
}

func (f *netPVE) config(id int, key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cfg[id][key]
}

// restoredSite is projects p1 and p2 of one owner on one provider, whose public network offers .5 to .20. VM 101 is a
// server of p1, VM 102 one of p2, and VM 900 is nobody's, with the public address .6.
type restoredSite struct {
	t   *testing.T
	f   *netPVE
	db  *pgdoc.DB
	ips *project.PublicIPRepo
	job *syncjob.Job
	ps  *pve.Service
	h   *project.Handler
	do  func(method, projectID, path, body string) (int, string)
}

const pubPrefix = "198.51.100."

func newRestoredSite(t *testing.T) *restoredSite {
	t.Helper()
	db := freshPG(t)
	f := &netPVE{syncWire: &syncWire{t: t, vms: map[int]*syncVM{}}, cfg: map[int]map[string]string{}, sets: map[int]map[string][]string{}}
	f.add(101, "pc-p1", "proxcloud", "net0", "virtio=BC:24:11:00:00:01,bridge=v1,firewall=1", "ipconfig0", "ip=10.0.0.30/24,gw=10.0.0.1")
	f.add(102, "pc-p2", "proxcloud", "net0", "virtio=BC:24:11:00:00:02,bridge=v2,firewall=1", "ipconfig0", "ip=dhcp")
	f.add(900, "", "", "net0", "virtio=BC:24:11:00:00:09,bridge=vmbr1", "ipconfig0", "ip="+pubPrefix+"6/24,gw="+pubPrefix+"1")
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "portal@pve!sync", Secret: "key"}, "s", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	ps.ApplyGuardOff = true
	const sub = "owner-sub"
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "s", "name": "fixture", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{
		"provider": "proxmox", "apiUrl": srv.URL, "region": "r", "poolPrefix": "pc-", "network": pgdoc.M{"cidrPool": "10.0.0.0/16",
			"publicNetworks": []any{pgdoc.M{"id": "vmbr1", "cidr": pubPrefix + "0/24", "gateway": pubPrefix + "1", "ranges": []any{pubPrefix + "5-" + pubPrefix + "20"}}}}}})
	mustInsert(t, db, "users", pgdoc.M{"sub": sub, "email": "o@example.org"})
	mustInsert(t, db, "organization", pgdoc.M{"_id": "o1", "name": "o"})
	mustInsert(t, db, "organization_members", pgdoc.M{"organizationId": "o1", "sub": sub, "roles": []string{"OWNER"}})
	for _, id := range []string{"p1", "p2"} {
		mustInsert(t, db, "project", pgdoc.M{"_id": id, "name": id, "status": project.StatusEnabled, "organizationId": "o1",
			"memberships": []pgdoc.M{{"sub": sub, "role": project.RoleOwner}},
			"services":    []any{pgdoc.M{"serviceId": "s", "provider": "proxmox", "region": "r", "pool": "pc-" + id}}})
	}
	orgs, bills, users, rows, locks := org.NewRepo(db), billing.NewRepo(db), user.NewRepo(db), cloud.NewRepo(db), lock.New(db)
	services, audits := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k")), audit.NewService(audit.NewRepo(db), slog.Default())
	h := project.NewHandler(project.NewService(project.NewRepo(db), orgs, bills, users, nil), project.NewPolicy(org.NewPolicy(orgs)),
		org.NewService(orgs, bills, nil), users, audits, bills, rows, services, nil, nil, "r")
	pveFor := func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
	ips := project.NewPublicIPRepo(db)
	h.SetProxmox(pveFor)
	flavors := pveflavor.New(db)
	h.SetPVEFlavors(flavors)
	ps.NetworkSpeeds = project.NetworkSpeeds(db, flavors, "s")
	ps.FirewallLock = locks.HoldWork
	h.SetSDNLock(locks)
	h.SetPublicIPs(ips)
	router := chi.NewRouter()
	h.Routes(router)
	s := &restoredSite{t: t, f: f, db: db, ips: ips, ps: ps, h: h,
		job: syncjob.New(project.NewRepo(db), services, rows, nil).WithProxmoxFactory(pveFor).WithSDNLock(locks).WithAudit(audits).
			WithPublicIPs(ips.ForProject, ips.ReleaseNIC).WithPublicIPInventory(ips),
		do: func(method, projectID, path, body string) (int, string) {
			req := httptest.NewRequest(method, "/project/"+projectID+path, strings.NewReader(body))
			req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sub}))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			return w.Code, strings.TrimSpace(w.Body.String())
		}}
	s.sync()
	return s
}

func (s *restoredSite) sync() {
	s.t.Helper()
	if _, err := s.job.Run(context.Background()); err != nil {
		s.t.Fatal(err)
	}
}

// attach gives a server a public address through the API, and answers what Proxmox has then.
func (s *restoredSite) attach(projectID string, vmid int) string {
	s.t.Helper()
	row, err := cloud.NewRepo(s.db).FindByServiceIDAndExternalID(context.Background(), "s", strconv.Itoa(vmid))
	if err != nil || row == nil {
		s.t.Fatalf("no row of server %d: %v", vmid, err)
	}
	if code, body := s.do(http.MethodPost, projectID, "/cloud/"+row.ID+"/action", `{"action":"ATTACH_PUBLIC_NETWORK","data":{"networkId":"vmbr1"}}`); code != http.StatusOK {
		s.t.Fatalf("attach %d: %d %s", vmid, code, body)
	}
	ip, _, _ := strings.Cut(strings.TrimPrefix(s.f.config(vmid, "ipconfig1"), "ip="), "/")
	return ip
}

// restore puts the database back to before the server was made and got its addresses.
func (s *restoredSite) restore(vmid string) {
	s.t.Helper()
	for coll, filter := range map[string]pgdoc.M{"pvePublicIp": {"serverId": vmid}, "cloudResource": {"projectId": "p1"}} {
		if _, err := s.db.C(coll).DeleteMany(context.Background(), filter); err != nil {
			s.t.Fatal(err)
		}
	}
}

// table is who holds each address: "network/address" to "project/server/NIC".
func (s *restoredSite) table() map[string]string {
	s.t.Helper()
	out := map[string]string{}
	for _, network := range []string{"vmbr1", "v1"} {
		rows, err := s.ips.InNetwork(context.Background(), "s", network)
		if err != nil {
			s.t.Fatal(err)
		}
		for _, a := range rows {
			out[network+"/"+a.IP] = a.ProjectID + "/" + a.ServerID + "/" + a.NIC
		}
	}
	return out
}

func (s *restoredSite) want(want map[string]string) {
	s.t.Helper()
	if got := s.table(); fmt.Sprint(got) != fmt.Sprint(want) {
		s.t.Fatalf("the table of addresses:\n got %v\nwant %v", got, want)
	}
}

func (s *restoredSite) conflicts() int64 {
	s.t.Helper()
	time.Sleep(200 * time.Millisecond) // the audit trail is written behind the sync
	n, err := s.db.C("auditEvent").Count(context.Background(), pgdoc.M{"action": "ADDRESS_CONFLICT"})
	if err != nil {
		s.t.Fatal(err)
	}
	return int64(n)
}

// The portal's database went back to a backup from before server 101 got its public address. The next customer got the
// same address, and both servers had it.
func TestRestoredDatabaseGivesNoAddressTwice(t *testing.T) {
	for _, synced := range []bool{true, false} {
		t.Run(fmt.Sprintf("synced %v", synced), func(t *testing.T) {
			s := newRestoredSite(t)
			first := s.attach("p1", 101)
			if first != pubPrefix+"5" {
				t.Fatalf("the first address is %q", first)
			}
			s.restore("101")
			want := map[string]string{"vmbr1/" + pubPrefix + "7": "p2/102/net1"}
			if synced {
				s.sync()
				want["vmbr1/"+first], want["v1/10.0.0.30"] = "p1/101/net1", "p1/101/net0"
			}
			// .6 is on a VM the portal does not know.
			if second := s.attach("p2", 102); second != pubPrefix+"7" {
				t.Fatalf("the other project got %q", second)
			}
			s.want(want)
			if n := s.conflicts(); n != 0 {
				t.Fatalf("%d conflicts told", n)
			}
			s.sync()
			want["vmbr1/"+first], want["v1/10.0.0.30"] = "p1/101/net1", "p1/101/net0"
			s.want(want)
			if rows, err := cloud.NewRepo(s.db).FindByServiceProjectAndType(t.Context(), "s", "p1", cloud.TypeFloatingIP); err != nil || len(rows) != 1 {
				t.Fatalf("the address is not in the project's list: %v %v", rows, err)
			}
		})
	}
}

// An address on a server that the table gives to another one is told once and stays as it is on both.
func TestAddressHeldByAnotherServerIsReported(t *testing.T) {
	s := newRestoredSite(t)
	first := s.attach("p1", 101)
	if _, err := s.db.C("pvePublicIp").SetByID(t.Context(), "s/vmbr1/"+first, pgdoc.M{"projectId": "p2", "serverId": "102"}, nil); err != nil {
		t.Fatal(err)
	}
	s.f.add(102, "pc-p2", "proxcloud", "net0", "virtio=BC:24:11:00:00:02,bridge=v2,firewall=1", "ipconfig0", "ip=dhcp",
		"net1", "virtio=BC:24:11:00:01:02,bridge=vmbr1,firewall=1", "ipconfig1", "ip="+first+"/24,gw="+pubPrefix+"1")
	before, writes := s.table(), len(s.f.writes)
	s.sync()
	s.sync()
	s.want(before)
	for _, w := range s.f.writes[writes:] {
		if strings.Contains(w, "/qemu/") {
			t.Errorf("the sync wrote to a server: %s", w)
		}
	}
	if n := s.conflicts(); n != 1 {
		t.Fatalf("%d conflicts told in two syncs, want one", n)
	}
	// Repaired, and told again when it comes back.
	s.f.add(102, "pc-p2", "proxcloud", "net0", "virtio=BC:24:11:00:00:02,bridge=v2,firewall=1", "ipconfig0", "ip=dhcp")
	if _, err := s.db.C("pvePublicIp").DeleteByID(t.Context(), "s/vmbr1/"+first); err != nil {
		t.Fatal(err)
	}
	s.sync()
	if got := s.table()["vmbr1/"+first]; got != "p1/101/net1" {
		t.Fatalf("after the repair %s is held by %q", first, got)
	}
	if _, err := s.db.C("pvePublicIp").SetByID(t.Context(), "s/vmbr1/"+first, pgdoc.M{"projectId": "p2", "serverId": "102"}, nil); err != nil {
		t.Fatal(err)
	}
	s.sync()
	if n := s.conflicts(); n != 2 {
		t.Fatalf("%d conflicts told, want two", n)
	}
}

// The address that moves between the VMs of a load balancer pair is in their ip filters alone, and belongs to the
// balancer. A row from before the restore that names another address of a NIC goes; a young one is of an attach under way.
func TestSyncClaimsWhatProxmoxShows(t *testing.T) {
	s := newRestoredSite(t)
	for i, ip := range []string{"10.0.0.31", "10.0.0.32"} {
		s.f.add(301+i, "pc-p1", "proxcloud;pc-lb-abc", "net0", fmt.Sprintf("virtio=BC:24:11:00:03:0%d,bridge=v1,firewall=1", i), "ipconfig0", "ip="+ip+"/24,gw=10.0.0.1",
			"net1", fmt.Sprintf("virtio=BC:24:11:01:03:0%d,bridge=vmbr1,firewall=1", i))
		s.f.sets[301+i]["ipfilter-net1"] = []string{pubPrefix + "9"}
	}
	// A worker of a Kubernetes cluster: its address is one of the cluster's.
	s.f.add(401, "pc-p1", "proxcloud;pc-k8s-pc-c-1", "net0", "virtio=BC:24:11:00:04:01,bridge=v1,firewall=1", "ipconfig0", "ip=10.0.0.200/24,gw=10.0.0.1")
	// Outside what the public network offers.
	s.f.add(103, "pc-p1", "proxcloud", "net0", "virtio=BC:24:11:00:01:03,bridge=v1,firewall=1", "ipconfig0", "ip=10.0.0.33/24,gw=10.0.0.1",
		"net1", "virtio=BC:24:11:01:01:03,bridge=vmbr1", "ipconfig1", "ip="+pubPrefix+"77/24")
	first := s.attach("p1", 101)
	s.restore("101")
	now := time.Now().UTC()
	for ip, age := range map[string]time.Duration{"11": 2 * time.Hour, "12": time.Minute} {
		mustInsert(t, s.db, "pvePublicIp", pgdoc.M{"_id": "s/vmbr1/" + pubPrefix + ip, "serviceId": "s", "networkId": "vmbr1", "ip": pubPrefix + ip, "prefix": 24,
			"projectId": "p1", "serverId": "101", "nic": "net1", "createdAt": now.Add(-age)})
	}
	s.sync()
	s.want(map[string]string{"vmbr1/" + first: "p1/101/net1", "vmbr1/" + pubPrefix + "9": "p1/lb:abc/net1", "vmbr1/" + pubPrefix + "12": "p1/101/net1",
		"v1/10.0.0.30": "p1/101/net0", "v1/10.0.0.31": "p1/301/net0", "v1/10.0.0.32": "p1/302/net0", "v1/10.0.0.33": "p1/103/net0"})
	if rows, err := s.ips.ForServer(t.Context(), "s", "lb:abc"); err != nil || len(rows) != 1 || rows[0].Prefix != 24 {
		t.Fatalf("the balancer's address: %+v %v", rows, err)
	}

	// The address left the server while it was being claimed: the row goes again.
	gone := project.PublicIP{ServiceID: "s", NetworkID: "vmbr1", IP: pubPrefix + "15", Prefix: 24, ProjectID: "p1", ServerID: "101", NIC: "net1"}
	claimed, holder, err := s.ips.Claim(t.Context(), gone, func(context.Context) (bool, error) { return false, nil })
	if got := s.table(); claimed || holder != nil || err != nil || got["vmbr1/"+gone.IP] != "" || got["vmbr1/"+first] == "" {
		t.Fatalf("claimed %v, holder %v, err %v, table %v", claimed, holder, err, got)
	}
}

// The claimed address of a pair is billed, and no balancer is there to delete it with. The customer deletes the pair's
// servers and then the address.
func TestClaimedBalancerAddressCanBeGivenBack(t *testing.T) {
	s := newRestoredSite(t)
	pair := []int{301, 302}
	for _, id := range pair {
		s.f.add(id, "pc-p1", "proxcloud;pc-lb-abc", "net0", fmt.Sprintf("virtio=BC:24:11:00:03:%02d,bridge=v1,firewall=1", id-300), "ipconfig0", fmt.Sprintf("ip=10.0.0.%d/24,gw=10.0.0.1", id-270),
			"net1", fmt.Sprintf("virtio=BC:24:11:01:03:%02d,bridge=vmbr1,firewall=1", id-300))
		s.f.sets[id]["ipfilter-net1"] = []string{pubPrefix + "8", pubPrefix + "9"}
	}
	s.sync()
	rows := func() map[string]string { // address to row id
		t.Helper()
		list, err := cloud.NewRepo(s.db).FindByServiceProjectAndType(t.Context(), "s", "p1", cloud.TypeFloatingIP)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, r := range list {
			fip, _ := r.Data["floatingIp"].(map[string]any)
			ip, _ := fip["floating_ip_address"].(string)
			out[ip] = r.ID
		}
		return out
	}
	row := rows()[pubPrefix+"9"]
	if row == "" || len(rows()) != 2 {
		t.Fatalf("the claimed addresses are not listed: %v", rows())
	}
	refused := func(when, servers string) {
		t.Helper()
		if code, body := s.do(http.MethodDelete, "p1", "/cloud/"+row, ""); code != http.StatusConflict || !strings.Contains(body, "Delete them first: "+servers) {
			t.Fatalf("%s: %d %s", when, code, body)
		}
		if s.table()["vmbr1/"+pubPrefix+"9"] != "p1/lb:abc/net1" || len(rows()) != 2 {
			t.Fatalf("%s: a refused delete changed something: %v %v", when, s.table(), rows())
		}
	}
	endServer := func(id int) { // what a server delete leaves
		t.Helper()
		if _, err := s.db.C("cloudResource").DeleteMany(t.Context(), pgdoc.M{"projectId": "p1", "externalId": strconv.Itoa(id)}); err != nil {
			t.Fatal(err)
		}
	}
	refused("both servers run", "301, 302")
	endServer(301)
	refused("a VM without a row", "301, 302")
	s.f.mu.Lock()
	delete(s.f.vms, 301)
	delete(s.f.cfg, 301)
	delete(s.f.vms, 302)
	delete(s.f.cfg, 302)
	s.f.mu.Unlock()
	refused("a row whose VM is not listed", "302")
	endServer(302)
	if code, body := s.do(http.MethodDelete, "p2", "/cloud/"+row, ""); code != http.StatusNotFound {
		t.Fatalf("another project: %d %s", code, body)
	}
	if code, body := s.do(http.MethodDelete, "p1", "/cloud/"+row, ""); code >= 300 {
		t.Fatalf("delete the address: %d %s", code, body)
	}
	for _, when := range []string{"after the delete", "after a sync"} {
		if table, left := s.table(), rows(); table["vmbr1/"+pubPrefix+"9"] != "" || table["vmbr1/"+pubPrefix+"8"] != "p1/lb:abc/net1" || len(left) != 1 || left[pubPrefix+"8"] == "" {
			t.Fatalf("%s: %v %v", when, table, left)
		}
		s.sync()
	}
}

// An address that waits for its old reverse name is on a server all the same. That is no conflict of two servers, and the server has the
// address in the table once the name is gone.
func TestSyncLeavesAHeldAddress(t *testing.T) {
	s := newRestoredSite(t)
	ip := s.attach("p1", 101)
	s.restore("101")
	now := time.Now().UTC()
	hold := project.PublicIP{ServiceID: "s", NetworkID: "vmbr1", IP: ip, Prefix: 24, ServerID: "dns", NIC: project.HoldNIC, CreatedAt: &now}
	if err := s.db.C("pvePublicIp").Upsert(t.Context(), "s/vmbr1/"+ip, hold); err != nil {
		t.Fatal(err)
	}
	s.sync()
	want := map[string]string{"vmbr1/" + ip: "/dns/dns-hold", "v1/10.0.0.30": "p1/101/net0"}
	s.want(want)
	if n := s.conflicts(); n != 0 {
		t.Errorf("%d conflicts told", n)
	}
	if err := s.ips.Lift(t.Context(), reversedns.Address{ServiceID: "s", NetworkID: "vmbr1", IP: ip}); err != nil {
		t.Fatal(err)
	}
	s.sync()
	want["vmbr1/"+ip] = "p1/101/net1"
	s.want(want)
}

// A cluster made after the backup keeps the addresses it got at its create, also those that no worker has yet.
func TestSyncClaimsTheAddressesOfACluster(t *testing.T) {
	r := newQuotaRig(t, pgdoc.M{"servers": 9})
	ctx, ips := t.Context(), project.NewPublicIPRepo(r.db)
	create := func(name string) {
		t.Helper()
		if code, body := r.create(t, name, 1); code != http.StatusOK {
			t.Fatalf("create: %d %s", code, body)
		}
	}
	held := func() (out []string) {
		t.Helper()
		rows, err := ips.InNetwork(ctx, "pve", "v1")
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range rows {
			out = append(out, fmt.Sprint(a.IP, "/", a.Prefix, " ", a.ProjectID, " ", a.ServerID, " ", a.NIC))
		}
		slices.Sort(out)
		return out
	}
	create("one")
	before := held()
	if len(before) == 0 {
		t.Fatal("the create reserved nothing")
	}
	if _, err := r.db.C("pvePublicIp").DeleteMany(ctx, pgdoc.M{}); err != nil {
		t.Fatal(err)
	}
	services := externalservice.NewService(externalservice.NewRepo(r.db), textcrypt.New("test-key"))
	job := syncjob.New(project.NewRepo(r.db), services, cloud.NewRepo(r.db), nil).WithPublicIPInventory(ips).
		WithKamajiFactory(func(es *externalservice.ExternalService) (*kamaji.Service, error) {
			return kamaji.NewWithAPI(&scheduledAccessKube{quotaKube: r.kube}, es.KamajiConfig(), es.ID), nil
		})
	if _, _, err := job.RunWithResult(ctx, "k8s"); err != nil {
		t.Fatal(err)
	}
	if got := held(); !slices.Equal(got, before) {
		t.Fatalf("after the sync:\n got %v\nwant %v", got, before)
	}
	create("two")
	if got := held(); len(got) != 2*len(before) {
		t.Fatalf("%d addresses of two clusters, want %d", len(got), 2*len(before))
	}
}

// A server that still boots does not take a public network card. The attach answers 409 and leaves the server as it was:
// no card, its default route on the private network, and no public address held. Once it has booted the same request works.
func TestRefusedPublicAttachHoldsNoAddress(t *testing.T) {
	s := newRestoredSite(t)
	row, err := cloud.NewRepo(s.db).FindByServiceIDAndExternalID(t.Context(), "s", "101")
	if err != nil || row == nil {
		t.Fatal(row, err)
	}
	before, route := s.table(), s.f.config(101, "ipconfig0")
	s.f.mu.Lock()
	s.f.booting = true
	s.f.mu.Unlock()
	code, body := s.do(http.MethodPost, "p1", "/cloud/"+row.ID+"/action", `{"action":"ATTACH_PUBLIC_NETWORK","data":{"networkId":"vmbr1"}}`)
	if code != http.StatusConflict || !strings.Contains(body, "did not take the change") {
		t.Fatalf("attach while it boots: %d %s", code, body)
	}
	s.want(before)
	if got := s.f.config(101, "ipconfig0"); got != route || s.f.config(101, "net1") != "" || s.f.config(101, "ipconfig1") != "" {
		t.Fatalf("the server lost its route: %q, was %q, %v", got, route, s.f.cfg[101])
	}
	s.f.mu.Lock()
	s.f.booting = false
	s.f.mu.Unlock()
	if ip := s.attach("p1", 101); !strings.HasPrefix(ip, pubPrefix) {
		t.Fatalf("attach after the boot: %q", ip)
	}
}

// Deleting a floating IP is the detach of its server and holds the server as that does: an attach that comes while
// Proxmox refuses a write waits, and then gets a card with an address that is its own. The row of an address that was
// given back in the meantime takes nothing from the server.
func TestFloatingIPDeleteHoldsItsServer(t *testing.T) {
	ctx := t.Context()
	s := newRestoredSite(t)
	jobs := durablejobs.New(s.db)
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.h.SetServerJobs(ctx, jobs, s.db); err != nil {
		t.Fatal(err)
	}
	s.attach("p1", 101)
	s.sync()
	rows := cloud.NewRepo(s.db)
	server, err := rows.FindByServiceIDAndExternalID(ctx, "s", "101")
	if err != nil || server == nil {
		t.Fatal(server, err)
	}
	fips, err := rows.FindByServiceProjectAndType(ctx, "s", "p1", cloud.TypeFloatingIP)
	if err != nil || len(fips) != 1 {
		t.Fatal(fips, err)
	}
	action := func(body string) (int, string) {
		return s.do(http.MethodPost, "p1", "/cloud/"+server.ID+"/action", body)
	}
	type answer struct {
		code int
		body string
	}
	attached := make(chan answer, 1)
	refused := false
	s.f.mu.Lock()
	s.f.onConfig = func(form url.Values) bool {
		if form.Get("delete") != "ipconfig1" || refused {
			return false
		}
		refused = true
		// A stop does not wait for another action on the server, so its answer tells whether one holds it.
		if code, body := action(`{"action":"STOP"}`); code != http.StatusConflict || !strings.Contains(body, "Another action on this server is in progress") {
			t.Errorf("the server is not held while its floating IP is deleted: %d %s", code, body)
		}
		go func() {
			code, body := action(`{"action":"ATTACH_PUBLIC_NETWORK","data":{"networkId":"vmbr1"}}`)
			attached <- answer{code, body}
		}()
		return true
	}
	s.f.mu.Unlock()
	if code, body := s.do(http.MethodDelete, "p1", "/cloud/"+fips[0].ID, ""); code != http.StatusAccepted || !refused {
		t.Fatalf("delete of the floating IP: %d %s", code, body)
	}
	if got := <-attached; got.code != http.StatusOK {
		t.Fatalf("the attach that waited: %d %s", got.code, got.body)
	}
	holds := func(when string) {
		t.Helper()
		ip, _, _ := strings.Cut(strings.TrimPrefix(s.f.config(101, "ipconfig1"), "ip="), "/")
		if s.f.config(101, "net1") == "" || s.table()["vmbr1/"+ip] != "p1/101/net1" {
			t.Fatalf("%s the server has card %q with address %q, and the table is %v", when, s.f.config(101, "net1"), ip, s.table())
		}
	}
	holds("after both")

	old := project.FloatingIPRow(project.PublicIP{ServiceID: "s", ProjectID: "p1", NetworkID: "vmbr1", IP: pubPrefix + "5", ServerID: "101", NIC: "net1", CreatedAt: &time.Time{}}, "r")
	stale, err := rows.Insert(ctx, &old)
	if err != nil {
		t.Fatal(err)
	}
	if code, body := s.do(http.MethodDelete, "p1", "/cloud/"+stale.ID, ""); code != http.StatusAccepted {
		t.Fatalf("delete of the row of an address given back: %d %s", code, body)
	}
	holds("after the delete of an old row")

	// Given back and allocated again within one second, the address has a row of the same id. Only the time tells them apart.
	held, err := s.ips.ForServer(ctx, "s", "101")
	if err != nil {
		t.Fatal(err)
	}
	now := held[slices.IndexFunc(held, project.PublicIP.IsPublic)]
	second := now.CreatedAt.Truncate(time.Second)
	again := func(row, allocation time.Time) string {
		t.Helper()
		if _, err := s.db.C("pvePublicIp").SetByID(ctx, now.ID, pgdoc.M{"createdAt": allocation}, nil); err != nil {
			t.Fatal(err)
		}
		now.CreatedAt = &row
		cr := project.FloatingIPRow(now, "r")
		now.CreatedAt = &allocation
		cr.ExternalID = project.FloatingIPRow(now, "r").ExternalID
		saved, err := rows.Insert(ctx, &cr)
		if err != nil {
			t.Fatal(err)
		}
		return saved.ID
	}
	if code, body := s.do(http.MethodDelete, "p1", "/cloud/"+again(second.Add(time.Millisecond), second.Add(2*time.Millisecond)), ""); code != http.StatusAccepted {
		t.Fatalf("delete of a row from the same second: %d %s", code, body)
	}
	holds("after the delete of a row from the same second")
	// The row of an older version has the time of the sample that first saw the address, and is the address's own.
	if code, body := s.do(http.MethodDelete, "p1", "/cloud/"+again(second.Add(time.Minute), second), ""); code != http.StatusAccepted || s.f.config(101, "net1") != "" {
		t.Fatalf("delete of a row with the time of its first sample: %d %s, card %q", code, body, s.f.config(101, "net1"))
	}
}

// The config of a server can name the public address of an old snapshot, which the filter of its card does not allow. The
// sync does not give the server that address, and above all does not take away the one it has.
func TestSyncLeavesTheAddressOfASnapshot(t *testing.T) {
	s := newRestoredSite(t)
	own := s.attach("p1", 101)
	if _, err := s.db.C("pvePublicIp").SetByID(t.Context(), "s/vmbr1/"+own, pgdoc.M{"createdAt": time.Now().UTC().Add(-2 * time.Hour)}, nil); err != nil {
		t.Fatal(err)
	}
	s.f.mu.Lock()
	s.f.cfg[101]["ipconfig1"] = "ip=" + pubPrefix + "9/24,gw=" + pubPrefix + "1"
	s.f.mu.Unlock()
	before := s.table()
	s.sync()
	s.want(before)
	// The same after a detach, which leaves the filter empty.
	if _, err := s.db.C("pvePublicIp").DeleteByID(t.Context(), "s/vmbr1/"+own); err != nil {
		t.Fatal(err)
	}
	s.f.mu.Lock()
	s.f.sets[101]["ipfilter-net1"] = nil
	s.f.mu.Unlock()
	delete(before, "vmbr1/"+own)
	s.sync()
	s.want(before)
}

// A backup restored after a failed restore can name a public address that another customer has by now. The server loses the
// card before it starts, its default route goes back to the private network, and the allocations stay as they are.
func TestRestoredServerLosesAnAddressOfAnotherServer(t *testing.T) {
	s := newRestoredSite(t)
	ctx := t.Context()
	first := s.attach("p1", 101)
	vm, err := s.ps.ResolveVM(ctx, "p1", "101")
	if err != nil || vm == nil {
		t.Fatal(vm, err)
	}
	s.f.mu.Lock()
	writes := len(s.f.writes)
	s.f.mu.Unlock()
	if err := s.h.RestoreServerAddress(ctx, s.ps, vm); err != nil || s.f.config(101, "net1") == "" || len(s.f.writes) != writes {
		t.Fatalf("a server with its own address was changed: %v, %v", err, s.f.writes[writes:])
	}
	if _, err := s.db.C("pvePublicIp").SetByID(ctx, "s/vmbr1/"+first, pgdoc.M{"projectId": "p2", "serverId": "102"}, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	held := pubPrefix + "11" // what the server got since the backup
	mustInsert(t, s.db, "pvePublicIp", pgdoc.M{"_id": "s/vmbr1/" + held, "serviceId": "s", "networkId": "vmbr1", "ip": held, "prefix": 24,
		"projectId": "p1", "serverId": "101", "nic": "net1", "createdAt": now})
	before := s.table()
	if err := s.h.RestoreServerAddress(ctx, s.ps, vm); err != nil {
		t.Fatal(err)
	}
	s.want(before)
	s.f.mu.Lock()
	cfg, filter := fmt.Sprint(s.f.cfg[101]), s.f.sets[101]["ipfilter-net1"]
	s.f.mu.Unlock()
	if strings.Contains(cfg, pubPrefix) || s.f.config(101, "net1") != "" || len(filter) != 0 || s.f.config(101, "ipconfig0") != "ip=10.0.0.30/24,gw=10.0.0.1" {
		t.Fatalf("after the check: %s, filter %v", cfg, filter)
	}
	if got := s.attach("p1", 101); got != held {
		t.Fatalf("the next attach gave %q, want the address it has, %s", got, held)
	}
}

// A restore that is not settled left the address and the filter of the backup on the server. The sync neither allocates that
// address nor takes away the one the server has: the next settlement would take it for the server's own.
func TestSyncLeavesTheAddressOfAnUnsettledRestore(t *testing.T) {
	s := newRestoredSite(t)
	own := s.attach("p1", 101)
	if _, err := s.db.C("pvePublicIp").SetByID(t.Context(), "s/vmbr1/"+own, pgdoc.M{"createdAt": time.Now().UTC().Add(-2 * time.Hour)}, nil); err != nil {
		t.Fatal(err)
	}
	s.f.mu.Lock()
	s.f.cfg[101]["ipconfig1"] = "ip=" + pubPrefix + "9/24,gw=" + pubPrefix + "1"
	s.f.sets[101]["ipfilter-net1"] = []string{pubPrefix + "9"}
	s.f.mu.Unlock()
	s.unsettled(101)
	answer := errors.New("no answer")
	s.job.WithRestoredAddresses(func(ctx context.Context, ps *pve.Service, vm *pve.ClusterResource) error {
		if answer != nil {
			return answer
		}
		return s.h.RestoreServerAddress(ctx, ps, vm)
	})
	before := s.table()
	s.sync()
	s.want(before)
	answer = nil
	s.sync()
	s.want(before)
	if s.f.config(101, "net1") != "" || s.f.config(101, "ipconfig1") != "" {
		t.Fatalf("the server kept the address of the backup: %q", s.f.config(101, "ipconfig1"))
	}
}

// unsettled puts the record of a restore that is done, but not checked, on a server.
func (s *restoredSite) unsettled(vmid int) *cloud.CloudResource {
	s.t.Helper()
	row, err := cloud.NewRepo(s.db).FindByServiceIDAndExternalID(s.t.Context(), "s", strconv.Itoa(vmid))
	if err != nil || row == nil {
		s.t.Fatal(row, err)
	}
	if _, err := s.db.C("cloudResource").SetByID(s.t.Context(), row.ID, pgdoc.M{"volumeRestore": cloud.VolumeRestore{Since: time.Now().UTC(), End: cloud.RestoreDone}}, nil); err != nil {
		s.t.Fatal(err)
	}
	return row
}

// The check of a restored server stops between its writes. The next one finishes what is left, without the card.
func TestRestoredServerCheckIsResumed(t *testing.T) {
	s := newRestoredSite(t)
	ctx := t.Context()
	own := s.attach("p1", 101)
	if _, err := s.db.C("pvePublicIp").SetByID(ctx, "s/vmbr1/"+own, pgdoc.M{"projectId": "p2", "serverId": "102"}, nil); err != nil {
		t.Fatal(err)
	}
	vm, err := s.ps.ResolveVM(ctx, "p1", "101")
	if err != nil || vm == nil {
		t.Fatal(vm, err)
	}
	before := s.table()
	s.f.mu.Lock()
	s.f.onConfig = func(form url.Values) bool { return form.Get("delete") == "ipconfig1" }
	s.f.mu.Unlock()
	if err := s.h.RestoreServerAddress(ctx, s.ps, vm); err == nil || s.f.config(101, "net1") != "" || s.f.config(101, "ipconfig1") == "" {
		t.Fatalf("%v, card %q, address %q", err, s.f.config(101, "net1"), s.f.config(101, "ipconfig1"))
	}
	s.f.mu.Lock()
	s.f.onConfig, s.f.cfg[101]["ipconfig0"] = nil, "ip=10.0.0.30/24"
	s.f.mu.Unlock()
	if err := s.h.RestoreServerAddress(ctx, s.ps, vm); err != nil || s.f.config(101, "ipconfig1") != "" || s.f.config(101, "ipconfig0") != "ip=10.0.0.30/24,gw=10.0.0.1" {
		t.Fatalf("%v, addresses %q and %q", err, s.f.config(101, "ipconfig0"), s.f.config(101, "ipconfig1"))
	}
	s.want(before)
	// A card that an operator put on a bridge of their own is not the platform's.
	s.f.mu.Lock()
	s.f.cfg[101]["net1"], s.f.cfg[101]["ipconfig1"] = "virtio=BC:24:11:00:00:77,bridge=vmbr7", "ip=192.0.2.7/24"
	s.f.mu.Unlock()
	if err := s.h.RestoreServerAddress(ctx, s.ps, vm); err != nil || s.f.config(101, "net1") == "" {
		t.Fatalf("the operator's card: %v, %q", err, s.f.config(101, "net1"))
	}
}

// The private address of a restored server can be another server's since the portal's database was recovered. The server stays
// off then, and can be deleted. An address that nobody has is allocated to it.
func TestRestoredServerWithAPrivateAddressOfAnotherServer(t *testing.T) {
	s := newRestoredSite(t)
	ctx := t.Context()
	const id = "s/v1/10.0.0.30"
	check := func(vmid string, want error) {
		t.Helper()
		vm, err := s.ps.ResolveVM(ctx, map[string]string{"101": "p1", "102": "p2"}[vmid], vmid)
		if err != nil || vm == nil {
			t.Fatal(vm, err)
		}
		if err := s.h.RestoreServerAddress(ctx, s.ps, vm); !errors.Is(err, want) {
			t.Fatalf("server %s: %v, want %v", vmid, err, want)
		}
	}
	own := s.table()
	if _, err := s.db.C("pvePublicIp").DeleteByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	check("101", nil)
	s.want(own)
	check("102", nil) // its network has DHCP
	s.want(own)
	if _, err := s.db.C("pvePublicIp").SetByID(ctx, id, pgdoc.M{"serverId": "103"}, nil); err != nil {
		t.Fatal(err)
	}
	check("101", pve.ErrAddressTaken)
	row := s.unsettled(101)
	s.job.WithRestoredAddresses(s.h.RestoreServerAddress)
	s.sync()
	if code, body := s.do(http.MethodPost, "p1", "/cloud/"+row.ID+"/action", `{"action":"START"}`); code != http.StatusConflict || !strings.Contains(body, "not settled") {
		t.Fatalf("start: %d %s", code, body)
	}
	if code, body := s.do(http.MethodDelete, "p1", "/cloud/"+row.ID, ""); code >= 300 || s.f.config(101, "net0") != "" {
		t.Fatalf("delete: %d %s", code, body)
	}
	if got := s.table()["v1/10.0.0.30"]; got != "p1/103/net0" {
		t.Fatalf("the other server's address is %q", got)
	}
}

// A rollback was interrupted after it had put the network back, and the customer detached or attached the public network
// before the sync started the server. The sync does not write the network of before over that.
func TestInterruptedRollbackLeavesALaterDetach(t *testing.T) {
	s := newRestoredSite(t)
	ctx := t.Context()
	repo := cloud.NewRepo(s.db)
	row, err := repo.FindByServiceIDAndExternalID(ctx, "s", "101")
	if err != nil || row == nil {
		t.Fatal(row, err)
	}
	without := s.f.config(101, "ipconfig0")
	s.attach("p1", 101)
	saved := func() *cloud.StartAgain {
		t.Helper()
		rec := &cloud.StartAgain{VMUUID: "11111111-1111-4111-8111-000000000101",
			Cards:         map[string]string{"net1": s.f.config(101, "net1"), "ipconfig1": s.f.config(101, "ipconfig1"), "ipconfig0": s.f.config(101, "ipconfig0")},
			SnapshotCards: map[string]string{"net1": "", "ipconfig1": "", "ipconfig0": without}}
		if err := repo.SetStartAgain(ctx, row, rec); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	left := func(when string) {
		t.Helper()
		rec, err := repo.StartAgainOf(ctx, row)
		if err != nil || rec == nil || rec.VMUUID == "" || len(rec.Cards)+len(rec.SnapshotCards) != 0 {
			t.Fatalf("%s: record %+v, %v", when, rec, err)
		}
	}
	saved()
	if code, body := s.do(http.MethodPost, "p1", "/cloud/"+row.ID+"/action", `{"action":"DETACH_PUBLIC_NETWORK"}`); code != http.StatusOK {
		t.Fatalf("detach: %d %s", code, body)
	}
	left("after the detach")
	jobs := durablejobs.New(s.db)
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.h.SetServerJobs(ctx, jobs, s.db); err != nil {
		t.Fatal(err)
	}
	s.job.WithStoppedServers(s.h.StartStoppedServers)
	s.sync()
	if s.f.config(101, "net1") != "" || s.f.config(101, "ipconfig1") != "" {
		t.Fatalf("the sync gave the server its card back: %q", s.f.config(101, "ipconfig1"))
	}
	saved()
	s.attach("p1", 101)
	left("after the attach")
}

// A rollback was interrupted before it had put the network back. The customer starts or stops the server before the sync
// comes: the server never runs with the snapshot's address, and one that was stopped stays off.
func TestInterruptedRollbackThenAPowerAction(t *testing.T) {
	for _, tc := range []struct {
		name    string
		actions []string
		sync    bool
		runs    bool
	}{
		{"start", []string{"START"}, false, true},
		{"stop, then start", []string{"STOP", "START"}, false, true},
		{"stop, then the sync", []string{"STOP"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRestoredSite(t)
			ctx := t.Context()
			repo := cloud.NewRepo(s.db)
			row, err := repo.FindByServiceIDAndExternalID(ctx, "s", "101")
			if err != nil || row == nil {
				t.Fatal(row, err)
			}
			jobs := durablejobs.New(s.db)
			if err := jobs.Ensure(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.h.SetServerJobs(ctx, jobs, s.db); err != nil {
				t.Fatal(err)
			}
			s.job.WithStoppedServers(s.h.StartStoppedServers)
			s.attach("p1", 101)
			now := map[string]string{"net1": s.f.config(101, "net1"), "ipconfig1": s.f.config(101, "ipconfig1")}
			old := map[string]string{"net1": "virtio=BC:24:11:00:00:77,bridge=vmbr1,firewall=1", "ipconfig1": "ip=" + pubPrefix + "19/24,gw=" + pubPrefix + "1"}
			if err := repo.SetStartAgain(ctx, row, &cloud.StartAgain{VMUUID: "11111111-1111-4111-8111-000000000101", Cards: now, SnapshotCards: old}); err != nil {
				t.Fatal(err)
			}
			s.f.mu.Lock()
			s.f.vms[101].power = "stopped"
			for k, v := range old {
				s.f.cfg[101][k] = v
			}
			s.f.mu.Unlock()
			power := func() string {
				s.f.mu.Lock()
				defer s.f.mu.Unlock()
				return s.f.vms[101].power
			}
			act := func(action string) (int, string) {
				return s.do(http.MethodPost, "p1", "/cloud/"+row.ID+"/action", `{"action":"`+action+`"}`)
			}
			if tc.name == "start" { // Proxmox refuses the write: no start with the old address, and the record stays
				s.f.onConfig = func(url.Values) bool { return true }
				if code, body := act("START"); code != http.StatusConflict || !strings.Contains(body, "could not be set back yet") || power() != "stopped" {
					t.Fatalf("start with a refused write: %d %s, power %q", code, body, power())
				}
				s.f.onConfig = nil
			}
			for _, action := range tc.actions {
				if code, body := act(action); code != http.StatusOK {
					t.Fatalf("%s: %d %s", action, code, body)
				}
			}
			if tc.sync {
				s.sync()
			}
			if got := power(); (got == "") != tc.runs {
				t.Fatalf("power %q, want the server to run: %v", got, tc.runs)
			}
			for k, v := range now {
				if got := s.f.config(101, k); got != v {
					t.Errorf("%s is %q, want %q", k, got, v)
				}
			}
			if rec, err := repo.StartAgainOf(ctx, row); err != nil || rec != nil {
				t.Errorf("the record stays: %+v, %v", rec, err)
			}
		})
	}
}
