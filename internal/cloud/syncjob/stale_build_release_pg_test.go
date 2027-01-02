//go:build integration

package syncjob

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func sweepPG(t *testing.T) *pgdoc.DB {
	t.Helper()
	ctx := context.Background()
	p, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("sweep"), tcpostgres.WithUsername("sweep"), tcpostgres.WithPassword("sweep"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(p) })
	dsn, err := p.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(context.Background()) })
	return db
}

// staleBuildPVE is a cluster with one unfinished create, vm 500 in project p1's pool, older than any create can be.
// destroyed runs once, when the poll of the destroy's task answers that it finished.
func staleBuildPVE(t *testing.T, destroyed func()) (*pve.Service, string) {
	t.Helper()
	name := "pc-build-" + strconv.FormatInt(time.Now().Add(-pve.BuildingGrace()-time.Minute).Unix(), 10) + "-" + hex.EncodeToString([]byte("sweep!"))
	const stopUPID, deleteUPID = "UPID:pve1:0:0:0:qmstop:500:u:", "UPID:pve1:0:0:0:qmdestroy:500:u:"
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api2/json/cluster/resources":
			fmt.Fprintf(w, `{"data":[{"id":"qemu/500","type":"qemu","vmid":500,"node":"pve1","pool":"pc-p1","name":%q}]}`, name)
		case "GET /api2/json/nodes/pve1/qemu/500/config":
			fmt.Fprintf(w, `{"data":{"name":%q}}`, name)
		case "POST /api2/json/nodes/pve1/qemu/500/status/stop":
			fmt.Fprintf(w, `{"data":%q}`, stopUPID)
		case "DELETE /api2/json/nodes/pve1/qemu/500":
			fmt.Fprintf(w, `{"data":%q}`, deleteUPID)
		case "GET /api2/json/nodes/pve1/tasks/" + stopUPID + "/status":
			fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
		case "GET /api2/json/nodes/pve1/tasks/" + deleteUPID + "/status":
			once.Do(destroyed)
			fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, `{"errors":{"path":"no fake for %s %s"}}`, r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "portal@pve!sweep", Secret: "key"})
	if err != nil {
		t.Fatal(err)
	}
	return &pve.Service{C: c, ServiceID: "s", PoolPrefix: "pc-"}, name
}

// A swept build's addresses are freed right after its destroy, whatever happens to the sync's context then, and only
// the project's allocations of that vmid from before the destroy: a new create may hold the vmid by then.
func TestSweptBuildAddressesFreedRightAfterTheDestroy(t *testing.T) {
	db := sweepPG(t)
	ips := project.NewPublicIPRepo(db)
	col := db.C("pvePublicIp")
	if err := col.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	hourAgo := time.Now().UTC().Add(-time.Hour)
	alloc := func(projectID, network, ip, nic string, at time.Time) project.PublicIP {
		return project.PublicIP{ID: "s/" + network + "/" + ip, ServiceID: "s", NetworkID: network, IP: ip, Prefix: 24, ProjectID: projectID, ServerID: "500", NIC: nic, BeforeRow: nic == "net1", CreatedAt: &at}
	}
	insert := func(a project.PublicIP) {
		if _, err := col.InsertOne(context.Background(), a); err != nil {
			t.Error(err)
		}
	}
	left := func() string {
		held, err := ips.ForServer(context.Background(), "s", "500")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, a := range held {
			out = append(out, a.ProjectID+" "+a.IP)
		}
		sort.Strings(out)
		return fmt.Sprint(out)
	}
	run := func(t *testing.T, destroyed func(cancel context.CancelFunc)) {
		t.Helper()
		if _, err := col.DeleteMany(context.Background(), pgdoc.M{}); err != nil {
			t.Fatal(err)
		}
		insert(alloc("p1", "v1", "10.0.0.5", "net0", hourAgo))      // the build's address on its vnet
		insert(alloc("p1", "pub", "198.51.100.5", "net1", hourAgo)) // a public NIC plugged during its build
		insert(alloc("p2", "v2", "10.0.1.5", "net0", hourAgo))      // not this project's
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s, _ := staleBuildPVE(t, func() { destroyed(cancel) })
		j := New(nil, nil, nil, nil).WithPublicIPInventory(ips)
		j.removeStaleBuilds(ctx, s, &project.Project{ID: "p1"}, &externalservice.ExternalService{ID: "s"})
	}

	t.Run("the sync's context ends right after the destroy", func(t *testing.T) {
		run(t, func(cancel context.CancelFunc) { cancel() })
		if got := left(); got != "[p2 10.0.1.5]" {
			t.Fatalf("allocations of vm 500 left = %s, want only p2's: the destroyed build's addresses stay held", got)
		}
	})
	t.Run("a new create takes the vmid once the destroy is done", func(t *testing.T) {
		run(t, func(context.CancelFunc) { insert(alloc("p1", "v1", "10.0.0.6", "net0", time.Now().UTC())) })
		if got := left(); got != "[p1 10.0.0.6 p2 10.0.1.5]" {
			t.Fatalf("allocations of vm 500 left = %s, want the new create's and p2's", got)
		}
	})
}

