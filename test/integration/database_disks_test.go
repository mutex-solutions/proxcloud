//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The disks of the databases are read once per provider, land on the rows, and stay there when the page reads the list. A
// read that fails is not known, on the databases of that provider alone, and the read has an end.
func TestDatabaseDisks(t *testing.T) {
	call, kubes, rows := dbRig(t, "platform", "own", "none", "off")
	db := rows.DB()
	ids := map[string][]dbResource{}
	for _, svc := range []string{"platform", "own", "none", "off"} {
		for _, name := range []string{"a", "b"} {
			made := dbCreate(t, call, svc, svc+"-"+name)
			kubes[svc].synced(made.ExternalID)
			kubes[svc].clusters = append(kubes[svc].clusters, dbClusterObject(made.ExternalID))
			ids[svc] = append(ids[svc], made)
		}
	}
	pg := func(svc string, i int) string { return ids[svc][i].ExternalID }

	var asked []string
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.PostFormValue("query")
		asked = append(asked, q)
		value := map[bool]string{true: "91e9", false: "9e9"}[strings.Contains(q, "used_bytes")]
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"volume":"pc-db-p1/%s-1"},"value":[1,%q]}]}}`, pg("own", 0), value)
	}))
	defer prom.Close()
	set := func(id, config string) {
		t.Helper()
		if _, err := db.Pool.Exec(t.Context(), `UPDATE "externalService" SET doc = jsonb_set(doc, '{config}', (doc->'config') || $2::jsonb) WHERE id = $1`, id, config); err != nil {
			t.Fatal(err)
		}
	}
	set("own", `{"metrics":{"source":"prometheus","prometheus":{"url":"`+prom.URL+`"}}}`)
	// A Prometheus beside the platform is not asked: it need not have the figures of the volumes.
	set("platform", `{"platformInstallationId":"i-1","metrics":{"source":"prometheus","prometheus":{"url":"`+prom.URL+`"}}}`)
	if _, err := db.Pool.Exec(t.Context(), `UPDATE "externalService" SET doc = jsonb_set(doc, '{status}', '"DISABLED"') WHERE id = 'off'`); err != nil {
		t.Fatal(err)
	}
	mysql := dbSeed(t, rows, "none", "p1", "pc-d-0000000c", longAgo, map[string]any{"name": "mysql", "engine": "mysql", "replicas": 1, "storage_gib": 10})

	reads, broken := 0, false
	job := syncjob.New(project.NewRepo(db), externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key")), rows, nil).
		WithDbaasFactory(func(es *externalservice.ExternalService) (*dbaas.Service, error) {
			return dbaas.NewWithAPI(kubes[es.ID], es.DbaasConfig(), es.ID), nil
		}).
		WithPlatformVolumes(func(ctx context.Context, installation string) (dbaas.Volumes, error) {
			reads++
			if end, ok := ctx.Deadline(); !ok || time.Until(end) > 20*time.Second || installation != "i-1" {
				t.Errorf("installation %q, the read ends %v (%v)", installation, end, ok)
			}
			if broken {
				return nil, errors.New("the seed does not answer")
			}
			v := dbaas.Volumes{}
			v.Add("pc-db-p1", pg("platform", 0)+"-1", dbaas.VolumeUse{Used: 40 << 30, Free: 60 << 30})
			v.Add("pc-db-p1", pg("platform", 1)+"-1", dbaas.VolumeUse{Used: 100 << 30, Free: 4096})
			return v, nil
		})
	states := func() string { // as the customer's page reads them, after its own refresh from the clusters
		var out []string
		for _, r := range dbList(t, call) {
			d, _ := r.Data.Database["disk"].(map[string]any)
			out = append(out, fmt.Sprint(r.Data.Database["name"], "=", d["state"]))
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	if err := job.RunDatabaseDisks(t.Context()); err != nil {
		t.Fatal(err)
	}
	for svc, kube := range kubes { // all that is read of one provider has an end, and a disabled one is left alone
		if want := svc != "off"; (kube.readFor > 0) != want || kube.readFor > time.Minute {
			t.Errorf("%s: its Clusters were read with %v left", svc, kube.readFor)
		}
	}
	for _, id := range []string{mysql.ID, ids["off"][0].ID} {
		if row, err := rows.FindByID(t.Context(), id); err != nil || row == nil || row.DatabaseDisk != nil {
			t.Errorf("a database that is not covered: %+v, %v", row, err)
		}
	}
	if got, want := states(), "none-a=unknown none-b=unknown off-a=<nil> off-b=<nil> own-a=almost_full own-b=unknown platform-a=ok platform-b=full"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	if reads != 1 || len(asked) != 2 || !strings.Contains(asked[0], `namespace=~"pc-db-.+"`) {
		t.Errorf("%d reads of the platform, %q of Prometheus", reads, asked)
	}
	row, err := rows.FindByID(t.Context(), ids["platform"][1].ID)
	if err != nil || row == nil || row.Type != cloud.TypeDatabaseCluster || row.Data["database"].(map[string]any)["name"] != "platform-b" {
		t.Fatalf("the rest of the row: %+v, %v", row, err)
	}

	// After handover the operator's provider still uses its own Prometheus, not the old installation.
	set("own", `{"platformInstallationId":"i-1","platformReplaced":true}`)
	broken = true
	if err := job.RunDatabaseDisks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := states(), "none-a=unknown none-b=unknown off-a=<nil> off-b=<nil> own-a=almost_full own-b=unknown platform-a=unknown platform-b=unknown"; got != want {
		t.Errorf("a read that fails: %s, want %s", got, want)
	}
	if reads != 2 || len(asked) != 4 {
		t.Errorf("after handover: %d reads of the platform, %d of Prometheus", reads, len(asked))
	}
}

// dbClusterObject is the CloudNativePG Cluster of a database with one instance.
func dbClusterObject(id string) map[string]any {
	return map[string]any{"metadata": map[string]any{"name": id}, "status": map[string]any{
		"instanceNames": []any{id + "-1"}, "currentPrimary": id + "-1", "targetPrimary": id + "-1", "readyInstances": 1.0}}
}

// A reading and a refresh of the row can come in any order. Neither loses the other's news, a reading of the smaller disk
// is not shown for the larger one, and one that nothing follows ends on every answer, also while the cluster is away.
func TestDatabaseDiskReadingAndItsRow(t *testing.T) {
	call, kubes, rows := dbRig(t, "db")
	db, kube := rows.DB(), kubes["db"]
	made := dbCreate(t, call, "db", "a")
	kube.synced(made.ExternalID)
	kube.clusters = []map[string]any{dbClusterObject(made.ExternalID)}
	if _, err := db.Pool.Exec(t.Context(), `UPDATE "externalService" SET doc = jsonb_set(doc, '{config,platformInstallationId}', '"i-1"')`); err != nil {
		t.Fatal(err)
	}
	volume, during := dbaas.VolumeUse{}, func() {}
	noClient := false
	job := syncjob.New(project.NewRepo(db), externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key")), rows, nil).
		WithDbaasFactory(func(es *externalservice.ExternalService) (*dbaas.Service, error) {
			if noClient {
				return nil, errors.New("no client")
			}
			return dbaas.NewWithAPI(kube, es.DbaasConfig(), es.ID), nil
		}).
		WithPlatformVolumes(func(context.Context, string) (dbaas.Volumes, error) {
			v := dbaas.Volumes{}
			v.Add("pc-db-p1", made.ExternalID+"-1", volume)
			during()
			return v, nil
		})
	// A list answers from the rows for two seconds after its last refresh. The read of one database always refreshes.
	refresh := func() {
		t.Helper()
		if code, body := call(http.MethodGet, "/project/p1/cloud/"+made.ID, ""); code != http.StatusOK {
			t.Fatal(code, body)
		}
	}
	read := func(percent int64) {
		t.Helper()
		volume = dbaas.VolumeUse{Used: percent << 26, Free: (100 - percent) << 26}
		if err := job.RunDatabaseDisks(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	const iss, cid = "test-iss", "test-cid"
	router := chi.NewRouter()
	admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, rows, nil, nil, nil, "", iss, cid).Routes(router)
	expect := func(when, state string, size float64) {
		t.Helper()
		refresh()
		operator := func(method, path, _ string) (int, string) {
			req := httptest.NewRequest(method, path, nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin-sub", Issuer: iss, Azp: cid})))
			return w.Code, w.Body.String()
		}
		for _, one := range []struct {
			call         func(method, path, body string) (int, string)
			method, path string
		}{
			{call, http.MethodPost, "/project/p1/resource?type=DATABASE_CLUSTER"}, {call, http.MethodPost, "/project/p1/resource?type=DATABASE_CLUSTER&limit=5"},
			{call, http.MethodGet, "/project/p1/cloud/" + made.ID},
			{operator, http.MethodGet, "/admin/cloud-resource"}, {operator, http.MethodGet, "/admin/cloud-resource?limit=5"}, {operator, http.MethodGet, "/admin/cloud-resource/" + made.ID},
			{operator, http.MethodGet, "/admin/cloud-resource/project/p1"},
		} {
			code, body := one.call(one.method, one.path, "")
			var list struct{ Data []dbResource }
			var single struct{ Data dbResource }
			if json.Unmarshal([]byte(body), &list) != nil {
				_ = json.Unmarshal([]byte(body), &single)
				list.Data = []dbResource{single.Data}
			}
			if code != http.StatusOK || len(list.Data) != 1 || strings.Contains(body, "databaseDisk") {
				t.Fatalf("%s: %s: %d %s", when, one.path, code, body)
			}
			d := list.Data[0].Data.Database
			if disk, _ := d["disk"].(map[string]any); disk["state"] != state || d["storage_gib"] != size {
				t.Errorf("%s: %s: %v of %v GiB, want %s of %v", when, one.path, disk, d["storage_gib"], state, size)
			}
		}
	}
	row := func() *cloud.CloudResource {
		t.Helper()
		r, err := rows.FindByID(t.Context(), made.ID)
		if err != nil || r == nil {
			t.Fatal(r, err)
		}
		return r
	}
	backdate := func(field string, ago time.Duration) {
		t.Helper()
		r := row()
		r.DatabaseDisk[field] = time.Now().Add(-ago).UTC().Format(time.RFC3339)
		if err := rows.SetDatabaseDisk(t.Context(), r, r.DatabaseDisk); err != nil {
			t.Fatal(err)
		}
	}

	read(40)
	expect("a first reading", "ok", 10)

	// A refresh read the row, the job found the disk full, and the refresh writes a new status.
	stale := row()
	read(100)
	now := time.Now().UTC()
	stale.UpdatedAt, stale.Data["database"].(map[string]any)["status"] = &now, "READY"
	if saved, err := rows.UpdateOwn(t.Context(), stale); err != nil || saved == nil {
		t.Fatal(saved, err)
	}
	expect("a refresh over a newer reading", "full", 10)

	// The storage grows while the job waits for the volumes, and the volume follows later.
	during = func() {
		during = func() {}
		kube.change(func() {
			kube.apps[made.ExternalID]["spec"].(map[string]any)["source"].(map[string]any)["helm"].(map[string]any)["valuesObject"].(map[string]any)["storage"].(map[string]any)["sizeGi"] = 20
		})
		refresh()
	}
	read(100)
	expect("a reading that a growth overtook", "unknown", 20)
	read(91)
	expect("the volume has not grown yet", "unknown", 20)
	// An application that goes on writing fails on the smaller volume after the growth too.
	kube.change(func() {
		kube.log = time.Now().UTC().Format(time.RFC3339Nano) + ` {"record":{"sql_state_code":"53100","message":"No space left on device"}}`
	})
	backdate("grown_at", 5*time.Minute)
	read(100)
	expect("a write failed since the growth", "unknown", 20)
	kube.change(func() { kube.log = "" })
	backdate("grown_at", 11*time.Minute)
	read(91)
	expect("it should have by now", "almost_full", 20)
	read(46)
	expect("it has", "ok", 20)

	kube.change(func() { kube.down = true })
	expect("the cluster is away, the reading is young", "ok", 20)
	backdate("read_at", time.Hour)
	expect("an old ok", "unknown", 20)
	kube.change(func() { kube.down = false })
	read(100)
	kube.change(func() { kube.down = true })
	backdate("read_at", time.Hour)
	expect("an old full", "unknown", 20)

	kube.change(func() { kube.down = false })
	read(100)
	noClient = true
	if err := job.RunDatabaseDisks(t.Context()); err != nil {
		t.Fatal(err)
	}
	expect("the client cannot be built", "unknown", 20)
	noClient = false

	// It stops, and goes on before the next reading: the sentence that asks for more storage ends with disk_full.
	phase := func(p string) { kube.change(func() { kube.clusters[0]["status"].(map[string]any)["phase"] = p }) }
	for _, stopped := range []bool{true, false} {
		if stopped {
			phase("Not enough disk space")
			read(100)
		} else {
			phase("Cluster in healthy state")
		}
		refresh()
		d := dbList(t, call)[0].Data.Database
		if disk, _ := d["disk"].(map[string]any); disk["state"] != "full" || disk["message"] != nil || (d["disk_full"] == true) != stopped || (d["status_message"] != nil) != stopped {
			t.Errorf("stopped %v: %v", stopped, d)
		}
	}

	// A growth is noted with the action, also on a database that was never read.
	if _, err := db.Pool.Exec(t.Context(), `UPDATE "cloudResource" SET doc = doc - 'databaseDisk'`); err != nil {
		t.Fatal(err)
	}
	if code, body := call(http.MethodPost, "/project/p1/cloud/"+made.ID+"/action", `{"action":"RESIZE_STORAGE","data":{"storageGiB":40}}`); code != http.StatusOK {
		t.Fatal(code, body)
	}
	if d := row().DatabaseDisk; d["state"] != "unknown" || d["grown_at"] == nil || d["storage_gib"] != 40.0 {
		t.Errorf("after the growth: %v", d)
	}
}

// A MySQL instance has a volume claim but no disk-use readings. A failed read after a warning must clear the row.
type mysqlDisk struct {
	*dbKube
	id, size string
}

func (k *mysqlDisk) ListPods(context.Context, string, string) ([]map[string]any, error) {
	type M = map[string]any
	return []M{{"metadata": M{"name": k.id + "-mysql-0", "labels": M{"app.kubernetes.io/instance": k.id}},
		"spec": M{"containers": []any{M{"name": "mysql"}}, "volumes": []any{M{"persistentVolumeClaim": M{"claimName": "datadir-" + k.id + "-mysql-0"}}}}}}, nil
}

func (k *mysqlDisk) GetCore(_ context.Context, plural, ns, name string) (map[string]any, error) {
	if plural != "persistentvolumeclaims" || ns != "pc-db-p1" || name != "datadir-"+k.id+"-mysql-0" || k.size == "" {
		return nil, errors.New("claim unavailable")
	}
	return map[string]any{"metadata": map[string]any{"name": name}, "status": map[string]any{"phase": "Bound", "capacity": map[string]any{"storage": k.size}}}, nil
}

func TestDatabaseDiskCapacity(t *testing.T) {
	type M = map[string]any
	call, kubes, rows := dbRig(t, "db")
	db := rows.DB()
	made := dbCreate(t, call, "db", "orders")
	kube := &mysqlDisk{kubes["db"], made.ExternalID, "5Gi"}
	kube.synced(kube.id)
	values := kube.apps[kube.id]["spec"].(M)["source"].(M)["helm"].(M)["valuesObject"].(M)
	values["engine"] = "mysql"
	dbList(t, call) // refresh the row from the Application
	now := time.Now().UTC().Truncate(time.Second)
	job := syncjob.New(project.NewRepo(db), externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key")), rows, nil).
		WithDbaasFactory(func(es *externalservice.ExternalService) (*dbaas.Service, error) {
			return dbaas.NewWithAPI(kube, es.DbaasConfig(), es.ID), nil
		})
	read := func(minutesAgo int, want any) {
		t.Helper()
		job.WithNow(func() time.Time { return now.Add(-time.Duration(minutesAgo) * time.Minute) })
		if err := job.RunDatabaseDisks(t.Context()); err != nil {
			t.Fatal(err)
		}
		d := dbList(t, call)[0].Data.Database
		short, _ := d["storage_shortfall"].(M)
		if d["disk"] != nil || d["storage_gib"] != 10.0 || short["actual_gib"] != want {
			t.Fatalf("%d minutes ago: %v", minutesAgo, d)
		}
	}
	read(15, nil)
	read(10, nil)
	read(5, 5.0)
	kube.size = ""
	read(0, nil)
}
