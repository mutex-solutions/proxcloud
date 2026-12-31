//go:build integration

package integration

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// UPDATE_SYSTEM_IMAGE with indexes to rebuild, on the two real images over one data directory. The Application and the
// pods stand in for the controllers; the job runs against the real portal primary.
const (
	rebuildID  = "pc-d-abc12345"
	rebuildOld = "ghcr.io/cloudnative-pg/postgresql:18.6@sha256:899d3ed526b659d77935dde0e6bf2d69dbbf17d3d8c6486ca8cfd04bd3c18533"
	rebuildNew = "ghcr.io/cloudnative-pg/postgresql:18.7-standard-trixie@sha256:098d55e73d851849dc7eb0cc4d7f2c93c33c57696bcccccedbde746641e21b54"
)

type rebuildAPI struct {
	*systemImageAPI
	image, replica string
	replicas       int    // with the image of replica, one when it is not set
	running        string // the image the containers still run, on a runtime that reports a digest only
}

func (a *rebuildAPI) ListPods(context.Context, string, string) ([]map[string]any, error) {
	var pods []map[string]any
	for role, image := range map[string]string{"primary": a.image, "replica": a.replica} {
		count := 1
		if role == "replica" {
			count = max(1, a.replicas)
		}
		for range count {
			if image == "" {
				break
			}
			status, id := image, image
			if a.running != "" {
				status, id = "sha256:"+strings.Split(a.running, "sha256:")[1], a.running
			}
			pods = append(pods, map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"cnpg.io/cluster": rebuildID, "cnpg.io/podRole": "instance", "cnpg.io/instanceRole": role}},
				"spec":     map[string]any{"containers": []any{map[string]any{"name": "postgres", "image": image}}},
				"status":   map[string]any{"containerStatuses": []any{map[string]any{"name": "postgres", "imageID": id, "image": status, "state": map[string]any{"running": map[string]any{}}}}},
			})
		}
	}
	return pods, nil
}

func (a *rebuildAPI) MergePatchCore(context.Context, string, string, string, map[string]any) error {
	return nil
}
func (a *rebuildAPI) ListApplications(context.Context, string, string) ([]map[string]any, error) {
	return []map[string]any{a.app}, nil
}

func (a *rebuildAPI) EnsureNamespace(context.Context, string, map[string]string, map[string]string) error {
	return nil
}
func (a *rebuildAPI) ApplyNetworkPolicy(context.Context, map[string]any) error { return nil }
func (a *rebuildAPI) ApplySecret(context.Context, string, string, map[string]string, map[string]string, map[string]string) error {
	return nil
}

type rebuildRig struct {
	t         *testing.T
	api       *rebuildAPI
	db        *pgdoc.DB
	jobs      *durablejobs.Store
	cfg       dbaas.Config
	spec      dbaas.DatabaseSpec
	name      string // of the container, its volume and its network
	cert, key string
}

func newRebuildRig(t *testing.T) *rebuildRig {
	t.Helper()
	pullImage(t, rebuildOld)
	pullImage(t, rebuildNew)
	t.Parallel()
	ca, caKey := certificate(t, &x509.Certificate{IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, nil, nil)
	leaf, leafKey := certificate(t, &x509.Certificate{DNSNames: []string{rebuildID + "-rw"}}, ca, caKey)
	der, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	r := &rebuildRig{t: t, db: freshPG(t), name: "pg-image-" + pgdoc.NewID(), cert: certPEM(leaf),
		key: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})), cfg: dbaas.Config{ArgoNamespace: "argocd", ChartVersion: "0.5.3"},
		spec: dbaas.DatabaseSpec{ID: rebuildID, ProjectID: "p1", Engine: dbaas.EnginePostgreSQL, Version: "18", Replicas: 1, CPU: 1, MemoryGiB: 1, StorageGiB: 1}}
	app := dbaas.BuildApplication(r.cfg, r.spec, "svc", "", dbaas.BuildValues(r.cfg, r.spec))
	meta := app["metadata"].(map[string]any)
	meta["uid"], meta["resourceVersion"] = "uid", "1"
	app["status"] = map[string]any{"health": map[string]any{"status": "Healthy"}, "sync": map[string]any{"status": "Synced", "comparedTo": map[string]any{"source": app["spec"].(map[string]any)["source"]}}}
	r.api = &rebuildAPI{systemImageAPI: &systemImageAPI{app: app, secrets: map[string]map[string][]byte{
		rebuildID + "-superuser": {"username": []byte("postgres"), "password": []byte("test")}, rebuildID + "-ca": {"ca.crt": []byte(certPEM(ca))},
	}}}
	r.cfg.ChartVersion = "0.6.2"
	r.jobs = durablejobs.New(r.db)
	if err := r.jobs.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.docker("volume", "create", r.name)
	r.docker("network", "create", r.name) // not every Docker host has the default bridge
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", r.name).Run()
		for _, kind := range []string{"volume", "network"} {
			if out, err := exec.Command("docker", kind, "rm", r.name).CombinedOutput(); err != nil {
				t.Errorf("%s cleanup: %v: %s", kind, err, out)
			}
		}
	})
	r.docker("run", "--rm", "--network", "none", "--user", "0", "-v", r.name+":/pg", "--entrypoint", "/bin/sh", rebuildOld, "-ec", "chown 26:26 /pg; chmod 700 /pg")
	r.start(rebuildOld)
	r.worker()
	return r
}

