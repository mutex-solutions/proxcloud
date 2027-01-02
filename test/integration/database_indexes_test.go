//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// lines is a log that a test reads while others write to it.
type lines struct {
	mu   sync.Mutex
	text []string
}

func (l *lines) Write(p []byte) (int, error) { l.add(string(p)); return len(p), nil }
func (l *lines) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text = append(l.text, s)
}
func (l *lines) take() (out []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out, l.text = l.text, nil
	return out
}
func (l *lines) count(s string) (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, t := range l.text {
		n += strings.Count(t, s)
	}
	return n
}
func (l *lines) logger() *slog.Logger { return slog.New(slog.NewTextHandler(l, nil)) }

// explained is db with the plan of every statement it runs: the real queries of the repositories, not copies of them.
func explained(t *testing.T, db *pgdoc.DB) (*pgdoc.DB, *lines) {
	t.Helper()
	plans := &lines{}
	cfg := db.Pool.Config()
	for k, v := range map[string]string{"session_preload_libraries": "auto_explain", "auto_explain.log_min_duration": "0",
		"auto_explain.log_nested_statements": "on", "client_min_messages": "log"} {
		cfg.ConnConfig.RuntimeParams[k] = v
	}
	cfg.ConnConfig.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { plans.add(n.Message) }
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &pgdoc.DB{Pool: pool}, plans
}

var largeIndexes = slices.Concat(audit.Indexes, pricing.Indexes, cloud.Indexes, durablejobs.Indexes)

const seedLargeTables = `
INSERT INTO "auditEvent" SELECT to_hex(1750000000+g*60)||lpad(to_hex(g),16,'0'), jsonb_build_object('timestamp',to_timestamp(1750000000+g*60),
 'requestInterface',(ARRAY['CLIENT_AREA','USER_ACCOUNT','ADMIN_AREA'])[1+g%3],'organizationId','org'||g%50,'projectId','project'||g%500,
 'resourceType','SERVER','resourceId','r'||g,'resourceDisplayName','web-'||g,'actor',jsonb_build_object('id','user'||g%200,'displayName','user '||g%200))
 FROM generate_series(1,30000) g;
INSERT INTO "cloudResource" SELECT 'r'||g, jsonb_build_object('type',(ARRAY['SERVER','VOLUME','PORT'])[1+g%3],'projectId','project'||g%500,
 'serviceId','service'||g%3,'externalId','vm/'||g,'data',jsonb_build_object('pad',repeat('x',300))) FROM generate_series(1,6000) g;
INSERT INTO "cloudResource" SELECT 'k'||g, jsonb_build_object('type','KEYPAIR','userId','user'||g%200,'externalId','k'||g) FROM generate_series(1,400) g;
INSERT INTO bill SELECT 'b'||p||'-'||m, jsonb_build_object('billingProfileId','profile'||p,'status',CASE m WHEN 12 THEN 'OPEN' ELSE 'PAID' END,
 'billingCycle',jsonb_build_object('startDate',timestamptz '2026-01-01Z'+m*interval '1 month'),'pad',repeat('x',300))
 FROM generate_series(1,500) p, generate_series(1,12) m;
INSERT INTO "cloudResourceHistory" SELECT 'h'||g, jsonb_build_object('type','RUNNER_JOB','projectId','project'||g%500,'serviceId','service'||g%3,
 'externalId','x'||g,'cloudResourceId','gone'||g,'deletedAt',timestamptz '2026-12-01Z'+g*interval '1 second',
 'data',jsonb_build_object('billingProfileId','profile'||g%500)) FROM generate_series(1,30000) g;
INSERT INTO "pvePublicIp" SELECT 'service'||g%3||'/wan/'||g, jsonb_build_object('projectId','project'||g%500,'serviceId','service'||g%3,'networkId','wan',
 'ip','192.0.2.'||g%250,'serverId',g::text,'nic','net1') FROM generate_series(1,6000) g;
INSERT INTO durable_job(id,kind,key,payload,state,max_attempts,finished_at) SELECT gen_random_uuid(),'billing.charge/v1','done'||g,'{}','succeeded',8,
 clock_timestamp() FROM generate_series(1,20000) g`