func TestLostBuildAddressAfterLastAttempt(t *testing.T) {
	ctx := t.Context()
	db := sweepPG(t)
	repo, ips := cloud.NewRepo(db), project.NewPublicIPRepo(db)
	old := time.Now().UTC().Add(-time.Hour)
	const uuid = "00000000-0000-4000-8000-000000000500"
	row, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "s", ProjectID: "p1", Type: cloud.TypeServer, ExternalID: pve.NewBuildName(),
		Data: map[string]any{"server": pgdoc.M{"status": "ERROR"}, "createFailure": "media_build_unsettled", "createUncertain": true,
			"createBuild": pgdoc.M{"name": pve.NewBuildName(), "started": old, "vmid": 500, "uuid": uuid}}})
	if err != nil {
		t.Fatal(err)
	}
	for id, ip := range map[string]string{row.ID: "192.0.2.1", "other": "192.0.2.2"} {
		if _, err := db.C("pvePublicIp").InsertOne(ctx, project.PublicIP{ID: "s/v/" + ip, ServiceID: "s", ProjectID: "p1", NetworkID: "v",
			IP: ip, RowID: id, ServerID: "500", NIC: "net0", CreatedAt: &old}); err != nil {
			t.Fatal(err)
		}
	}
	var free atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api2/json/cluster/nextid" {
			if !free.Load() {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"errors":{"vmid":"VM 500 already exists"}}`)
				return
			}
			fmt.Fprint(w, `{"data":"500"}`)
			return
		}
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "s", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	j := New(nil, nil, repo, nil).WithPublicIPInventory(ips)
	check := func(want int) {
		t.Helper()
		j.removeStaleBuilds(ctx, ps, &project.Project{ID: "p1"}, &externalservice.ExternalService{ID: "s"})
		if got, err := ips.ForServer(ctx, "s", "500"); err != nil || len(got) != want || want == 1 && got[0].RowID != "other" {
			t.Fatalf("allocations: %v %v", got, err)
		}
	}
	check(2) // not listed does not mean gone
	if err := repo.DeleteAndArchive(ctx, row, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	free.Store(true)
	check(1)
}

func TestSweptBuildReleasesOnlyItsInstallDiscs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lib := media.NewRepo(sweepPG(t))
	if err := lib.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	s, name := staleBuildPVE(t, cancel)
	s.Media = lib
	for _, owner := range []string{"p1", ""} {
		row := media.Row{ID: "disc-" + owner, ProjectID: owner, ServiceID: "s", State: media.Ready, UsedBy: []string{"failed", "retry"}}
		for _, claim := range []media.BuildClaim{{ProjectID: "p1", ServerID: "failed", Name: name}, {ProjectID: "p1", ServerID: "retry", Name: "another-build"}} {
			if err := row.BindBuild(claim); err != nil {
				t.Fatal(err)
			}
		}
		if err := lib.Insert(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
	if err := lib.BuildGone(ctx, "s", "p2", name); err != nil {
		t.Fatal(err)
	}
	if row, err := lib.Get(ctx, "s", "", "disc-"); err != nil || len(row.UsedBy) != 2 {
		t.Fatalf("unrelated sweep changed catalog claims: %v %v", row.UsedBy, err)
	}
	New(nil, nil, nil, nil).removeStaleBuilds(ctx, s, &project.Project{ID: "p1"}, &externalservice.ExternalService{ID: "s"})
	for _, owner := range []string{"p1", ""} {
		row, err := lib.Get(t.Context(), "s", owner, "disc-"+owner)
		if err != nil || len(row.UsedBy) != 1 || row.UsedBy[0] != "retry" || len(row.BuildClaims) != 1 {
			t.Fatalf("owner %q: claims %v after sweep: %v", owner, row.UsedBy, err)
		}
	}
}

// A server that the sync retired, or whose delete stopped after the destroy, leaves the claim of a disc attached after its
// build. The sweep frees it once the row is archived and no guest names the file. Nobody else's claim goes with it, and a
// shared disc that other servers still use holds back neither its own release nor that of the other discs.
func TestSweepReleasesTheDiscsOfARetiredServer(t *testing.T) {
	ctx := t.Context()
	db := sweepPG(t)
	lib, rows := media.NewRepo(db), cloud.NewRepo(db)
	if err := lib.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	server := func(project string, retired bool) string {
		cr, err := rows.Insert(ctx, &cloud.CloudResource{Type: cloud.TypeServer, ServiceID: "s", ProjectID: project, ExternalID: pgdoc.NewID()})
		if err != nil {
			t.Fatal(err)
		}
		if retired {
			if err := rows.DeleteAndArchive(ctx, cr, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
		}
		return cr.ID
	}
	gone, gone2, live, foreign := server("p1", true), server("p1", true), server("p1", false), server("p2", false)
	fresh := "pc-build-" + strconv.FormatInt(time.Now().Unix(), 10) + "-" + hex.EncodeToString([]byte("fresh!"))
	building := server("p1", true)
	for id, row := range map[string]media.Row{
		"rescue":  {ProjectID: "p1", UsedBy: []string{gone, gone2}, PendingAttach: map[string]string{gone: "nonce"}},
		"drivers": {ProjectID: "p1", UsedBy: []string{gone, live}},
		"catalog": {UsedBy: []string{gone, live, foreign}},
		"build":   {ProjectID: "p1", UsedBy: []string{building}, BuildClaims: []media.BuildClaim{{ProjectID: "p1", ServerID: building, Name: fresh}}},
	} {
		row.ID, row.ServiceID, row.State, row.Volume = id, "s", media.Ready, "iso:iso/pc-"+id+"-1.iso"
		if err := lib.Insert(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
	inserted := true // a guest still has the rescue disc
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api2/json/cluster/resources":
			fmt.Fprint(w, `{"data":[{"id":"qemu/7","type":"qemu","vmid":7,"node":"pve1","pool":"pc-p1","name":"web"},{"id":"qemu/8","type":"qemu","vmid":8,"node":"pve1","pool":"pc-p2","name":"db"}]}`)
		case "/api2/json/nodes/pve1/qemu/7/config":
			disc := "none"
			if inserted {
				disc = "iso:iso/pc-rescue-1.iso"
			}
			fmt.Fprintf(w, `{"data":{"name":"web","sata4":"%s,media=cdrom","sata3":"iso:iso/pc-drivers-1.iso,media=cdrom"}}`, disc)
		case "/api2/json/nodes/pve1/qemu/8/config":
			fmt.Fprint(w, `{"data":{"name":"db","sata4":"iso:iso/pc-catalog-1.iso,media=cdrom"}}`)
		case "/api2/json/nodes/pve1/qemu/7/pending", "/api2/json/nodes/pve1/qemu/8/pending":
			fmt.Fprint(w, `{"data":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "portal@pve!sweep", Secret: "key"})
	if err != nil {
		t.Fatal(err)
	}
	s := &pve.Service{C: c, ServiceID: "s", PoolPrefix: "pc-", Media: lib}
	claims := func() string {
		t.Helper()
		New(nil, nil, nil, nil).removeStaleBuilds(ctx, s, &project.Project{ID: "p1"}, &externalservice.ExternalService{ID: "s"})
		out := ""
		for _, d := range [][2]string{{"p1", "rescue"}, {"p1", "drivers"}, {"", "catalog"}, {"p1", "build"}} {
			row, err := lib.Get(ctx, "s", d[0], d[1])
			if err != nil {
				t.Fatal(err)
			}
			out += fmt.Sprintf("%s%v%d ", d[1], row.UsedBy, len(row.PendingAttach))
		}
		return out
	}
	if got, want := claims(), fmt.Sprintf("rescue[%s %s]1 drivers[%s]0 catalog[%s %s]0 build[%s]0 ", gone, gone2, live, live, foreign, building); got != want {
		t.Fatalf("while a guest has the disc: %s, want %s", got, want)
	}
	inserted = false
	if got, want := claims(), fmt.Sprintf("rescue[]0 drivers[%s]0 catalog[%s %s]0 build[%s]0 ", live, live, foreign, building); got != want {
		t.Fatalf("after it: %s, want %s", got, want)
	}
}
