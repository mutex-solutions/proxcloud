package s3meter

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const testHost = "s3.example.invalid"

func at(t *testing.T, date string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, date)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func line(n int, ts time.Time, bucket, method, scope string, status int, bytes int64) string {
	return fmt.Sprintf(`{"record":"s3_usage","version":1,"event_id":"00000000-0000-4000-8000-%012d","host":%q,"bucket":%q,"method":%q,"scope":%q,"status":%d,"bytes_sent":%d,"started_at":%q}`,
		n, testHost, bucket, method, scope, status, bytes, ts.UTC().Format(gatewayTimeLayout)) + "\n"
}

func TestReplayInput(t *testing.T) {
	start := at(t, "2026-12-31T23:59:59Z")
	get := line(1, start, "sample", "GET", "object", 206, 8193)
	bad := strings.Replace(get, `"bytes_sent":8193,`, "", 1)
	export := "[NOTICE] HAProxy started\n" + `{"port":"tenant-admin","status":200}` + "\n" +
		line(0, start, "sample", "GET", "object", 403, 15) + line(0, start, "-", "GET", "-", 200, 42) +
		get + bad + get
	var calls int
	result, err := replay(t.Context(), strings.NewReader(export), testHost, func(_ context.Context, e event) (outcome, error) {
		calls++
		if e.Host != testHost || e.Bucket != "sample" || e.Method != "GET" || e.Scope != "object" || e.Status != 206 || e.BytesSent != 8193 || !e.Started.Equal(start) {
			t.Errorf("unexpected parsed event: %+v", e)
		}
		return outcome{inserted: true, attributed: true}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "line 6:") || result != (ReplayResult{Inserted: 1, Skipped: 4}) || calls != 1 {
		t.Fatalf("replay: %+v err=%v calls=%d", result, err, calls)
	}
	for _, input := range []string{
		strings.Replace(get, testHost, "s3.other.invalid", 1),
		strings.Replace(get, `"version":1`, `"version":2`, 1),
		strings.Replace(get, `"started_at":"`, `"started_at":"-`, 1),
		strings.Replace(get, "8193", "-1", 1),
		strings.TrimSuffix(get, "}\n"),
	} {
		if _, _, err := parse([]byte(input), testHost); err == nil {
			t.Errorf("malformed or wrong-provider input accepted: %s", input)
		}
	}
}

func postgresFixture(t *testing.T) *pgdoc.DB {
	t.Helper()
	dsn := os.Getenv("S3_METER_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set S3_METER_TEST_POSTGRES to a disposable loopback PostgreSQL DSN")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Hostname() != "127.0.0.1" ||
		u.Port() == "" || strings.Contains(u.Host, ",") || (u.RawQuery != "" && u.RawQuery != "sslmode=disable") {
		t.Fatal("S3_METER_TEST_POSTGRES must be an explicit loopback PostgreSQL URL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	name := pgx.Identifier{"s3_meter_" + strings.ReplaceAll(uuid.NewString(), "-", "")}.Sanitize()
	if _, err = admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	u.Path = "/" + strings.Trim(name, `"`)
	db, err := pgdoc.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(ctx) })
	return db
}

func TestPostgresReplayAndLateMonth(t *testing.T) {
	db := postgresFixture(t)
	ctx := t.Context()
	provider := db.C("externalService")
	for id, host := range map[string]string{"site-a": testHost, "site-b": "s3.other.invalid"} {
		if err := provider.Upsert(ctx, id, pgdoc.M{"type": "CLOUD", "config": pgdoc.M{
			"provider": "rustfs", "platformInstallationId": id, "s3Endpoint": "https://" + host,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	open := func() *Ledger {
		t.Helper()
		l, err := Open(ctx, db, "site-a")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	l := open()
	repo := cloud.NewRepo(db)
	add := func(service, project, bucket string, start time.Time) *cloud.CloudResource {
		t.Helper()
		r, err := repo.Insert(ctx, &cloud.CloudResource{Type: cloud.TypeBucket, ServiceID: service, ExternalID: bucket,
			ProjectID: project, CreatedAt: &start, Data: map[string]any{"storageBackend": "RUSTFS", "sizeInBytes": 33}})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	dec := at(t, "2026-12-01T00:00:00Z")
	jan := at(t, "2027-01-01T00:00:00Z")
	last := jan.Add(-time.Second)
	old := add("site-a", "old-project", "reused", dec)
	if err := repo.DeleteAndArchive(ctx, old, jan); err != nil {
		t.Fatal(err)
	}
	newBucket := add("site-a", "new-project", "reused", jan)
	add("site-b", "wrong-project", "reused", dec)
	add("site-a", "new-project", "another", dec)
	// Jan arrives first. A Dec record is replayed after the bucket was reused.
	getJan := line(1, jan, "reused", "GET", "object", 206, 8193)
	getDec := line(2, last, "reused", "GET", "object", 200, 1500000123)
	headDec := line(3, last, "reused", "HEAD", "object", 200, 200)
	putDec := line(4, last, "reused", "PUT", "object", 200, 42)
	listDec := line(5, last, "reused", "GET", "bucket", 200, 100)
	unknown := line(6, last, "unknown", "GET", "object", 200, 11)
	otherDec := line(7, last, "another", "DELETE", "object", 204, 42)
	stream := getJan + getDec + headDec + putDec + listDec + unknown + otherDec
	assertReplay := func(l *Ledger, input string, want ReplayResult) {
		t.Helper()
		if got, err := l.Replay(ctx, strings.NewReader(input)); err != nil || got != want {
			t.Fatalf("replay got %+v err=%v, want %+v", got, err, want)
		}
	}
	assertReplay(l, stream, ReplayResult{Inserted: 7, Unattributed: 1})
	l = open() // a fresh ledger sees committed deduplication state
	assertReplay(l, stream, ReplayResult{Duplicates: 7, Unattributed: 1})
	if _, err := l.Replay(ctx, strings.NewReader(strings.Replace(getJan, "8193", "8194", 1))); err == nil || !strings.Contains(err.Error(), "reused with different data") {
		t.Fatalf("conflict: %v", err)
	}
	other, err := Open(ctx, db, "site-b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Replay(ctx, strings.NewReader(getDec)); err == nil || !strings.Contains(err.Error(), "host does not match") {
		t.Fatalf("wrong provider not rejected: %v", err)
	}
	add("site-a", "new-project", "unknown", jan) // starts too late for that record
	assertReplay(l, unknown, ReplayResult{Duplicates: 1, Unattributed: 1})
	r, err := l.Monthly(ctx, dec)
	if err != nil || len(r.Projects) != 2 || r.Unattributed.EgressBytes != 11 {
		t.Fatalf("December report: %+v %v", r, err)
	}
	p := r.Projects[1]
	if p.ProjectID != "old-project" || len(p.Buckets) != 1 || p.Buckets[0].ResourceID != old.ID ||
		p.RequestsA != 2 || p.RequestsB != 2 || p.EgressBytes != 1500000223 || p.EgressGB.String() != "1.500000223" {
		t.Fatalf("December old project: %+v", p)
	}
	if p := r.Projects[0]; p.ProjectID != "new-project" || p.RequestsA != 0 || p.RequestsB != 1 || p.EgressBytes != 0 {
		t.Fatalf("December new project: %+v", p)
	}
	// Concurrent identical deliveries still record one request with identical payload.
	concurrent := line(8, jan, "reused", "GET", "object", 200, 5)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if _, err := l.Replay(ctx, strings.NewReader(concurrent)); err != nil {
				t.Errorf("concurrent replay: %v", err)
			}
		})
	}
	wg.Wait()
	r, err = l.Monthly(ctx, jan)
	if err != nil || len(r.Projects) != 1 || r.Unattributed.RequestsB != 0 {
		t.Fatalf("January report: %+v %v", r, err)
	}
	p = r.Projects[0]
	if p.ProjectID != "new-project" || len(p.Buckets) != 1 || p.Buckets[0].ResourceID != newBucket.ID ||
		p.RequestsA != 0 || p.RequestsB != 2 || p.EgressBytes != 8198 {
		t.Fatalf("January project: %+v", p)
	}
}
