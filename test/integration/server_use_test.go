//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/scheduler"
)

func serverUse(projectID, vmid, uuid string, age time.Duration) cloud.ServerUse {
	return cloud.ServerUse{ServiceID: "s", ExternalID: vmid, UUID: uuid, ProjectID: projectID, At: time.Now().UTC().Add(-age).Truncate(time.Millisecond),
		CPU: 0.25, VCPUs: 2, Mem: 1 << 29, MaxMem: 1 << 30, Uptime: 60}
}

func serversOf(samples ...cloud.ServerUse) (out []cloud.CloudResource) {
	for _, u := range samples {
		out = append(out, cloud.CloudResource{Type: cloud.TypeServer, ServiceID: u.ServiceID, ExternalID: u.ExternalID})
	}
	return out
}

func TestServerUseStore(t *testing.T) {
	ctx := t.Context()
	db := freshPG(t)
	repo := cloud.NewRepo(db)
	count := func() (n int) {
		t.Helper()
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM server_use`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var all []cloud.ServerUse // what was saved
	of := func(projectID string) []cloud.ServerUse {
		t.Helper()
		rows, err := repo.ServerUseOf(ctx, projectID, serversOf(all...))
		if err != nil {
			t.Fatal(err)
		}
		for i := range rows {
			rows[i].At = rows[i].At.UTC()
		}
		slices.SortFunc(rows, func(a, b cloud.ServerUse) int { return strings.Compare(a.ExternalID, b.ExternalID) })
		return rows
	}
	if repo.SaveServerUse(ctx, []cloud.ServerUse{serverUse("p", "1", "a", 0)}) == nil {
		t.Error("saved without a table")
	}
	if _, err := repo.ServerUseOf(ctx, "p", serversOf(serverUse("p", "1", "a", 0))); err == nil {
		t.Error("read without a table")
	}
	if rows, err := repo.ServerUseOf(ctx, "p", []cloud.CloudResource{{Type: cloud.TypeDatabaseCluster}}); err != nil || len(rows) != 0 {
		t.Errorf("non-server scrape tried to read samples: %v", err)
	}
	var wg sync.WaitGroup
	for range 4 { // replicas that start together
		wg.Go(func() {
			if err := repo.EnsureServerUse(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()

	fresh, moved := serverUse("p", "1", "a", 10*time.Second), serverUse("q", "2", "b", 10*time.Second)
	save := func(rows ...cloud.ServerUse) {
		t.Helper()
		all = append(all, rows...)
		if err := repo.SaveServerUse(ctx, rows); err != nil {
			t.Fatal(err)
		}
	}
	save(fresh, serverUse("p", "2", "b", time.Minute), serverUse("p", "3", "c", 6*time.Minute), serverUse("p", "4", "d", 11*time.Minute))
	if n := count(); n != 3 {
		t.Errorf("%d rows, want the one older than 10 minutes pruned", n)
	}
	older := serverUse("q", "1", "z", 30*time.Second)
	save(older, moved)
	if got := of("p"); !slices.Equal(got, []cloud.ServerUse{fresh}) {
		t.Errorf("project p: %+v", got)
	}
	if got := of("q"); !slices.Equal(got, []cloud.ServerUse{moved}) {
		t.Errorf("project q: %+v", got)
	}

	// Two passes at once, in opposite order: both end and the newer one stands.
	var first, second []cloud.ServerUse
	for i := range 500 {
		first = append(first, serverUse("r", fmt.Sprintf("%04d", i), "old", 5*time.Second))
		second = append(second, serverUse("r", fmt.Sprintf("%04d", i), "new", 0))
	}
	slices.Reverse(second)
	all = append(all, first...)
	for _, rows := range [][]cloud.ServerUse{first, second} {
		wg.Go(func() {
			if err := repo.SaveServerUse(ctx, rows); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := of("r"); len(got) != 500 || slices.ContainsFunc(got, func(u cloud.ServerUse) bool { return u.UUID != "new" }) {
		t.Errorf("%d rows after two passes at once, or an older sample among them", len(got))
	}
	// A clock that ran ahead does not keep the later samples out.
	save(serverUse("p", "1", "a", -time.Hour))
	save(fresh)
	if got := of("p"); !slices.Equal(got, []cloud.ServerUse{fresh}) {
		t.Errorf("after a sample from the future: %+v", got)
	}
	// Only the servers asked for are read, however many samples the project has.
	var others []cloud.ServerUse
	for i := range 3000 {
		others = append(others, serverUse("p", fmt.Sprintf("0%d", i), "gone", 0))
	}
	save(others...)
	if got, err := repo.ServerUseOf(ctx, "p", append(serversOf(fresh, fresh, moved), cloud.CloudResource{Type: cloud.TypeVolume, ServiceID: "s", ExternalID: "01"})); err != nil || len(got) != 1 || got[0].UUID != fresh.UUID {
		t.Errorf("%d samples for one server of the project: %v", len(got), err)
	}
}

// useSite is a meterSite with two providers more: one that does not answer and one that is disabled.
func useSite(t *testing.T, vms ...*meterVM) *meterSite {
	s := newMeterSite(t, oct(10, 10, 0), vms...)
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	for id, status := range map[string]string{"svc-dead": externalservice.StatusPublic, "svc-off": externalservice.StatusDisabled} {
		mustInsert(t, s.db, "externalService", pgdoc.M{"_id": id, "type": externalservice.TypeCloud, "name": id, "status": status,
			"config": pgdoc.M{"provider": "proxmox", "apiUrl": dead.URL, "region": "r"}})
	}
	for _, vm := range vms {
		s.set("project", vm.project, pgdoc.M{"services": []any{pgdoc.M{"serviceId": "svc-dead"}, pgdoc.M{"serviceId": "svc-x"}, pgdoc.M{"serviceId": "svc-off"}}})
	}
	s.job.WithProxmoxFactory(func(es *externalservice.ExternalService) (*pve.Service, error) {
		c, err := pve.New(pve.Config{APIURL: es.PVEConfig().APIURL, TokenID: "fixture@pve!portal", Secret: "fixture"})
		return &pve.Service{C: c, ServiceID: es.ID, PoolPrefix: "pc-"}, err
	})
	return s
}

// The figures of a pass come from what it reads anyway: the same requests with and without them. They are those of the
// running servers of the projects it proved, whatever the other providers and projects do.
func TestServerUseAsksProxmoxNothing(t *testing.T) {
	requests := map[bool][]string{}
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint(on), func(t *testing.T) {
			fine, other, stopped := &meterVM{id: 101, node: "n1", status: "running"}, &meterVM{id: 102, node: "n1", status: "running"}, &meterVM{id: 103, node: "n1", status: "stopped"}
			s := useSite(t, fine, other, stopped)
			var mu sync.Mutex
			s.seen = func(r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requests[on] = append(requests[on], r.Method+" "+r.URL.RequestURI())
			}
			var saved [][]cloud.ServerUse
			if on {
				s.job.WithServerUse(func(_ context.Context, use []cloud.ServerUse) error {
					saved = append(saved, use)
					return nil
				})
			}
			s.sample(oct(10, 10, 1))
			other.lock = "migrate" // cannot be proved
			s.sample(oct(10, 10, 2))
			other.lock = ""
			s.set("project", fine.project, pgdoc.M{"status": project.StatusDisabled}) // suspended
			s.sample(oct(10, 10, 3))
			slices.Sort(requests[on])
			if !on {
				return
			}
			want := func(minute int, vms ...*meterVM) (out []cloud.ServerUse) {
				for _, vm := range vms {
					out = append(out, cloud.ServerUse{ServiceID: "svc-x", ExternalID: fmt.Sprint(vm.id), UUID: meterUUID(vm.id), ProjectID: vm.project,
						At: oct(10, 10, minute), CPU: 0.5, VCPUs: 1, Mem: 1 << 29, MaxMem: 1 << 30, Uptime: 60})
				}
				return out
			}
			if len(saved) != 3 {
				t.Fatalf("%d saves in 3 passes", len(saved))
			}
			for i, w := range [][]cloud.ServerUse{want(1, fine, other), want(2, fine), want(3, other)} {
				slices.SortFunc(saved[i], func(a, b cloud.ServerUse) int { return strings.Compare(a.ExternalID, b.ExternalID) })
				if !slices.Equal(saved[i], w) {
					t.Errorf("pass %d saved %+v, want %+v", i+1, saved[i], w)
				}
			}
		})
	}
	if len(requests[true]) == 0 || !slices.Equal(requests[false], requests[true]) {
		t.Errorf("%d requests without the figures and %d with them", len(requests[false]), len(requests[true]))
	}
}

// What the charge goes by is the same after a pass whose figures cannot be stored, whatever the reason: the heartbeat of
// every provider, the projects that wait, the rows and the answer. Such a pass takes at most 5 seconds longer.
func TestServerUseNeverReachesMetering(t *testing.T) {
	facts := map[string]string{}
	names := []string{"off", "stored", "table locked", "no table", "error", "hangs"}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			fine, locked := &meterVM{id: 101, node: "n1", status: "running"}, &meterVM{id: 102, node: "n1", status: "running"}
			s := useSite(t, fine, locked)
			s.sample(oct(10, 10, 10))
			if name == "stored" || name == "table locked" {
				if err := s.cloud.EnsureServerUse(ctx); err != nil {
					t.Fatal(err)
				}
			}
			read := func() (out string) { // without info.updatedAt, the one time in a row that is not the pass's
				t.Helper()
				if err := s.db.Pool.QueryRow(ctx, `SELECT (SELECT string_agg(id || doc::text, E'\n' ORDER BY id) FROM "meterState") || E'\n' ||
					(SELECT string_agg((doc - 'info')::text, E'\n' ORDER BY doc->>'externalId') FROM "cloudResource")`).Scan(&out); err != nil {
					t.Fatal(err)
				}
				return out
			}
			atSave, calls := "", 0
			save := map[string]func(context.Context, []cloud.ServerUse) error{
				"stored": s.cloud.SaveServerUse, "table locked": s.cloud.SaveServerUse, "no table": s.cloud.SaveServerUse,
				"error": func(context.Context, []cloud.ServerUse) error { return errors.New("no space") },
				"hangs": func(ctx context.Context, _ []cloud.ServerUse) error { <-ctx.Done(); return ctx.Err() },
			}[name]
			if save != nil {
				s.job.WithServerUse(func(ctx context.Context, use []cloud.ServerUse) error {
					calls++
					atSave = read()
					err := save(ctx, use)
					if (err == nil) != (name == "stored") {
						t.Errorf("save: %v", err)
					}
					return err
				})
			}
			if name == "table locked" {
				tx, err := s.db.Pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(context.Background())
				if _, err := tx.Exec(ctx, `LOCK TABLE server_use IN ACCESS EXCLUSIVE MODE`); err != nil {
					t.Fatal(err)
				}
			}
			locked.lock, fine.status = "migrate", "stopped"
			s.now = oct(10, 10, 20)
			start := time.Now()
			n, err := s.job.RunPVEState(ctx)
			if took := time.Since(start); took > 7*time.Second {
				t.Errorf("the pass took %s", took)
			}
			facts[name] = fmt.Sprintf("%d %v\n%s", n, err, read())
			if save != nil && (calls != 1 || facts[name] != fmt.Sprintf("%d %v\n%s", n, err, atSave)) {
				t.Errorf("%d saves, or metering was not done when it began", calls)
			}
			for _, id := range []string{"svc-x", "svc-off"} {
				if st, err := s.cloud.MeterState(ctx, id); err != nil || st == nil || st.LastOKAt == nil || !st.LastOKAt.Equal(s.now) {
					t.Errorf("heartbeat of %s: %+v %v", id, st, err)
				}
			}
		})
	}
	for _, name := range names[1:] {
		if facts[name] != facts["off"] {
			t.Errorf("%s:\n%s\nwant as without the figures:\n%s", name, facts[name], facts["off"])
		}
	}
}

// The save runs under the job's lock. However slow it is, the lock is free when the next pass is due, on any replica.
func TestServerUseLeavesTheNextPassItsLock(t *testing.T) {
	for _, left := range []time.Duration{7 * time.Second, time.Second} { // between the end of the metering and the next pass
		t.Run(left.String(), func(t *testing.T) {
			s := useSite(t, &meterVM{id: 101, node: "n1", status: "running"})
			s.now = oct(10, 10, 20).Add(15*time.Second - left)
			l := lock.New(s.db)
			var due time.Time
			s.job.WithServerUse(func(ctx context.Context, _ []cloud.ServerUse) error {
				due = l.Now(t.Context()).Add(left)
				<-ctx.Done()
				return ctx.Err()
			})
			pass := func(now time.Time, fn func(context.Context)) bool {
				t.Helper()
				ran, err := scheduler.New(l).RunLocked(t.Context(), "pveStateSync", 2*time.Minute, 30*time.Second, now, fn)
				if err != nil {
					t.Fatal(err)
				}
				return ran
			}
			if !pass(l.Now(t.Context()).Add(left-time.Minute), func(ctx context.Context) {
				if _, err := s.job.RunPVEState(ctx); err != nil {
					t.Error(err)
				}
			}) || due.IsZero() {
				t.Fatal("the first pass did not run")
			}
			if !pass(due, func(context.Context) {}) {
				t.Error("the next pass found the lock taken")
			}
			if st, err := s.cloud.MeterState(t.Context(), "svc-x"); err != nil || st == nil || st.LastOKAt == nil || !st.LastOKAt.Equal(s.now) {
				t.Errorf("heartbeat: %+v %v", st, err)
			}
		})
	}
}

func TestProjectMetricsServerUseScrape(t *testing.T) {
	ctx := t.Context()
	f := newAuthzFixture(t)
	f.projH.SetProjectTokens(f.db.C("access_tokens"), 365)
	f.projH.SetProjectMetrics(true)
	router := metricsRouter(f.projH)
	orgID := f.org("source", map[string]string{"owner": rbac.RoleOwner})
	p, err := f.projSvc.CreateProject(ctx, "owner", "first", orgID, nil)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.projSvc.CreateProject(ctx, "owner", "second", orgID, nil)
	if err != nil {
		t.Fatal(err)
	}
	repo := cloud.NewRepo(f.db)
	row := func(id, projectID, vmid, uuid string) {
		mustInsert(t, f.db, "cloudResource", cloud.CloudResource{ID: id, Type: cloud.TypeServer, ProjectID: projectID, ServiceID: "s", ExternalID: vmid, Region: "r",
			Data: pgdoc.M{"pveUUID": uuid, "server": pgdoc.M{"name": id, "status": "ACTIVE"}}})
	}
	row("fresh", p.ID, "101", "a")
	row("reused", p.ID, "102", "new")
	row("stale", p.ID, "103", "c")
	row("arrived", p.ID, "104", "d") // moved here since the last pass
	row("theirs", other.ID, "105", "e")
	tokens := map[string]issuedAccountToken{}
	for _, id := range []string{p.ID, other.ID} {
		tokens[id] = f.metricsToken("owner", "/project/"+id+"/access-tokens")
	}
	// scrape answers the servers with figures, and checks that the states are all there.
	scrape := func(projectID string, servers int) (with []string) {
		t.Helper()
		w := metricsGet(ctx, router, tokens[projectID], "/project/"+projectID+"/metrics")
		if w.Code != 200 || strings.Count(w.Body.String(), "proxcloud_resource_state{") != servers {
			t.Fatalf("scrape: %d\n%s", w.Code, w.Body)
		}
		for _, id := range []string{"fresh", "reused", "stale", "arrived", "theirs"} {
			n := 0
			for line := range strings.Lines(w.Body.String()) {
				if strings.Contains(line, `resource_id="`+id+`"`) && (strings.HasPrefix(line, "proxcloud_server_") || strings.Contains(line, `source="server"`)) {
					n++
				}
			}
			if n == 6 {
				with = append(with, id)
			} else if n != 0 {
				t.Errorf("%s has %d of 6 series", id, n)
			}
		}
		return with
	}
	if got := scrape(p.ID, 4); got != nil {
		t.Errorf("figures without a table: %v", got)
	}
	// Nor from a table of that name that is not the portal's, which may have any number of rows for one server.
	if _, err := f.db.Pool.Exec(ctx, `CREATE TABLE server_use (service_id text, external_id text, uuid text NOT NULL, project_id text NOT NULL, at timestamptz NOT NULL,
		cpu double precision, vcpus double precision, mem bigint, maxmem bigint, uptime bigint)`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Pool.Exec(ctx, `INSERT INTO server_use SELECT 's', '101', 'a', $1, now(), 0.5, 1, 1, 1, 1 FROM generate_series(1, 3000)`, p.ID); err != nil {
		t.Fatal(err)
	}
	if repo.EnsureServerUse(ctx) == nil {
		t.Error("another table taken for the portal's own")
	}
	if got, err := repo.ServerUseOf(ctx, p.ID, serversOf(serverUse(p.ID, "101", "a", 0))); err != nil || len(got) != 0 {
		t.Errorf("%d samples off another table: %v", len(got), err)
	}
	if got := scrape(p.ID, 4); got != nil {
		t.Errorf("figures off another table: %v", got)
	}
	if _, err := f.db.Pool.Exec(ctx, `DROP TABLE server_use`); err != nil {
		t.Fatal(err)
	}
	if err := repo.EnsureServerUse(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveServerUse(ctx, []cloud.ServerUse{serverUse(p.ID, "101", "a", 0), serverUse(p.ID, "102", "old", 0), serverUse(p.ID, "103", "c", 6*time.Minute),
		serverUse(other.ID, "104", "d", 0), serverUse(other.ID, "105", "e", 0)}); err != nil {
		t.Fatal(err)
	}
	if got := scrape(p.ID, 4); !slices.Equal(got, []string{"fresh"}) {
		t.Errorf("figures of %v", got)
	}
	if got := scrape(other.ID, 1); !slices.Equal(got, []string{"theirs"}) {
		t.Errorf("figures of the other project: %v", got)
	}

	// A table that does not answer costs the figures and not the states.
	tx, err := f.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `LOCK TABLE server_use IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	if got := scrape(p.ID, 4); got != nil {
		t.Errorf("figures off a locked table: %v", got)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// A suspended project is not sampled any more: its figures run out and its states stay.
	f.db.C("project").SetByID(ctx, p.ID, pgdoc.M{"status": project.StatusDisabled}, nil)
	age := func(d string) {
		t.Helper()
		if _, err := f.db.Pool.Exec(ctx, `UPDATE server_use SET at = at - $1::interval`, d); err != nil {
			t.Fatal(err)
		}
	}
	age("6 minutes")
	if got := scrape(p.ID, 4); got != nil {
		t.Errorf("figures of a suspended project: %v", got)
	}
	// The prune of a later pass takes what a deleted project left.
	if err := f.projects.Delete(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	age("5 minutes")
	if err := repo.SaveServerUse(ctx, nil); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM server_use`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows left: %v", left, err)
	}
}
