//go:build integration

package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// lockedFront refuses each kind of write to the cluster behind it for the VM's lock, the first n times.
type lockedFront struct {
	next http.Handler
	n    int
	only string // this kind alone ("" = all)
	mu   sync.Mutex
	hits map[string]int
}

func (f *lockedFront) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	kind := ""
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		_ = r.ParseForm()
		kind = r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		for _, k := range []string{"cores", "smbios1", "ide2", "name"} {
			if kind == "config" && r.PostForm.Has(k) {
				kind += " " + k
			}
		}
	}
	f.mu.Lock()
	busy := (kind == "clone" || kind == "resize" || kind == "start" || strings.HasPrefix(kind, "config ")) && (f.only == "" || f.only == kind) && f.hits[kind] < f.n
	if busy {
		f.hits[kind]++
	}
	f.mu.Unlock()
	if !busy {
		f.next.ServeHTTP(w, r)
		return
	}
	conn, _, err := w.(http.Hijacker).Hijack() // Proxmox puts the text on the status line
	if err != nil {
		panic(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "HTTP/1.1 500 can't lock file '/var/lock/qemu-server/lock-500.conf' - got timeout\r\nContent-Length: 13\r\nConnection: close\r\n\r\n{\"data\":null}")
}

// A create that was accepted ends in its server when the VM is busy once at each of its steps: one VM, one seed, one row,
// and nothing held.
func TestServerCreateJobWaitsForABusyVM(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 1})
	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
	front := &lockedFront{next: fake, n: 1, hits: map[string]int{}}
	srv := httptest.NewServer(front)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	h.SetSeeds(NewSeedRepo(db, textcrypt.New("k")))
	h.apiBaseURL = "https://portal.example.test"
	runner := &ServerJobRunner{Jobs: jobs, Handler: h, Workers: 1, Poll: 50 * time.Millisecond, Lease: 5 * time.Second, Log: slog.Default()}
	row, reservation := queueServerJob(ctx, t, h, "p1", "web-1", func(p *pveServerPlan) {
		p.Seed = &pveSeedInput{Name: "web-1", UserData: h.seeds.enc.Encrypt("#cloud-config")}
		p.Req.Spec.DiskGb = 20
	})
	if did, err := runner.RunOnce(ctx); !did || err != nil {
		t.Fatalf("run: %v %v", did, err)
	}
	for _, kind := range []string{"clone", "config cores", "resize", "config smbios1", "config name", "start"} {
		if front.hits[kind] != 1 {
			t.Errorf("%s was not refused: %v", kind, front.hits)
		}
	}
	got, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || got == nil || got.ExternalID != "500" || got.Data["server"].(map[string]any)["status"] != "ACTIVE" {
		t.Fatalf("row %+v, %v; want the server ACTIVE", got, err)
	}
	vms := fake.pool("pc-p1")
	if clones, deletes := fake.counts(); clones != 1 || deletes != 0 || len(vms) != 1 || vms[500].name != "web-1" || vms[500].status != "running" {
		t.Fatalf("%d clones, %d destroys, %+v; want one server", clones, deletes, vms)
	}
	for table, want := range map[string]int64{"cloudResource": 2 /* the server and its disk */, "pveServerSeed": 1, "pveServerBuild": 0} {
		if n, err := db.C(table).Count(ctx, pgdoc.M{}); err != nil || int64(n) != want {
			t.Errorf("%d rows in %s (%v), want %d", n, table, err, want)
		}
	}
	if n, _ := db.C("pveQuotaReservation").Count(ctx, pgdoc.M{"_id": reservation}); n != 0 {
		t.Error("the reservation was not released")
	}
	if evs := createEvents(ctx, t, db, "500", 1); len(evs) != 1 || evs[0] != "SUCCESS " {
		t.Errorf("create events: %q, want one SUCCESS", evs)
	}
}