// The reads that every customer's page, every charge and every sync makes use their index, and no one reads a whole table.
func TestLargeTablesAreReadByIndex(t *testing.T) {
	ctx, db := t.Context(), freshPG(t)
	jobs := durablejobs.New(db)
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"auditEvent", "bill"} {
		if err := db.C(table).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := cloud.NewRepo(db).EnsureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	if err := project.NewPublicIPRepo(db).EnsureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, seedLargeTables); err != nil {
		t.Fatal(err)
	}
	built := &lines{}
	db.BuildIndexes(ctx, built.logger(), largeIndexes)
	if n := built.count("database index built"); n != len(largeIndexes) {
		t.Fatalf("%d indexes built, want %d: %v", n, len(largeIndexes), built.take())
	}
	if _, err := db.Pool.Exec(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}

	seen, plans := explained(t, db)
	log, res, bills, money := audit.NewRepo(seen), cloud.NewRepo(seen), pricing.NewRepo(seen), billing.NewRepo(seen)
	addresses := project.NewPublicIPRepo(seen)
	customer := []string{audit.InterfaceClientArea, audit.InterfaceVaultApp}
	cycle := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	from := time.Unix(1750000000+29000*60, 0)
	page := paging.Params{Active: true, Limit: 50}
	for _, c := range []struct {
		name, index string
		rows        int
		read        func() (int, error)
	}{
		{"log of an organization", "auditEvent_organizationId_id", 50, func() (int, error) {
			evs, _, _, err := log.Query(ctx, audit.Filter{OrganizationID: "org4", RequestInterfaces: customer}, "", "", 50)
			return len(evs), err
		}},
		{"search that finds nothing", "auditEvent_organizationId_id", 0, func() (int, error) {
			evs, _, _, err := log.Query(ctx, audit.Filter{OrganizationID: "org4", RequestInterfaces: customer, Search: "no such thing"}, "", "", 50)
			return len(evs), err
		}},
		{"export of a period", "auditEvent_organizationId_id", 7, func() (int, error) {
			evs, err := log.QueryAll(ctx, audit.Filter{OrganizationID: "org4", RequestInterfaces: customer, From: &from}, 10000)
			return len(evs), err
		}},
		{"log of an account", "auditEvent_actorId_id", 50, func() (int, error) {
			evs, _, _, err := log.Query(ctx, audit.Filter{ActorID: "user4", RequestInterface: audit.InterfaceUserAccount}, "", "", 50)
			return len(evs), err
		}},
		{"operator's view of a project", "auditEvent_projectId_id", 0, func() (int, error) {
			evs, _, _, err := log.Query(ctx, audit.Filter{ProjectID: "gone", Operator: true}, "", "", 50)
			return len(evs), err
		}},
		{"project and type", "cloudResource_projectId", 4, func() (int, error) {
			rows, err := res.FindByProjectAndType(ctx, "project4", "VOLUME")
			return len(rows), err
		}},
		{"project and provider", "cloudResource_projectId", 4, func() (int, error) {
			rows, err := res.FindByProjectAndService(ctx, "project4", "service1")
			return len(rows), err
		}},
		{"page of a project", "cloudResource_projectId", 12, func() (int, error) {
			rows, _, _, err := res.ListByProjectAndType(ctx, "project4", "", nil, page)
			return len(rows), err
		}},
		{"counts of a project", "cloudResource_projectId", 12, func() (int, error) {
			n, err := res.CountByType(ctx, "project4")
			return int(n["TOTAL"]), err
		}},
		{"row of a provider's object", "cloudResource_serviceId_externalId", 1, func() (int, error) {
			row, err := res.FindByServiceIDAndExternalID(ctx, "service1", "vm/4")
			if row == nil {
				return 0, err
			}
			return 1, err
		}},
		{"key pairs of a user", "cloudResource_userId", 2, func() (int, error) {
			rows, _, _, err := res.PageByUserAndType(ctx, "user4", cloud.TypeKeypair, page)
			return len(rows), err
		}},
		{"archive of a project", "cloudResourceHistory_projectId_serviceId", 20, func() (int, error) {
			rows, err := res.FindArchivedSince(ctx, "project4", "service1", time.Time{})
			return len(rows), err
		}},
		{"archived row", "cloudResourceHistory_cloudResourceId", 1, func() (int, error) {
			row, err := res.FindArchived(ctx, "gone4", "project4", "service1", cloud.TypeRunnerJob)
			if row == nil {
				return 0, err
			}
			return 1, err
		}},
		{"runner minutes of a profile", "cloudResourceHistory_billingProfileId", 20, func() (int, error) {
			rows, err := res.FindRunnerJobArchives(ctx, "profile4", "service1", time.Time{}, cycle)
			return len(rows), err
		}},
		{"addresses of a project", "pvePublicIp_projectId_serviceId", 4, func() (int, error) {
			rows, err := addresses.ForProject(ctx, "service1", "project4")
			return len(rows), err
		}},
		{"open bill of a cycle", "bill_billingProfileId", 1, func() (int, error) {
			ok, err := bills.CanCorrectOpenBill(ctx, "profile4", cycle, cycle.AddDate(0, 1, 0))
			if ok {
				return 1, err
			}
			return 0, err
		}},
		{"unpaid bills", "bill_billingProfileId", 0, func() (int, error) {
			n, err := money.CountSentBills(ctx, "profile4")
			return int(n), err
		}},
	} {
		plans.take()
		rows, err := c.read()
		got := strings.Join(plans.take(), "\n")
		if err != nil || rows != c.rows {
			t.Errorf("%s: %d rows, want %d, %v", c.name, rows, c.rows, err)
		}
		if !strings.Contains(got, c.index) || strings.Contains(got, "Seq Scan") {
			t.Errorf("%s does not use %s:\n%s", c.name, c.index, got)
		}
		if c.name == "export of a period" && !regexp.MustCompile(`Index Cond:.*pgdoc_ts`).MatchString(got) {
			t.Errorf("the period does not limit what is read:\n%s", got)
		}
	}
	plans.take()
	stats, err := durablejobs.NewHistory(seen.Pool).Stats(ctx)
	if err != nil || len(stats.Recent) != 50 || stats.Counts["succeeded"] != 20000 {
		t.Errorf("operator's job page: %+v, %v", stats, err)
	}
	// The counts by state do read the whole table.
	if got := strings.Join(plans.take(), "\n"); !strings.Contains(got, "Index Scan using durable_job_created") || strings.Contains(got, "Sort") {
		t.Errorf("the newest jobs do not use their index:\n%s", got)
	}
}