func (r *rebuildRig) docker(args ...string) string {
	r.t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		r.t.Fatalf("docker %s: %v: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *rebuildRig) try(database, query string) (string, error) {
	out, err := exec.Command("docker", "exec", "-e", "PGOPTIONS=-c client_min_messages=error", r.name, "/usr/lib/postgresql/18/bin/psql", "-h", "/tmp", "-U", "postgres", "-d", "dbname='"+strings.ReplaceAll(database, "'", `\'`)+"'",
		"-qAtXv", "ON_ERROR_STOP=1", "-c", query).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (r *rebuildRig) sql(database, query string) string {
	r.t.Helper()
	out, err := r.try(database, query)
	if err != nil {
		r.t.Fatalf("%s: %v: %s", query, err, out)
	}
	return out
}

func (r *rebuildRig) start(image string) {
	r.t.Helper()
	r.docker("run", "-d", "--name", r.name, "--network", r.name, "--user", "26", "-v", r.name+":/pg", "-e", "CRT="+r.cert, "-e", "KEY="+r.key, "--entrypoint", "/bin/sh", image, "-ec", `
export PATH=/usr/lib/postgresql/18/bin:$PATH
umask 077
echo "$CRT" >/tmp/tls.crt; echo "$KEY" >/tmp/tls.key; echo test >/tmp/pw
if [ ! -e /pg/PG_VERSION ]; then initdb -D /pg --locale=C --encoding=UTF8 -U postgres --auth-local=trust --auth-host=scram-sha-256 --pwfile=/tmp/pw; echo "hostssl all all all scram-sha-256" >>/pg/pg_hba.conf; fi
exec postgres -D /pg -k /tmp -h '*' -c ssl=on -c ssl_cert_file=/tmp/tls.crt -c ssl_key_file=/tmp/tls.key`)
	for deadline := time.Now().Add(time.Minute); exec.Command("docker", "exec", r.name, "/usr/lib/postgresql/18/bin/pg_isready", "-h", "/tmp", "-U", "postgres").Run() != nil; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("startup: %s", r.docker("logs", r.name))
		}
	}
	r.api.host = r.docker("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", r.name)
	r.api.image = image
}

// move is the rollout: the same data directory on another image.
func (r *rebuildRig) move(image string) {
	r.t.Helper()
	r.docker("stop", "--signal", "SIGINT", "--time", "60", r.name)
	r.docker("rm", r.name)
	r.start(image)
}

// show has every pod name one image while its container runs another, on a runtime that reports a digest only.
func (r *rebuildRig) show(asked, running string) {
	r.api.image, r.api.running = asked, running
	if r.api.replicas > 0 {
		r.api.replica = asked
	}
}

func (r *rebuildRig) values() map[string]any {
	return r.api.app["spec"].(map[string]any)["source"].(map[string]any)["helm"].(map[string]any)["valuesObject"].(map[string]any)
}

func (r *rebuildRig) scale(instances int) {
	r.values()["instances"], r.api.replicas = instances, instances-1
}

// takeBack is the operator who undoes the change of the image in the Application.
func (r *rebuildRig) takeBack() {
	delete(r.api.app["metadata"].(map[string]any)["annotations"].(map[string]any), "proxcloud.io/os-base-since")
	delete(r.values()["postgresql"].(map[string]any), "osBase")
}

// worker is a process that has just started: nothing is left in its memory.
func (r *rebuildRig) worker() (*dbaas.ImageRebuilds, *dbaas.Service) {
	r.t.Helper()
	q, err := dbaas.NewImageRebuilds(r.t.Context(), r.db, r.jobs)
	if err != nil {
		r.t.Fatal(err)
	}
	q.Provider = func(context.Context, string) (*dbaas.Service, error) {
		svc := dbaas.NewWithAPI(r.api, r.cfg, "svc")
		svc.SetImageRebuilds(q)
		return svc, nil
	}
	svc, _ := q.Provider(r.t.Context(), "svc")
	return q, svc
}

func (r *rebuildRig) svc() *dbaas.Service {
	_, svc := r.worker()
	return svc
}

func (r *rebuildRig) portal(query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Pool.Exec(r.t.Context(), query, args...); err != nil {
		r.t.Fatal(err)
	}
}

// step makes the job and its tries due, and runs one acquisition.
func (r *rebuildRig) step() string {
	r.t.Helper()
	r.portal(`UPDATE durable_job SET next_at=clock_timestamp() WHERE state='pending'`)
	q, _ := r.worker()
	if _, err := q.RunOnce(r.t.Context()); err != nil {
		r.t.Fatalf("worker: %v", err)
	}
	r.adopt()
	return r.row()
}

func (r *rebuildRig) adopt() {
	if r.api.applied != nil {
		if r.api.applied["status"] == nil {
			r.api.applied["status"] = r.api.app["status"]
		}
		r.api.app, r.api.applied = r.api.applied, nil
	}
}

// crash is step in a process that dies after the work and before it is noted, and step again in the next one.
func (r *rebuildRig) crash() string {
	r.t.Helper()
	var before []byte
	if err := r.db.Pool.QueryRow(r.t.Context(), `SELECT doc FROM "databaseImageRebuild"`).Scan(&before); err != nil {
		r.t.Fatal(err)
	}
	r.step()
	r.portal(`UPDATE "databaseImageRebuild" SET doc=$1`, before)
	r.portal(`UPDATE durable_job SET state='running',owner=gen_random_uuid(),lease_until=clock_timestamp()-interval '1 second',finished_at=NULL,attempts=max_attempts
		WHERE id=(SELECT (doc->>'JobID')::uuid FROM "databaseImageRebuild")`)
	return r.step()
}

// row is the phase, the reason, and what each index has.
func (r *rebuildRig) row() (row string) {
	r.t.Helper()
	if err := r.db.Pool.QueryRow(r.t.Context(), `SELECT coalesce((SELECT concat_ws(' | ', doc->>'Phase', doc->>'Reason', (SELECT string_agg(concat_ws(' ', ix->>'name', ix->>'Done', ix->>'End', ix->>'Failure'), '; ')
		FROM jsonb_array_elements(doc->'Indexes') ix)) FROM "databaseImageRebuild"), 'none')`).Scan(&row); err != nil {
		r.t.Fatal(err)
	}
	return row
}

func (r *rebuildRig) until(phase string, next func() string) string {
	r.t.Helper()
	row := r.row()
	for i := 0; !strings.HasPrefix(row, phase+" "); i++ {
		if i == 20 {
			r.t.Fatalf("never %s: %s", phase, row)
		}
		row = next()
		r.t.Log(row)
	}
	return row
}

func (r *rebuildRig) refused(reason string, approved ...dbaas.IndexName) (names []dbaas.IndexName, text string) {
	r.t.Helper()
	err := r.svc().UpdateSystemImage(r.t.Context(), "p1", rebuildID, approved...)
	var e *httpx.HTTPError
	if !errors.As(err, &e) || e.Status != 409 || r.api.applied != nil {
		r.t.Fatalf("expected a refusal, got %v", err)
	}
	raw, _ := json.Marshal(e.Details)
	var details struct {
		Reason  string
		Indexes []dbaas.IndexName
	}
	if err := json.Unmarshal(raw, &details); err != nil || details.Reason != reason || strings.Contains(string(raw), "CREATE INDEX") {
		r.t.Fatalf("%v: %s", e, raw)
	}
	return details.Indexes, e.Msg
}