// The 202 came long before the start failed, so the row has to say it: the server is off, with the reason, until the next
// power action.
func TestServerCreateJobShowsThatTheServerDidNotStart(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 1})
	refused := true
	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
	fake.gate = func(r *http.Request) bool { return !refused || !strings.HasSuffix(r.URL.Path, "/status/start") }
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	runner := &ServerJobRunner{Jobs: jobs, Handler: h, Workers: 1, Poll: 50 * time.Millisecond, Lease: 5 * time.Second, Log: slog.Default()}
	row, _ := queueServerJob(ctx, t, h, "p1", "web-1")
	if did, err := runner.RunOnce(ctx); !did || err != nil {
		t.Fatalf("run: %v %v", did, err)
	}
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := h.pveFor(es)
	look := func(when, status string, told bool) *cloud.CloudResource {
		t.Helper()
		got, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || got == nil {
			t.Fatal(got, err)
		}
		server := got.Data["server"].(map[string]any)
		fault, _ := server["fault"].(map[string]any)
		if text, _ := fault["message"].(string); server["status"] != status || strings.Contains(text, "created but could not be started") != told {
			t.Fatalf("%s: %v", when, server)
		}
		return got
	}
	cur := look("after the job", "SHUTOFF", true)
	h.pveRefreshServerRow(ctx, ps, &Project{ID: "p1"}, cur)
	cur = look("after a refresh", "SHUTOFF", true)
	refused = false
	if err := h.pvePower(ctx, ps, &user.User{Sub: "alice"}, &Project{ID: "p1"}, es, cur, "START"); err != nil {
		t.Fatal(err)
	}
	look("after its start", "ACTIVE", false)
}

// Busy until the create's time ends: the answer says what the customer can do, and the VM, its address and its seed are gone.
func TestServerCreateBusyUntilItsTimeEndsLeavesNothing(t *testing.T) {
	db, jobs := serverJobDB(t.Context(), t, map[string]int{"p1": 2})
	pool := externalservice.PVEPublicNetwork{ID: "vnet1", CIDR: "10.9.0.0/24", Gateway: "10.9.0.1", Ranges: []string{"10.9.0.10-10.9.0.20"}}
	for _, kind := range []string{"clone", "config cores", "config smbios1", "config name"} {
		t.Run(kind, func(t *testing.T) {
			fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
			srv := httptest.NewServer(&lockedFront{next: fake, n: 1 << 30, only: kind, hits: map[string]int{}})
			defer srv.Close()
			h := serverJobHandler(t.Context(), t, db, jobs, srv.URL)
			h.SetSeeds(NewSeedRepo(db, textcrypt.New("k")))
			h.apiBaseURL = "https://portal.example.test"
			es, err := h.esSvc.Get(t.Context(), "svc")
			if err != nil {
				t.Fatal(err)
			}
			ps, _ := h.pveFor(es)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err = h.pveRunPlan(ctx, ps, es, &Project{ID: "p1"}, &pveServerPlan{By: "alice", Pool: &pool, Seed: &pveSeedInput{Name: "web-1", UserData: "#cloud-config"},
				Req: pve.CreateServerReq{ProjectID: "p1", Region: "r1", Name: "web-1", TemplateVMID: 9000, TemplateNode: "pve1", TargetNode: "pve1",
					ImageSlug: "debian", Spec: pve.ServerSpec{Slug: "s1", VCPUs: 1, RAMMb: 512, DiskGb: 10}}}, nil)
			var he *httpx.HTTPError
			if !errors.As(err, &he) || he.Status != http.StatusConflict || he.Msg != pve.ErrStayedBusy.Msg {
				t.Fatalf("err = %v, want %q", err, pve.ErrStayedBusy.Msg)
			}
			if vms := fake.pool("pc-p1"); len(vms) != 0 {
				t.Errorf("VMs left: %+v", vms)
			}
			if ips, err := h.publicIPs.ForServer(t.Context(), "svc", "500"); err != nil || len(ips) != 0 {
				t.Errorf("addresses left: %+v, %v", ips, err)
			}
			if n, err := db.C("pveServerSeed").Count(t.Context(), pgdoc.M{}); err != nil || n != 0 {
				t.Errorf("%d seeds left, %v", n, err)
			}
		})
	}
}