// A claim stops at the first row that is free, in the order of the partial indexes, whatever finished before.
func TestClaimReadsThePartialIndexes(t *testing.T) {
	ctx, db := t.Context(), freshPG(t)
	if err := durablejobs.New(db).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO durable_job(id,kind,key,payload,state,max_attempts,finished_at) SELECT gen_random_uuid(),'billing.charge/v1','done'||g,'{}','succeeded',8,
 clock_timestamp() FROM generate_series(1,20000) g`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO durable_job(id,kind,key,payload,state,max_attempts,next_at) SELECT gen_random_uuid(),'billing.charge/v1','due'||g,'{}','pending',8,
 clock_timestamp()-g*interval '1 second' FROM generate_series(1,2000) g`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO durable_job(id,kind,key,payload,state,max_attempts,attempts,owner,lease_until) VALUES
 (gen_random_uuid(),'billing.charge/v1','crashed','{}','running',8,1,gen_random_uuid(),clock_timestamp()-interval '1 second')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	seen, plans := explained(t, db)
	jobs := durablejobs.New(seen)
	for _, want := range []string{"crashed", "due2000", "due1999"} {
		plans.take()
		j, err := jobs.Claim(ctx, time.Minute)
		if err != nil || j == nil || j.Key != want {
			t.Fatalf("claimed %+v, want %s, %v", j, want, err)
		}
		got := strings.Join(plans.take(), "\n")
		index := "Index Scan using durable_job_pending"
		if want == "crashed" {
			index = "Index Scan using durable_job_expired"
		}
		if !strings.Contains(got, index) || strings.Contains(got, "Seq Scan") || strings.Contains(got, "Bitmap") || strings.Contains(got, "Sort") {
			t.Errorf("the claim of %s reads more than the first row:\n%s", want, got)
		}
	}
}