func (r *rebuildRig) approve() {
	r.t.Helper()
	names, _ := r.refused("indexes_need_rebuild")
	if err := r.svc().UpdateSystemImage(r.t.Context(), "p1", rebuildID, names...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rebuildRig) upgrade() error {
	return r.svc().PatchDatabaseAction(r.t.Context(), rebuildID, "UPGRADE", func(map[string]any) error { return nil })
}

func (r *rebuildRig) restore(at string) error {
	cfg, target := r.cfg, r.spec
	cfg.Engines = map[string]dbaas.EngineOffer{dbaas.EnginePostgreSQL: {Versions: []string{"18"}, Replicas: []int{1}}}
	cfg.Backup = dbaas.BackupConfig{Bucket: "backups", Endpoint: "https://store.invalid"}
	q, _ := r.worker()
	svc := dbaas.NewWithAPI(r.api, cfg, "svc")
	svc.SetImageRebuilds(q)
	target.ID, target.RestoreFrom = "pc-d-aabbccdd", &dbaas.RestoreSource{SourceID: rebuildID, TargetTime: at}
	_, err := svc.CreateDatabase(r.t.Context(), target)
	return err
}

// holds checks that the job holds the database, or that it does not (another reason to refuse is not the job's).
func (r *rebuildRig) holds(want bool) {
	r.t.Helper()
	update := r.svc().UpdateSystemImage(r.t.Context(), "p1", rebuildID)
	for action, err := range map[string]error{"upgrade": r.upgrade(), "restore": r.restore(""), "update": update} {
		if got := err != nil && strings.Contains(err.Error(), "Wait until the update of the system image is over"); got != want {
			r.t.Errorf("%s held: %t, want %t (%v) in %s", action, got, want, err, r.row())
		}
	}
	r.api.applied = nil
}

// orders is a table whose order the two images do not share, with 197,920 rows.
const (
	orders      = `CREATE TABLE w (t text, n int); INSERT INTO w SELECT 'a'||chr(c)||'b', c FROM generate_series(33,200000) c WHERE c NOT BETWEEN 55296 AND 57343; ANALYZE w;`
	ordersIndex = `CREATE INDEX IF NOT EXISTS w_icu ON public.w USING btree (t COLLATE "en-x-icu")`
)

// sound checks w_icu: amcheck, and that each row finds itself through it.
func (r *rebuildRig) sound(want bool) {
	r.t.Helper()
	const lookup = `SET enable_seqscan=off; SET enable_hashjoin=off; SET enable_mergejoin=off; SET enable_bitmapscan=off; `
	const count = `SELECT count(*) FROM w a WHERE EXISTS (SELECT FROM w b WHERE b.t = a.t COLLATE "en-x-icu" OFFSET 0)`
	if plan := r.sql("postgres", lookup+"EXPLAIN "+count); !strings.Contains(plan, "using w_icu") {
		r.t.Fatalf("not through the index: %s", plan)
	}
	found, all := r.sql("postgres", lookup+count), r.sql("postgres", "SELECT count(*) FROM w")
	r.sql("postgres", "CREATE EXTENSION IF NOT EXISTS amcheck")
	out, err := r.try("postgres", "SELECT bt_index_check('w_icu', true)")
	if (found == all) != want || (err == nil) != want {
		r.t.Errorf("sound: want %t, %s of %s rows find themselves, amcheck: %v %s; the job: %s", want, found, all, err, out, r.row())
	}
}

func (r *rebuildRig) indexes(database, table string) string {
	r.t.Helper()
	return r.sql(database, `SELECT count(*) FROM pg_index WHERE indrelid='`+table+`'::regclass`)
}

// The three indexes of the first user of this, with the process killed at every step.
func TestImageRebuildKilledAtEachStep(t *testing.T) {
	r := newRebuildRig(t)
	const wrapper = `CREATE OR REPLACE FUNCTION public.words_vector(words text) RETURNS tsvector LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RETURN array_to_tsvector(string_to_array(words,' ')); END $$;`
	r.sql("postgres", "CREATE DATABASE second")
	for _, database := range []string{"postgres", "second"} {
		r.sql(database, `CREATE TABLE threads (id int, words text, tags text[]);
 INSERT INTO threads VALUES (1,'red blue','{red,blue}'),(2,'blue','{blue}'),(3,'red red','{red,red}');
 INSERT INTO threads SELECT i, 'w'||i||' é'||i%7, ARRAY['w'||i, 'é'||i%7] FROM generate_series(4,20000) i;
 CREATE INDEX threads_search ON threads USING gin (array_to_tsvector(tags)); ANALYZE threads`)
	}
	r.sql("postgres", wrapper+`CREATE INDEX search_parts_words ON threads USING gin (words_vector(words)) WITH (fastupdate=off);
 ALTER INDEX search_parts_words ALTER COLUMN 1 SET STATISTICS 0; COMMENT ON INDEX search_parts_words IS 'owner''s index';`)
	searches := func() (all string) {
		t.Helper()
		for _, tc := range []struct{ database, index, expr string }{{"postgres", "search_parts_words", "words_vector(words)"}, {"postgres", "threads_search", "array_to_tsvector(tags)"}, {"second", "threads_search", "array_to_tsvector(tags)"}} {
			r.sql(tc.database, "CREATE EXTENSION IF NOT EXISTS amcheck; SELECT gin_index_check('"+tc.index+"')")
			for _, word := range []string{"red", "é3", "w777"} {
				query := "SELECT count(*), md5(string_agg(id::text, ',' ORDER BY id)) FROM threads WHERE " + tc.expr + " @@ '" + word + "'::tsquery"
				if plan := r.sql(tc.database, "SET enable_seqscan=off; EXPLAIN "+query); !strings.Contains(plan, "Bitmap Index Scan on "+tc.index) {
					t.Fatalf("%s: %s", tc.database, plan)
				}
				got := r.sql(tc.database, "SET enable_seqscan=off; "+query)
				if scan := r.sql(tc.database, "SET enable_bitmapscan=off; "+query); got != scan || strings.HasPrefix(got, "0|") {
					t.Fatalf("%s: the index finds %s, a scan %s", tc.index, got, scan)
				}
				all += got + "\n"
			}
		}
		return all
	}
	before := searches()

	const unique = `CREATE UNIQUE INDEX unique_rule ON threads (words_vector(words), id)`
	r.sql("postgres", unique)
	if names, text := r.refused("system_image_blocked"); len(names) != 3 || !strings.Contains(text, "unique_rule") {
		t.Fatal(names, text)
	}
	r.sql("postgres", "DROP INDEX unique_rule")
	names, _ := r.refused("indexes_need_rebuild")
	r.refused("indexes_need_rebuild", names[:2]...)

	// Deletion ends the job without trying SQL on a replacement.
	r.approve()
	r.holds(true)
	app := r.api.app
	r.api.app = map[string]any{"metadata": map[string]any{"name": rebuildID, "uid": "another"}}
	r.until("done", r.step)
	r.api.app = app
	searches()

	// A new blocker after the last drop stops the update, and the old image gets its indexes back.
	r.approve()
	r.until("switch", r.crash)
	r.sql("postgres", unique)
	if row := r.until("done", r.crash); !strings.Contains(row, "The image update stopped") || r.api.app["spec"].(map[string]any)["source"].(map[string]any)["targetRevision"] != "0.5.3" {
		t.Fatalf("not stopped by the blocker: %s", row)
	}
	r.sql("postgres", "DROP INDEX unique_rule")
	searches()

	r.approve()
	r.until("switch", r.crash)
	for _, database := range []string{"postgres", "second"} {
		if n := r.indexes(database, "threads"); n != "0" {
			t.Fatalf("%s still has %s indexes", database, n)
		}
	}
	r.until("wait", r.crash)
	if row := r.crash(); !strings.HasPrefix(row, "wait") || r.indexes("postgres", "threads") != "0" {
		t.Fatalf("does not wait for the rollout: %s", row)
	}
	r.holds(true)
	r.move(rebuildNew)
	r.until("create", r.crash)

	// A build that fails holds neither the other two nor the database.
	r.sql("postgres", `CREATE OR REPLACE FUNCTION public.words_vector(words text) RETURNS tsvector LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RAISE EXCEPTION 'try again'; END $$`)
	for range 5 {
		r.crash()
	}
	r.holds(false)
	missing, err := r.svc().MissingIndexes(t.Context(), "p1", rebuildID)
	if err != nil || len(missing) != 1 || !strings.HasPrefix(missing[0]["definition"], "CREATE INDEX search_parts_words") {
		t.Fatalf("missing: %v, %v", missing, err)
	}
	// A later minor release while one index is missing must not undo a finished build.
	const built = "SELECT 'threads_search'::regclass::oid"
	oid := r.sql("postgres", built)
	r.api.image = strings.Replace(rebuildNew, "098d", "aaaa", 1)
	r.sql("postgres", wrapper)
	if err := r.svc().RetryIndexes(t.Context(), "p1", rebuildID); err != nil {
		t.Fatal(err)
	}
	var due bool
	if err := r.db.Pool.QueryRow(t.Context(), `SELECT next_at<=clock_timestamp() FROM durable_job WHERE state='pending'`).Scan(&due); err != nil || !due {
		t.Fatalf("not due after Create again: %v", err)
	}
	if row := r.until("done", r.crash); strings.Count(row, " true") != 3 {
		t.Fatal(row)
	}
	if r.sql("postgres", built) != oid {
		t.Error("the minor image change replaced a finished index")
	}
	if after := searches(); after != before {
		t.Fatalf("before\n%s\nafter\n%s", before, after)
	}
	if got := r.sql("postgres", `SELECT attstattarget,obj_description(attrelid,'pg_class'),reloptions FROM pg_attribute JOIN pg_class ON oid=attrelid WHERE attrelid='search_parts_words'::regclass AND attnum=1`); got != "0|owner's index|{fastupdate=off}" {
		t.Fatalf("metadata: %s", got)
	}
}

// The control of the tests below: an index that crosses the update as it is loses rows.
func TestImageRebuildIsNeeded(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex)
	r.sound(true)
	r.move(rebuildNew)
	r.sound(false)
}