// busySeedSite is a seedSite behind a lockedFront, whose node also does not answer the first look at the VM after the first
// upload when unseen is set.
func busySeedSite(t *testing.T, db *pgdoc.DB, n int, unseen bool) (*Handler, *pve.Service, *seedSite, *lockedFront) {
	t.Helper()
	site := &seedSite{cfg: pve.VMConfig{"smbios1": "uuid=" + busySeedUUID, "digest": "d", "net0": "virtio=BC:24:11:00:00:01,bridge=v1", "ipconfig0": "ip=10.0.0.5/24,gw=10.0.0.1"}}
	front := &lockedFront{next: site, n: n, hits: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		site.mu.Lock()
		gone := unseen && site.uploads > 0 && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/qemu/101/config")
		if gone {
			unseen = false
		}
		site.mu.Unlock()
		if gone {
			w.WriteHeader(595)
			return
		}
		front.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"pveServerSeed", "pveSeedArtifact", "pveSeedOperation"} {
		if err := db.C(table).Ensure(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Pool.Exec(t.Context(), `DELETE FROM "`+table+`"`); err != nil {
			t.Fatal(err)
		}
	}
	return &Handler{seeds: NewSeedRepo(db, textcrypt.New("k"))}, ps, site, front
}

const busySeedUUID = "11111111-1111-4111-8111-111111111111"

var busySeedService = &externalservice.ExternalService{ID: "svc", Config: pgdoc.M{"metadata": map[string]any{"isoStorage": "iso"}}}

// A busy VM gets the one seed, and the one CD, that were made for it: a copy of the user-data for each try would stay on the
// storage for a day or longer.
func TestServerSeedWaitsForABusyVM(t *testing.T) {
	ctx := t.Context()
	db, _ := serverJobDB(ctx, t, map[string]int{"p1": 1})
	for _, static := range []bool{true, false} {
		t.Run(fmt.Sprintf("cd=%t", static), func(t *testing.T) {
			h, ps, site, front := busySeedSite(t, db, 2, static)
			h.apiBaseURL = "https://portal.example.test"
			write := h.pveSeedStep(ps, busySeedService, &Project{ID: "p1"}, pveSeedInput{Name: "web", UserData: "#cloud-config"}, static, func() {})
			if err := write(ctx, "pve1", 101, busySeedUUID); err != nil {
				t.Fatal(err)
			}
			seed, err := h.seeds.ForServer(ctx, "svc", "p1", "101")
			if err != nil || seed == nil {
				t.Fatalf("seed %+v, %v", seed, err)
			}
			if n, err := db.C("pveServerSeed").Count(ctx, pgdoc.M{}); err != nil || n != 1 {
				t.Fatalf("%d seeds, %v; want one", n, err)
			}
			if !static {
				if front.hits["config smbios1"] != 2 || !strings.Contains(site.cfg.Str("smbios1"), "serial=") || site.uploads != 0 {
					t.Fatalf("after %v: %v, %d uploads; want the seed URL on the VM", front.hits, site.cfg, site.uploads)
				}
				return
			}
			if front.hits["config ide2"] != 2 || site.uploads != 1 || !strings.HasPrefix(site.cfg.Str("ide2"), seed.ISO+",") {
				t.Fatalf("after %v: CD %q, seed %+v, %d uploads; want the one that was uploaded", front.hits, site.cfg.Str("ide2"), seed, site.uploads)
			}
			cds, err := h.seeds.artifacts.ForSeed(ctx, "svc", seed.ID)
			if err != nil || len(cds) != 1 || cds[0].State != "attached" || cds[0].MutationPending {
				t.Fatalf("CDs %+v, %v; want one, attached", cds, err)
			}
		})
	}
}

// A process died in a seed write and left its claim. Another server's create does not wait for the end of that claim: it
// would hold a worker that the creates of all locations share.
func TestServerSeedDoesNotWaitForADeadClaim(t *testing.T) {
	db, _ := serverJobDB(t.Context(), t, map[string]int{"p1": 1})
	h, ps, site, _ := busySeedSite(t, db, 0, false)
	if _, err := db.C("pveSeedOperation").InsertOne(t.Context(), pgdoc.M{"_id": "svc", "serviceId": "svc", "claim": "dead", "owner": "", "startedAt": time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err := h.pveSeedStep(ps, busySeedService, &Project{ID: "p1"}, pveSeedInput{Name: "web", UserData: "#cloud-config"}, true, func() {})(ctx, "pve1", 101, busySeedUUID)
	if !errors.Is(err, pve.ErrSeedOperationPending) || ctx.Err() != nil || site.uploads != 0 {
		t.Fatalf("%v, the build's time is over: %v, %d uploads; want the claim's error at once", err, ctx.Err(), site.uploads)
	}
}

// The seed of a rebuild waits from run to run, with the CD of the first one.
func TestRebuildSeedCDWaitsForABusyVM(t *testing.T) {
	ctx := t.Context()
	db, _ := serverJobDB(ctx, t, map[string]int{"p1": 1})
	h, ps, site, front := busySeedSite(t, db, 0, false)
	old := &ServerSeed{ServiceID: "svc", ProjectID: "p1", ServerID: "101", Node: "pve1", Mode: seedModeISO, InstanceID: "iid-old", Hostname: "web", UserData: "#cloud-config"}
	if err := h.pveWriteSeed(ctx, ps, busySeedService, old, ""); err != nil {
		t.Fatal(err)
	}
	front.n = 2
	b := &serverRebuild{JobID: "job-1", ProjectID: "p1", ExternalID: "101", SeedInstance: "iid-new", OldSeedInstance: "iid-old", OldSeedVolume: old.ISO, State: pve.RebuildState{UUID: busySeedUUID}}
	for run := range 3 {
		if err := h.reseedRebuild(ctx, ps, busySeedService, b, "pve1", 101, false); run < 2 && !errors.Is(err, pve.ErrRebuildUnsettled) || run == 2 && err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}
	seed, err := h.seeds.ForServer(ctx, "svc", "p1", "101")
	if err != nil || seed == nil || seed.InstanceID != "iid-new" || !strings.HasPrefix(site.cfg.Str("ide2"), seed.ISO+",") || site.uploads != 2 {
		t.Fatalf("seed %+v, %v, CD %q, %d uploads; want one CD for each instance", seed, err, site.cfg.Str("ide2"), site.uploads)
	}
}

// Each appliance of a pair gets its public card as the single one does.
func TestLoadBalancerPairPublicCardWaitsForABusyVM(t *testing.T) {
	ctx := t.Context()
	db, _ := serverJobDB(ctx, t, map[string]int{"p1": 1})
	h := &Handler{publicIPs: NewPublicIPRepo(db)}
	pool := externalservice.PVEPublicNetwork{ID: "vnet1", CIDR: "10.9.0.0/24", Gateway: "10.9.0.1", Ranges: []string{"10.9.0.10-10.9.0.20"}}
	if _, err := h.publicIPs.Allocate(ctx, "svc", "p1", "500", "net0", pool); err != nil {
		t.Fatal(err)
	}
	testCard(t, func(ps *pve.Service) error {
		return h.lbPlugPairPublic(ctx, ps, &externalservice.ExternalService{ID: "svc"}, &Project{ID: "p1"}, &externalservice.PVEPublicNetwork{ID: "pub"},
			&loadBalancer{VIPs: []string{"192.0.2.7"}}, &lbAppliance{}, "pve1", 500, "ours")
	})
}