func TestFinishedJobsLeaveTheQueue(t *testing.T) {
	ctx, db := t.Context(), freshPG(t)
	jobs := durablejobs.New(db)
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	add := func(n int, kind, state, age string) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, `INSERT INTO durable_job(id,kind,key,payload,state,max_attempts,finished_at)
 SELECT gen_random_uuid(),$1,$2||$3||g,'{}',$2,8,clock_timestamp()-$3::interval FROM generate_series(1,$4::int) g`, kind, state, age, n); err != nil {
			t.Fatal(err)
		}
	}
	add(1201, durablejobs.Billing, "succeeded", "25 hours") // more than two batches
	add(3, durablejobs.Billing, "succeeded", "23 hours")
	add(2, durablejobs.Billing, "dead", "25 hours")
	add(501, durablejobs.CodingTurn, "succeeded", "8 days")
	add(2, durablejobs.CodingTurn, "succeeded", "6 days")
	add(1, durablejobs.CodingTurn, "dead", "8 days")
	add(1, durablejobs.ServerCreate, "succeeded", "8 days")
	add(1, durablejobs.ServerCreate, "succeeded", "25 hours")
	add(1, durablejobs.TemplateUpdateSandbox, "succeeded", "8 days") // its receipt is read with it
	jobs.Cleanup(ctx)
	var left string
	if err := db.Pool.QueryRow(ctx, `SELECT string_agg(kind||' '||state||' '||n,', ' ORDER BY kind,state) FROM (SELECT kind,state,count(*) n FROM durable_job GROUP BY 1,2) x`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != "billing.charge/v1 dead 2, billing.charge/v1 succeeded 3, coding.turn/v1 dead 1, coding.turn/v1 succeeded 2, "+
		"pve.server.create/v1 succeeded 1, templateupdate.sandbox/v1 succeeded 1" {
		t.Errorf("left: %s", left)
	}
}

// An index that a broken-off build left is not read and never repaired by IF NOT EXISTS.
func TestBrokenIndexBuildIsRepaired(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), freshPG(t)
	if err := db.C("auditEvent").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Pool.Begin(ctx) // the build waits for it
	if err != nil {
		t.Fatal(err)
	}
	defer old.Rollback(context.Background())
	if _, err := old.Exec(ctx, `INSERT INTO "auditEvent" VALUES ('before','{"organizationId":"o"}')`); err != nil {
		t.Fatal(err)
	}
	stopped, stop := context.WithCancel(ctx)
	defer stop()
	log, done := &lines{}, make(chan struct{})
	go func() { defer close(done); db.BuildIndexes(stopped, log.logger(), audit.Indexes) }()
	waitUntil(t, "the build waits", func() bool {
		var n int
		err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND query LIKE 'CREATE INDEX CONCURRENTLY%' AND wait_event_type='Lock'`).Scan(&n)
		return err == nil && n == 1
	})
	if _, err := db.Pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=current_database() AND query LIKE 'CREATE INDEX CONCURRENTLY%'`); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the build broke off", func() bool { return log.count("database indexes not built") == 1 })
	stop() // it would try again after a minute
	<-done
	if err := old.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var broken int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_index WHERE indexrelid='"auditEvent_organizationId_id"'::regclass AND NOT indisvalid`).Scan(&broken); err != nil || broken != 1 {
		t.Fatalf("%d broken indexes, %v", broken, err)
	}
	log.take()
	db.BuildIndexes(ctx, log.logger(), audit.Indexes)
	var valid int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_index WHERE indrelid='"auditEvent"'::regclass AND indisvalid AND NOT indisprimary AND NOT indisunique`).Scan(&valid); err != nil || valid != len(audit.Indexes) {
		t.Fatalf("%d valid indexes, want %d, %v: %v", valid, len(audit.Indexes), err, log.take())
	}
	if log.count("broke off") != 1 {
		t.Errorf("log: %v", log.take())
	}
	log.take()
	withBills := slices.Concat(audit.Indexes, pricing.Indexes)
	db.BuildIndexes(ctx, log.logger(), withBills) // the next start, which also knows the index of bills
	db.BuildIndexes(ctx, log.logger(), withBills)
	if n := log.count("database index built"); n != 1 || log.count("broke off") != 0 {
		t.Errorf("built again: %v", log.take())
	}
}