func (r *rebuildRig) late() {
	r.portal(`UPDATE "databaseImageRebuild" SET doc=doc||jsonb_build_object('Switched', now()-interval '31 minutes')`)
}

func (r *rebuildRig) page() map[string]any {
	r.t.Helper()
	rows, err := r.svc().SyncProvider("r", "p1").List(r.t.Context())
	if err != nil || len(rows) != 1 {
		r.t.Fatalf("page: %d rows, %v", len(rows), err)
	}
	return rows[0].Data["database"].(map[string]any)
}

// A failed sync can still arrive. Neither the timeout nor Leave it out can put the old order on the new image.
func TestImageRebuildLateImage(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex)
	r.approve()
	r.until("wait", r.step)
	r.api.app["status"].(map[string]any)["operationState"] = map[string]any{"phase": "Failed", "syncResult": map[string]any{"source": r.api.app["spec"].(map[string]any)["source"]}}
	r.late()
	r.holds(false)
	for range 3 {
		if row := r.crash(); !strings.HasPrefix(row, "wait") || r.indexes("postgres", "w") != "0" {
			t.Fatal(row)
		}
	}
	page := r.page()
	if msg, _ := page["system_image_error"].(string); !strings.Contains(msg, "public.w_icu") || !strings.Contains(msg, "operator") || page["can_leave_index_out"] == true {
		t.Fatal(page)
	}
	if sql, err := r.svc().MissingIndexes(t.Context(), "p1", rebuildID); err != nil || len(sql) != 1 || !strings.HasPrefix(sql[0]["definition"], "CREATE INDEX w_icu") {
		t.Fatalf("no SQL of the index that waits: %v, %v", sql, err)
	}
	r.sql("postgres", ordersIndex)
	var refusal *httpx.HTTPError
	if err := r.svc().LeaveIndexOut(t.Context(), "p1", rebuildID, dbaas.IndexName{Database: "postgres", Name: "public.w_icu"}); !errors.As(err, &refusal) || refusal.Status != 409 {
		t.Fatalf("left out before the rollout: %v", err)
	}
	r.move(rebuildNew)
	r.until("create", r.crash)
	if r.indexes("postgres", "w") != "0" {
		t.Fatal("old index survived until the create phase")
	}
	r.until("done", r.crash)
	r.sound(true)
	var saved string
	const doc = `SELECT coalesce((SELECT doc::text FROM "databaseImageRebuild"), '')`
	if err := r.db.Pool.QueryRow(t.Context(), doc).Scan(&saved); err != nil || saved == "" || strings.Contains(saved, "CREATE INDEX") {
		t.Fatalf("the finished job keeps the SQL: %s, %v", saved, err)
	}
	r.api.app = nil
	if err := r.svc().DeleteDatabase(t.Context(), "p1", rebuildID); err != nil {
		t.Fatal(err)
	}
	if err := r.db.Pool.QueryRow(t.Context(), doc).Scan(&saved); err != nil || saved != "" {
		t.Fatalf("the deleted database keeps its row: %s, %v", saved, err)
	}
}

// The pods name the new image already, their containers run the old one, and the runtime reports only a digest. Nothing may be
// built or left out, and the restore cutoff stays, until the server is another one than before the change.
func TestImageRebuildPodAheadOfItsContainer(t *testing.T) {
	for _, instances := range []int{1, 3} {
		t.Run(strconv.Itoa(instances), func(t *testing.T) {
			r := newRebuildRig(t)
			r.sql("postgres", orders+ordersIndex)
			r.approve()
			r.until("wait", r.step)
			r.scale(instances)
			since := func() any {
				return r.api.app["metadata"].(map[string]any)["annotations"].(map[string]any)["proxcloud.io/os-base-since"]
			}
			cutoff := since()
			// An index that an earlier job could not build is missing from the start.
			r.portal(`UPDATE "databaseImageRebuild" SET doc=jsonb_set(doc,'{Indexes,0,Failure}','"the disk is full"')`)
			name := dbaas.IndexName{Database: "postgres", Name: "public.w_icu"}
			r.show(rebuildNew, rebuildOld)
			for range 3 {
				if row := r.crash(); !strings.HasPrefix(row, "wait") || r.indexes("postgres", "w") != "0" || since() != cutoff {
					t.Fatalf("went on with the old image: %s, cutoff %v, was %v", row, since(), cutoff)
				}
				var refusal *httpx.HTTPError
				if err := r.svc().LeaveIndexOut(t.Context(), "p1", rebuildID, name); !errors.As(err, &refusal) || refusal.Status != 409 || r.page()["can_leave_index_out"] != false {
					t.Fatalf("leave offered on the old image: %v", err)
				}
			}
			r.move(rebuildNew)
			r.show(rebuildNew, rebuildNew)
			if r.page()["can_leave_index_out"] != true {
				t.Error("leave not offered on the new image")
			}
			r.until("done", r.crash)
			if since() == cutoff {
				t.Error("the restore cutoff did not move")
			}
			r.sound(true)
		})
	}
}

// The same the other way: the change is taken back, and the containers still run the new image.
func TestImageRebuildTakenBackPodAheadOfItsContainer(t *testing.T) {
	for _, instances := range []int{1, 3} {
		t.Run(strconv.Itoa(instances), func(t *testing.T) {
			r := newRebuildRig(t)
			r.sql("postgres", orders+ordersIndex)
			r.approve()
			r.until("wait", r.step)
			r.scale(instances)
			r.move(rebuildNew)
			r.takeBack()
			r.show(rebuildOld, rebuildNew)
			for range 3 {
				if row := r.crash(); !strings.HasPrefix(row, "wait") || r.indexes("postgres", "w") != "0" {
					t.Fatalf("went on with the new image: %s", row)
				}
			}
			r.move(rebuildOld)
			r.show(rebuildOld, rebuildOld)
			if row := r.until("done", r.crash); !strings.Contains(row, "taken back") {
				t.Fatal(row)
			}
			r.sound(true)
		})
	}
}

// The operator takes the change back: the job ends on the old image.
func TestImageRebuildTakenBack(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex)
	r.approve()
	r.until("wait", r.step)
	r.takeBack()
	r.api.replica = rebuildNew
	r.late()
	if row := r.step(); !strings.HasPrefix(row, "wait") || r.indexes("postgres", "w") != "0" {
		t.Fatalf("built before rollback finished: %s", row)
	}
	r.api.replica = ""
	if row := r.until("done", r.crash); !strings.Contains(row, "taken back") {
		t.Fatal(row)
	}
	r.sound(true)
}

// The primary ran the new image for a while, the application made its index there, and then the change was taken back.
func TestImageRebuildTakenBackAfterTheNewImageRan(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex)
	r.approve()
	r.until("wait", r.step)
	r.move(rebuildNew)
	r.sql("postgres", ordersIndex)
	r.takeBack()
	r.move(rebuildOld)
	r.until("create", r.crash)
	if r.indexes("postgres", "w") != "0" {
		t.Fatal("the index made on the other image survived")
	}
	r.until("done", r.crash)
	r.sound(true)
}

// A replica upgraded first must never replay a build in the primary's old order.
func TestImageRebuildMixedInstances(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex)
	r.approve()
	r.until("wait", r.step)
	r.docker("exec", r.name, "sh", "-ec", `echo 'hostssl replication postgres all scram-sha-256' >>/pg/pg_hba.conf`)
	r.sql("postgres", `SELECT pg_reload_conf()`)
	replica := r.name + "-2"
	r.docker("run", "-d", "--name", replica, "--network", r.name, "--user", "26", "-e", "PGPASSWORD=test", "--entrypoint", "/bin/sh", rebuildNew, "-ec",
		`export PATH=/usr/lib/postgresql/18/bin:$PATH; umask 077; pg_basebackup -h `+r.api.host+` -U postgres -R -D /tmp/data -c fast; exec postgres -D /tmp/data -k /tmp`)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-fv", replica).Run() })
	r.sql("postgres", `SET statement_timeout='60s'; DO $$ BEGIN WHILE NOT EXISTS (SELECT FROM pg_stat_replication WHERE state='streaming') LOOP
		PERFORM pg_stat_clear_snapshot(), pg_sleep(0.1); END LOOP; END $$`)
	r.api.replica = rebuildNew
	r.api.app["spec"].(map[string]any)["source"].(map[string]any)["helm"].(map[string]any)["valuesObject"].(map[string]any)["instances"] = 2
	r.late()
	for range 5 {
		r.step()
	}
	// Wait for the replica to replay a write made after all the worker steps.
	r.sql("postgres", "CREATE TABLE replayed (id int)")
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		out, err := exec.Command("docker", "exec", replica, "/usr/lib/postgresql/18/bin/psql", "-h", "/tmp", "-U", "postgres", "-qAtXc",
			`SELECT pg_is_in_recovery(), to_regclass('w_icu') IS NULL, count(*) FROM w WHERE to_regclass('replayed') IS NOT NULL`).Output()
		if err == nil && strings.HasSuffix(strings.TrimSpace(string(out)), "|197920") {
			if !strings.HasPrefix(string(out), "t|t|") || r.indexes("postgres", "w") != "0" {
				t.Fatalf("mixed instances: %s, %s", out, r.row())
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no replay: %s %v: %s", out, err, r.docker("logs", replica))
		}
	}
}