// An index of somebody else that has the name of one of ours is neither dropped, valid or not, nor taken for ours. The
// other indexes are built.
func TestUnrelatedIndexOfTheSameNameStays(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), freshPG(t)
	if err := db.C("auditEvent").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) error { _, err := db.Pool.Exec(ctx, sql); return err }
	if err := exec(`CREATE TABLE other(id text, doc jsonb)`); err != nil {
		t.Fatal(err)
	}
	const name, secret = `"auditEvent_organizationId_id"`, "private-token"
	// interrupted is a build that waits for an older transaction and is ended there: an invalid index stays.
	interrupted := func(ddl string) error {
		old, err := db.Pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer old.Rollback(context.Background())
		if _, err := old.Exec(ctx, `INSERT INTO "auditEvent" VALUES ('before','{}')`); err != nil {
			return err
		}
		conn, err := db.Pool.Acquire(ctx)
		if err != nil {
			return err
		}
		defer conn.Release()
		if _, err := conn.Exec(ctx, `SET lock_timeout='200ms'`); err != nil {
			return err
		}
		_, err = conn.Exec(ctx, ddl)
		if pg := (*pgconn.PgError)(nil); !errors.As(err, &pg) || pg.Code != "55P03" {
			return fmt.Errorf("the build was not interrupted: %w", err)
		}
		_, err = conn.Exec(ctx, `RESET lock_timeout`)
		return err
	}
	for _, c := range []struct{ create, on string }{
		{`UNIQUE INDEX`, `other (id)`},
		{`INDEX`, `other ((doc->>'organizationId'), id, pgdoc_ts(doc->>'timestamp'))`},
		{`INDEX`, `"auditEvent" ((doc->>'organization Id'), id, pgdoc_ts(doc->>'timestamp'))`},
		{`INDEX CONCURRENTLY`, `"auditEvent" ((doc->>'organization Id'), id, pgdoc_ts(doc->>'timestamp'))`},
		{`INDEX CONCURRENTLY`, `"auditEvent" ((doc->>'(organizationId)'), id, pgdoc_ts(doc->>'timestamp'))`},
		{`INDEX`, `"auditEvent" ((doc->>'organizationId'))`},
		{`INDEX`, `"auditEvent" ((doc->>'organizationId'), id DESC, pgdoc_ts(doc->>'timestamp'))`},
		{`INDEX`, `"auditEvent" ((doc->>'organizationId'), id, pgdoc_ts(doc->>'timestamp')) WHERE id > '` + secret + `'`},
		{`UNIQUE INDEX`, `"auditEvent" ((doc->>'organizationId'), id, pgdoc_ts(doc->>'timestamp'))`},
	} {
		ddl, run := `CREATE `+c.create+` `+name+` ON `+c.on, exec
		broken := strings.Contains(c.create, "CONCURRENTLY")
		if broken {
			run = interrupted
		}
		if err := run(ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
		var valid bool
		if err := db.Pool.QueryRow(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid=to_regclass($1)`, name).Scan(&valid); err != nil || valid == broken {
			t.Fatalf("%s: valid %v, %v", ddl, valid, err)
		}
		oid := func() (n uint32) {
			if err := db.Pool.QueryRow(ctx, `SELECT coalesce(to_regclass($1)::oid,0)`, name).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		before := oid()
		stopped, stop := context.WithCancel(ctx)
		log, done := &lines{}, make(chan struct{})
		go func() { defer close(done); db.BuildIndexes(stopped, log.logger(), audit.Indexes) }()
		waitUntil(t, "the collision is reported", func() bool { return log.count("is taken by another one") == 1 })
		stop() // it would look again after a minute
		<-done
		if log.count(secret) != 0 || log.count("CREATE") != 0 {
			t.Errorf("the log holds the definition of the other index: %v", log.take())
		}
		if after := oid(); before == 0 || after != before {
			t.Errorf("%s: index %d is now %d", ddl, before, after)
		}
		var others int
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_index WHERE indexrelid IN ('"auditEvent_actorId_id"'::regclass,'"auditEvent_projectId_id"'::regclass) AND indisvalid`).Scan(&others); err != nil || others != 2 {
			t.Errorf("%s: %d of the other indexes, %v", ddl, others, err)
		}
		if err := exec(`DROP INDEX ` + name); err != nil {
			t.Fatal(err)
		}
	}
}