// The restore cutoff must follow the last possible old-image build, not the first clean check.
func TestImageRebuildRestoreIntoWindow(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex)
	r.approve()
	r.until("wait", r.step)
	r.late()
	r.sql("postgres", ordersIndex)
	r.sql("postgres", "SELECT pg_sleep(1)") // past the initial cutoff, rounded up to a second
	at := r.sql("postgres", `SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')`)
	check := func(target, want string) {
		t.Helper()
		if err := r.restore(target); err != nil {
			t.Fatal(err)
		}
		values := r.api.applied["spec"].(map[string]any)["source"].(map[string]any)["helm"].(map[string]any)["valuesObject"].(map[string]any)
		pg, _ := values["postgresql"].(map[string]any)
		if got, _ := pg["osBase"].(string); got != want {
			t.Fatalf("restore to %s: osBase %q, want %q", target, got, want)
		}
		r.api.applied = nil
	}
	check(at, "")
	// Recovery to the end of the archive could bring the indexes that the job builds on the new image to the old one.
	for _, open := range []string{"", time.Now().Add(time.Hour).UTC().Format(time.RFC3339)} {
		if err := r.restore(open); err == nil || !strings.Contains(err.Error(), "a time that has passed") {
			t.Fatalf("restore to %q while the image is awaited: %v", open, err)
		}
	}
	r.move(rebuildNew)
	r.until("create", r.crash)
	if r.indexes("postgres", "w") != "0" {
		t.Fatal("cutoff advanced before the last drop")
	}
	r.until("done", r.step)
	check(at, "")
	check("", dbaas.PostgresOSBase)
	r.sound(true)
}

// Even a renamed index must go when its old OID is in the saved row.
func TestImageRebuildRenamedThenImage(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex)
	r.approve()
	r.until("wait", r.step)
	r.late()
	r.step()
	if r.indexes("postgres", "w") != "0" {
		t.Fatal("late rollout left an index to rename")
	}
	// Stand in for a saved OID from an earlier worker. Both the old OID and the original name are now live.
	r.sql("postgres", ordersIndex)
	r.portal(`UPDATE "databaseImageRebuild" SET doc=jsonb_set(doc,'{Indexes,0,OID}',to_jsonb($1::text::bigint))`, r.sql("postgres", `SELECT 'w_icu'::regclass::oid`))
	r.sql("postgres", `ALTER INDEX w_icu RENAME TO "w better"; `+ordersIndex)
	r.move(rebuildNew)
	// Another job has been due longer. The cleanup must win the next acquisition.
	other, err := r.jobs.Enqueue(t.Context(), durablejobs.ImageRebuild, "other", []byte(`"other"`), 1)
	if err != nil {
		t.Fatal(err)
	}
	r.portal(`UPDATE durable_job SET next_at=clock_timestamp()-interval '1 minute' WHERE id=$1`, other)
	q, _ := r.worker()
	r.portal(`UPDATE durable_job SET next_at=clock_timestamp() WHERE id<>$1`, other)
	if _, err := q.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.adopt()
	r.portal(`DELETE FROM durable_job WHERE id=$1`, other)
	if r.indexes("postgres", "w") != "0" {
		t.Fatal("a renamed or recreated index survived the move")
	}
	r.until("done", r.step)
	r.sound(true)
}

// A long-lived snapshot holds up CREATE INDEX CONCURRENTLY but not an ordinary CREATE INDEX by the owner.
func TestImageRebuildMadeByHandUnderLongQueries(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex+`; COMMENT ON INDEX w_icu IS 'before'`)
	r.approve()
	r.until("wait", r.step)
	r.move(rebuildNew)
	r.until("create", r.step)
	go func() {
		_, _ = r.try("postgres", "BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT 1; SELECT pg_sleep(30); COMMIT")
	}()
	r.sql("postgres", `SET statement_timeout='10s'; DO $$ BEGIN WHILE NOT EXISTS (SELECT FROM pg_stat_activity WHERE wait_event='PgSleep') LOOP
		PERFORM pg_stat_clear_snapshot(), pg_sleep(0.1); END LOOP; END $$`)
	if row := r.step(); !strings.Contains(row, "timed out") {
		t.Fatal(row)
	}
	r.sql("postgres", `DROP INDEX IF EXISTS w_icu; `+ordersIndex)
	const oid = "SELECT 'w_icu'::regclass::oid"
	made := r.sql("postgres", oid)
	r.until("done", r.crash)
	if got := r.sql("postgres", oid+", obj_description('w_icu'::regclass,'pg_class')"); got != made+"|before" {
		t.Fatalf("manual index %s replaced or comment lost: %s", made, got)
	}
	r.sound(true)
}

// What cannot come back ends with the reason and the SQL, and the others are built.
func TestImageRebuildCannotComeBack(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex)
	r.sql("postgres", "CREATE DATABASE gone")
	r.sql("gone", `CREATE TABLE x (t text); CREATE INDEX x_icu ON x (t COLLATE "en-x-icu")`)
	for _, table := range []string{"dropped", "replaced", "renamed", "col", "taken", "relation"} {
		r.sql("postgres", `CREATE TABLE `+table+` (t text, u text); INSERT INTO `+table+` VALUES ('a','b'); CREATE INDEX `+table+`_icu ON `+table+` (t COLLATE "en-x-icu")`)
	}
	r.approve()
	r.until("wait", r.step)
	r.sql("postgres", "DROP DATABASE gone")
	r.move(rebuildNew)
	r.sql("postgres", `DROP TABLE dropped; DROP TABLE replaced; CREATE TABLE replaced (t text, u text); CREATE INDEX replaced_icu ON replaced (t COLLATE "en-x-icu");
 ALTER TABLE renamed RENAME TO another; ALTER TABLE col DROP COLUMN t; CREATE UNIQUE INDEX taken_icu ON taken (t COLLATE "en-x-icu"); CREATE VIEW relation_icu AS SELECT 1`)
	row := r.until("done", r.step)
	if strings.Count(row, "not rebuilt") != 7 || !strings.Contains(row, "w_icu true") {
		t.Errorf("%s", row)
	}
	r.sound(true)
	if got := r.sql("postgres", `SELECT string_agg(indexrelid::regclass::text||indisunique||indisvalid, ' ' ORDER BY 1) FROM pg_index WHERE indrelid IN ('replaced'::regclass,'taken'::regclass)`); got != "replaced_icufalsetrue taken_icutruetrue" {
		t.Errorf("the customer's own indexes: %s", got)
	}
	r.holds(false)
	// The page still has their SQL, until he puts each one away.
	missing, err := r.svc().MissingIndexes(t.Context(), "p1", rebuildID)
	if err != nil || len(missing) != 7 {
		t.Fatalf("%d missing: %v", len(missing), err)
	}
	for _, ix := range missing {
		if !strings.HasPrefix(ix["definition"], "CREATE INDEX ") {
			t.Errorf("no SQL: %v", ix)
		}
		if err := r.svc().LeaveIndexOut(t.Context(), "p1", rebuildID, dbaas.IndexName{Database: ix["database"], Name: ix["name"]}); err != nil {
			t.Error(err)
		}
	}
	if missing, err := r.svc().MissingIndexes(t.Context(), "p1", rebuildID); err == nil {
		t.Errorf("still there: %v", missing)
	}
}

// Leave it out: the job ends without the index, removes what is left of it, and keeps one the customer made himself.
func TestImageRebuildLeaveOut(t *testing.T) {
	for _, own := range []bool{false, true} {
		t.Run(map[bool]string{false: "half built", true: "made by hand"}[own], func(t *testing.T) {
			r := newRebuildRig(t)
			const good, bad = `CREATE OR REPLACE FUNCTION f(text) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RETURN $1; END $$;`, `CREATE OR REPLACE FUNCTION f(text) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RAISE EXCEPTION 'no'; END $$;`
			r.sql("postgres", good+`CREATE TABLE x (t text); INSERT INTO x VALUES ('a'); CREATE INDEX x_f ON x (f(t))`)
			r.approve()
			r.until("wait", r.step)
			r.move(rebuildNew)
			r.sql("postgres", bad)
			r.until("create", r.step)
			r.step()
			if n := r.indexes("postgres", "x"); n != "1" {
				t.Fatalf("no half built index: %s", n)
			}
			want := "0"
			if own {
				want = "1"
				r.sql("postgres", good+`DROP INDEX x_f; CREATE INDEX x_f ON x (f(t))`)
			}
			if err := r.svc().LeaveIndexOut(t.Context(), "p1", rebuildID, dbaas.IndexName{Database: "postgres", Name: "public.nothing"}); err == nil {
				t.Error("an index that is not missing was left out")
			}
			name := dbaas.IndexName{Database: "postgres", Name: "public.x_f"}
			r.api.replica = rebuildOld
			var refusal *httpx.HTTPError
			if err := r.svc().LeaveIndexOut(t.Context(), "p1", rebuildID, name); !errors.As(err, &refusal) || refusal.Status != 409 || r.page()["can_leave_index_out"] == true {
				t.Fatalf("leave offered during a rollout: %v", err)
			}
			r.api.replica = ""
			if r.page()["can_leave_index_out"] != true {
				t.Fatal("cannot leave out a failed index after rollout")
			}
			if err := r.svc().LeaveIndexOut(t.Context(), "p1", rebuildID, name); err != nil {
				t.Fatal(err)
			}
			row := r.crash()
			if n := r.indexes("postgres", "x"); !strings.HasPrefix(row, "done") || !strings.Contains(row, "left out") || n != want {
				t.Errorf("%s indexes, want %s: %s", n, want, row)
			}
		})
	}
}