// Two replicas start together while an older one writes: one builds, the other goes on, and nobody waits for the build.
func TestTwoReplicasBuildIndexesOnce(t *testing.T) {
	ctx, db := t.Context(), freshPG(t)
	second, err := pgdoc.Connect(ctx, db.Pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close(context.Background())
	if err := db.C("auditEvent").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	// The build waits for a transaction that is older than itself.
	old, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Rollback(context.Background())
	if _, err := old.Exec(ctx, `INSERT INTO "auditEvent" VALUES ('before','{}')`); err != nil {
		t.Fatal(err)
	}
	stopped, stop := context.WithCancel(ctx)
	defer stop()
	first, other := &lines{}, &lines{}
	done, idle := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); db.BuildIndexes(ctx, first.logger(), audit.Indexes) }()
	waitUntil(t, "the first replica builds", func() bool { return first.count("building a database index") == 1 })
	go func() { defer close(idle); second.BuildIndexes(stopped, other.logger(), audit.Indexes) }()
	if _, err := second.C("auditEvent").InsertOne(ctx, pgdoc.M{"organizationId": "o"}); err != nil {
		t.Fatalf("a write during the build: %v", err)
	}
	waitUntil(t, "the second replica asked for the lock", func() bool {
		var n int
		err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND query LIKE 'SELECT pg_try_advisory_lock%'`).Scan(&n)
		return err == nil && n > 0
	})
	if err := old.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("the build did not end: %v", first.take())
	}
	if n := first.count("database index built"); n != len(audit.Indexes) {
		t.Errorf("the first replica built %d: %v", n, first.take())
	}
	stop() // it would look again after a minute
	<-idle
	if got := other.take(); len(got) != 0 {
		t.Errorf("the second replica: %v", got)
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not seen: %s", what)
		}
	}
}

// A customer's search ends after ten seconds with an answer that says what to do, and PostgreSQL stops working on it. An
// operator's goes on.
func TestAuditSearchIsBounded(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), freshPG(t)
	repo := audit.NewRepo(db)
	if err := repo.Insert(ctx, audit.AuditEvent{OrganizationID: "o", RequestInterface: audit.InterfaceClientArea}); err != nil {
		t.Fatal(err)
	}
	slow, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Rollback(context.Background())
	if _, err := slow.Exec(ctx, `LOCK TABLE "auditEvent" IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	operator := make(chan error, 1)
	go func() {
		evs, err := repo.QueryAll(ctx, audit.Filter{OrganizationID: "o", Operator: true}, 10)
		if err == nil && len(evs) != 1 {
			err = fmt.Errorf("%d events", len(evs))
		}
		operator <- err
	}()
	if _, _, _, err := repo.Query(ctx, audit.Filter{OrganizationID: "o", Search: "x"}, "", "", 50); !errors.Is(err, audit.ErrTooSlow) {
		t.Fatalf("the search answered %v", err)
	}
	waitUntil(t, "PostgreSQL ended the search", func() bool {
		var n int
		err := testPG.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=$1 AND state='active'`, db.Pool.Config().ConnConfig.Database).Scan(&n)
		return err == nil && n == 1 // the operator's
	})
	if err := slow.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-operator; err != nil {
		t.Errorf("the operator's read: %v", err)
	}
}

// from and to go by the timestamp alone: an event whose id was not made at that time, for example of an import, is found.
func TestAuditPeriod(t *testing.T) {
	ctx, db := t.Context(), freshPG(t)
	repo, now := audit.NewRepo(db), time.Now()
	for _, id := range []string{"", "000000000000000000000001", "fffffffffffffffffffffffe"} {
		if err := repo.Insert(ctx, audit.AuditEvent{ID: id, OrganizationID: "o"}); err != nil {
			t.Fatal(err)
		}
	}
	at := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	never, end := time.Time{}, time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	for i, c := range []struct {
		from, to *time.Time
		want     int
	}{{nil, nil, 3}, {at(-time.Minute), nil, 3}, {nil, at(time.Minute), 3}, {at(-time.Minute), at(time.Minute), 3}, {&never, &end, 3},
		{at(time.Minute), nil, 0}, {nil, at(-time.Minute), 0}} {
		f := audit.Filter{OrganizationID: "o", From: c.from, To: c.to}
		if evs, err := repo.QueryAll(ctx, audit.Filter{From: c.from, To: c.to, Operator: true}, 10); err != nil || len(evs) != c.want {
			t.Errorf("operator's export %d: %d events, want %d, %v", i, len(evs), c.want, err)
		}
		if evs, err := repo.QueryAll(ctx, f, 10); err != nil || len(evs) != c.want {
			t.Errorf("export %d: %d events, want %d, %v", i, len(evs), c.want, err)
		}
		for _, after := range []string{"", "ffffffffffffffffffffffff"} {
			if evs, _, _, err := repo.Query(ctx, f, after, "", 50); err != nil || len(evs) != c.want {
				t.Errorf("%d, after %q: %d events, want %d, %v", i, after, len(evs), c.want, err)
			}
		}
	}
}