// After a change that was taken back an index is still missing. The next update finds nothing itself: it takes the
// index over, and the earlier job cannot build it on the old image behind its back.
func TestImageRebuildTakesOver(t *testing.T) {
	r := newRebuildRig(t)
	const good = `CREATE OR REPLACE FUNCTION f(text) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RETURN $1; END $$;`
	r.sql("postgres", orders+good+`CREATE INDEX w_icu ON w (f(t) COLLATE "en-x-icu")`)
	r.approve()
	r.until("switch", r.step)
	r.sql("postgres", strings.Replace(good, "RETURN $1", "RAISE EXCEPTION 'no'", 1)+`CREATE UNIQUE INDEX blocks ON w (f(t)) WHERE n < 0`)
	r.until("create", r.step)
	r.step()
	r.sql("postgres", "DROP INDEX blocks; DROP INDEX IF EXISTS w_icu")
	first := r.row()
	if !strings.Contains(first, "w_icu false") {
		t.Fatal(first)
	}
	if err := r.svc().UpdateSystemImage(t.Context(), "p1", rebuildID); err != nil || r.api.applied != nil {
		t.Fatalf("not queued: %v", err)
	}
	r.sql("postgres", good)
	r.until("wait", r.crash)
	r.move(rebuildNew)
	if row := r.until("done", r.step); !strings.Contains(row, "w_icu true") {
		t.Fatal(row)
	}
	var jobs int
	if err := r.db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM durable_job WHERE state IN ('pending','running')`).Scan(&jobs); err != nil || jobs != 0 {
		t.Errorf("%d jobs left, %v", jobs, err)
	}
	if got := r.sql("postgres", `SET enable_seqscan=off; CREATE EXTENSION amcheck; SELECT bt_index_check('w_icu', true); SELECT count(*) FROM w WHERE f(t) COLLATE "en-x-icu" >= ''`); !strings.HasSuffix(got, "197920") {
		t.Errorf("found %s", got)
	}
}

// The customer puts a unique index in the place of his after the yes. Whether or not the database is ready when the
// job starts, the unique one stays, the image is not changed, and the job ends.
func TestImageRebuildSwappedForUnique(t *testing.T) {
	for _, health := range []string{"Healthy", "Progressing"} {
		t.Run(health, func(t *testing.T) {
			r := newRebuildRig(t)
			r.sql("postgres", orders+ordersIndex)
			r.approve()
			r.sql("postgres", `DROP INDEX w_icu; CREATE UNIQUE INDEX w_icu ON w (t COLLATE "en-x-icu")`)
			status := r.api.app["status"].(map[string]any)
			status["health"] = map[string]any{"status": health}
			r.step()
			status["health"] = map[string]any{"status": "Healthy"}
			r.until("done", r.step)
			if r.sql("postgres", "SELECT indisunique AND indisvalid FROM pg_index WHERE indexrelid='w_icu'::regclass") != "t" {
				t.Error("the unique index is gone")
			}
			r.holds(false)
			r.refused("system_image_blocked")
		})
	}
}

// A database that is not ready at the first step keeps the index it has.
func TestImageRebuildNotReadyKeepsTheIndex(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex)
	const oid = "SELECT 'w_icu'::regclass::oid"
	was := r.sql("postgres", oid)
	r.approve()
	r.api.app["status"].(map[string]any)["health"] = map[string]any{"status": "Progressing"}
	r.until("done", r.step)
	if r.sql("postgres", oid) != was {
		t.Error("built again for nothing")
	}
	r.sound(true)
}

// The process dies in the middle of a build.
func TestImageRebuildKilledInBuild(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex)
	r.approve()
	r.until("wait", r.step)
	r.move(rebuildNew)
	r.until("create", r.step)
	go func() { _, _ = r.try("postgres", "BEGIN; SELECT count(*) FROM w; SELECT pg_sleep(8); COMMIT") }()
	time.Sleep(time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	q, _ := r.worker()
	if _, err := q.RunOnce(ctx); err == nil {
		t.Fatal("not killed")
	}
	if r.indexes("postgres", "w") != "1" {
		t.Fatal("killed before the build")
	}
	r.portal(`UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`)
	r.until("done", func() string { time.Sleep(time.Second); return r.step() })
	r.sound(true)
}

// A transaction that is longer than the job waits stops the update, and the index comes back when it ends.
func TestImageRebuildLongTransactionAtDrop(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", orders+ordersIndex)
	r.approve()
	go func() { _, _ = r.try("postgres", "BEGIN; SELECT count(*) FROM w; SELECT pg_sleep(15); COMMIT") }()
	time.Sleep(2 * time.Second)
	if row := r.until("done", func() string { time.Sleep(time.Second); return r.step() }); !strings.Contains(row, "the operation timed out") {
		t.Error(row)
	}
	r.sound(true)
}

// Names and definitions of the customer reach the server as they are, and nothing in them is run.
func TestImageRebuildNames(t *testing.T) {
	r := newRebuildRig(t)
	const db = `we"ird; DROP host=evil dbname=postgres`
	r.sql("postgres", `CREATE DATABASE "we""ird; DROP host=evil dbname=postgres"`)
	r.sql(db, `CREATE EXTENSION pg_trgm; CREATE SCHEMA "S""; DROP TABLE x;--"; CREATE TABLE "S""; DROP TABLE x;--"."T $1 'q"" \ é %s" (id int, "C ""o" text, j jsonb);
INSERT INTO "S""; DROP TABLE x;--"."T $1 'q"" \ é %s" SELECT i, 'v'||i, '{}' FROM generate_series(1,100) i;
CREATE INDEX "I""; SELECT pg_sleep(1);-- \ ' ü" ON "S""; DROP TABLE x;--"."T $1 'q"" \ é %s" USING btree ("C ""o" COLLATE "en-x-icu" text_pattern_ops DESC NULLS LAST, id) INCLUDE (j) WITH (fillfactor=71, deduplicate_items=off) WHERE "C ""o" <> E'a\\''; DROP TABLE x' ;
CREATE INDEX gist_i ON "S""; DROP TABLE x;--"."T $1 'q"" \ é %s" USING gist (upper("C ""o" COLLATE "en-x-icu") gist_trgm_ops(siglen=32));
CREATE INDEX two_i ON "S""; DROP TABLE x;--"."T $1 'q"" \ é %s" (upper("C ""o" COLLATE "en-x-icu"), ("T $1 'q"" \ é %s".*), (id + 1)) WHERE lower("C ""o" COLLATE "en-x-icu") <> '%';
COMMENT ON INDEX "S""; DROP TABLE x;--"."I""; SELECT pg_sleep(1);-- \ ' ü" IS E'it''s \\ "x"; $$ \n next';
CREATE MATERIALIZED VIEW mv AS SELECT 'a'::text AS a; CREATE INDEX mv_i ON mv (a COLLATE "en-x-icu"); CREATE UNLOGGED TABLE un (a text); CREATE INDEX un_i ON un (a COLLATE "en-x-icu")`)
	const all = `SELECT string_agg(concat(pg_get_indexdef(indexrelid),'|',obj_description(indexrelid,'pg_class'),'|',indisvalid,'|',c.reloptions), E'\n' ORDER BY c.relname) FROM pg_index JOIN pg_class c ON c.oid=indexrelid WHERE indexrelid>=16384 AND c.relnamespace <> 'pg_toast'::regnamespace`
	before := r.sql(db, all)
	r.approve()
	r.until("wait", r.step)
	if got := r.sql(db, all); got != "" {
		t.Fatalf("left: %s", got)
	}
	r.move(rebuildNew)
	r.until("done", r.step)
	if after := r.sql(db, all); before != after || strings.Count(after, "\nCREATE") != 4 {
		t.Errorf("before\n%s\nafter\n%s", before, after)
	}
}

// What the planner knows of an expression goes with its index: ANALYZE after the last one of a table brings it back.
func TestImageRebuildStatistics(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", `CREATE FUNCTION g(text) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RETURN split_part($1,'-',1); END $$;
CREATE TABLE s (w text); INSERT INTO s SELECT (i%3)||'-'||i FROM generate_series(1,100000) i; CREATE INDEX s_g ON s (g(w)); CREATE INDEX s_h ON s (g(w||'')); ANALYZE s`)
	const known = "SELECT string_agg(tablename, ' ' ORDER BY tablename) FROM pg_stats WHERE tablename LIKE 's_%' AND n_distinct=3"
	before := r.sql("postgres", known)
	r.approve()
	r.until("wait", r.step)
	r.move(rebuildNew)
	r.until("done", r.step)
	if after := r.sql("postgres", known); before != "s_g s_h" || after != before {
		t.Errorf("statistics before %q, after %q", before, after)
	}
}

// A database with more objects than the check reads is refused with some names, not with an error.
func TestImageRebuildManyBlockers(t *testing.T) {
	r := newRebuildRig(t)
	r.sql("postgres", `CREATE TABLE many (t text COLLATE "en-x-icu"); DO $$ BEGIN FOR i IN 1..1100 LOOP EXECUTE format('CREATE UNIQUE INDEX many_%s ON many (t)', i); END LOOP; END $$`)
	if err := r.svc().UpdateSystemImage(t.Context(), "p1", rebuildID); err == nil || !strings.Contains(err.Error(), "; and more") {
		t.Fatal(err)
	}
}
