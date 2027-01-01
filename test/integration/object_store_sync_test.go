//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The services sync reads the store a managed-services run registers: its signing region is us-east-1 and its switch sits
// under the site's region key. Nobody opens the bucket in the portal here. A store that is switched off is not read, and a
// Ceph-like row with one key for both is read as before. After a restart of the store its last count from before is no size.
func TestServicesSyncReadsManagedObjectStore(t *testing.T) {
	const gib = 1 << 30
	ctx := t.Context()
	var size, started, counted atomic.Int64 // started: the store says since when it runs, and when it counted the size
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/rustfs/admin/v3/") {
		case "info-canned-policy":
			// "gone" was deleted past the portal: its name stays in the policy, and the sync does not write it.
			fmt.Fprint(w, `{"policy":{"Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::gone","arn:aws:s3:::photos","arn:aws:s3:::photos/*"]}]}}`)
		case "datausageinfo":
			from := ""
			if at := counted.Load(); at > 0 {
				from = fmt.Sprintf(`,"usage_value_state":"certified","usage_certification":{"certified_at":{"secs_since_epoch":%d}}`, at)
			}
			fmt.Fprintf(w, `{"buckets_usage":{"photos":{"size":%d,"objects_count":7%s}}}`, size.Load(), from)
		case "info":
			fmt.Fprintf(w, `{"info":{"servers":[{"state":"online","uptime":%d}]}}`, time.Now().Unix()-started.Load())
		case "quota/photos":
			fmt.Fprint(w, `{"quota":null}`)
		case "quota/gone":
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("the sync only reads: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	t.Cleanup(store.Close)

	db := freshPG(t)
	enc := textcrypt.New("test-key")
	services := externalservice.NewService(externalservice.NewRepo(db), enc)
	repo := cloud.NewRepo(db)
	const subject = "owner"
	mustInsert(t, db, "users", pgdoc.M{"sub": subject, "email": "owner@example.test"})
	mustInsert(t, db, "organization", pgdoc.M{"_id": "org1", "name": "Fixture"})
	mustInsert(t, db, "organization_members", pgdoc.M{"organizationId": "org1", "sub": subject, "roles": []string{"OWNER"}})
	body := platformlife.ObjectStoreProviderBody(nil, platformlife.RenderInput{ID: "pi-1", Name: "Lab", Region: "sg1"},
		&platformlife.ObjectStoreSpec{Host: "s3.example.test"}, "root", "root-secret")
	cfg := body["config"].(map[string]any)
	cfg["adminApiUrl"] = store.URL
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "s3", "name": body["name"], "type": body["type"], "status": body["status"], "config": cfg,
		"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("root"), "adminSecretKey": enc.Encrypt("root-secret")}})
	mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "status": project.StatusEnabled, "organizationId": "org1",
		"memberships": []pgdoc.M{{"sub": subject, "role": project.RoleOwner}},
		// The binding as the attach writes it: the provider's signing region.
		"services": []pgdoc.M{{"serviceId": "s3", "provider": "rustfs", "region": "us-east-1"}}})
	made, err := repo.Insert(ctx, &cloud.CloudResource{Type: cloud.TypeBucket, ExternalID: "photos", Region: "us-east-1", ProjectID: "p1", ServiceID: "s3",
		Data: map[string]any{"bucketName": "photos", "sizeInBytes": 0, "objectCount": 0}})
	if err != nil {
		t.Fatal(err)
	}
	job := syncjob.New(project.NewRepo(db), services, repo, slog.Default())
	syncTo := func(what string, stored, want int64) {
		t.Helper()
		size.Store(stored)
		if _, err := job.Run(ctx); err != nil {
			t.Fatal(err)
		}
		row, err := repo.FindByID(ctx, made.ID)
		if err != nil || row == nil {
			t.Fatalf("%s: read the bucket's row: %v", what, err)
		}
		if row.CreatedAt == nil {
			t.Errorf("%s: sync did not repair the old row's missing creation date", what)
		}
		if got, _ := row.Data["sizeInBytes"].(float64); got != float64(want) || row.Region != "us-east-1" {
			t.Errorf("%s: %v bytes in region %q, want %d in us-east-1", what, row.Data["sizeInBytes"], row.Region, want)
		}
	}
	configure := func(c pgdoc.M) {
		t.Helper()
		if _, err := db.C("externalService").SetByID(ctx, "s3", c, nil); err != nil {
			t.Fatal(err)
		}
	}
	syncTo("as the run registers it", 5*gib, 5*gib)
	firstPast := func() map[string]any {
		t.Helper()
		row, err := repo.FindByID(ctx, made.ID)
		if err != nil || row == nil {
			t.Fatal(err)
		}
		past, _ := row.Data["pastUsage"].([]any)
		if len(past) == 0 {
			t.Fatal("no pastUsage: the hours before the first sync would be billed at the size it found")
		}
		return past[0].(map[string]any)
	}
	since := firstPast()
	if at, err := time.Parse(time.RFC3339, since["until"].(string)); err != nil || time.Since(at) > time.Minute || since["sizeInBytes"] != 0.0 {
		t.Errorf("pastUsage %v, want size 0 until the sync that first saw data", since)
	}
	configure(pgdoc.M{"config.notOffered": []string{"object-store"}})
	syncTo("after an upload with new buckets off", 9*gib, 9*gib)
	if got := firstPast(); !reflect.DeepEqual(got, since) {
		t.Errorf("pastUsage starts with %v, want %v", got, since)
	}
	now := time.Now().Unix()
	started.Store(now - 600)
	counted.Store(now - 3600)
	syncTo("the store restarted and has not counted again", 20*gib, 9*gib)
	counted.Store(now - 60)
	syncTo("counted again", 10*gib, 10*gib)
	syncTo("counted after a delete", 9*gib, 9*gib)

	h := project.NewHandler(project.NewService(project.NewRepo(db), org.NewRepo(db), billing.NewRepo(db), user.NewRepo(db), nil),
		project.NewPolicy(org.NewPolicy(org.NewRepo(db))), org.NewService(org.NewRepo(db), billing.NewRepo(db), nil), user.NewRepo(db),
		audit.NewService(audit.NewRepo(db), slog.Default()), billing.NewRepo(db), repo, services, nil, nil, "")
	router := chi.NewRouter()
	router.Route("/api/v1", h.Routes)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/project/p1/resource-types", nil)
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: subject, Issuer: "https://id.example.test/realms/clients"}))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	var locations struct {
		Data []struct{ Region, S3Endpoint, S3Region string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &locations); err != nil || w.Code != http.StatusOK || len(locations.Data) != 1 {
		t.Fatalf("resource-types: HTTP %d %s (%v)", w.Code, w.Body, err)
	}
	if l := locations.Data[0]; l.Region != "sg1" || l.S3Endpoint != "https://s3.example.test" || l.S3Region != "us-east-1" {
		t.Errorf("location %+v, want sg1 with the endpoint and the signing region us-east-1", l)
	}

	configure(pgdoc.M{"status": externalservice.StatusDisabled})
	syncTo("the provider disabled, its switch still on", 20*gib, 9*gib)
	configure(pgdoc.M{"status": body["status"]})
	configure(pgdoc.M{"config.services": pgdoc.M{"object-store": pgdoc.M{"sg1": false}}})
	syncTo("switched off", 20*gib, 9*gib)
	configure(pgdoc.M{"config.regions": nil, "config.services": pgdoc.M{"object-store": pgdoc.M{"us-east-1": true}}})
	syncTo("one key for both", 11*gib, 11*gib)
	configure(pgdoc.M{"status": externalservice.StatusDisabled})
	syncTo("one key for both, the provider disabled: read as before", 12*gib, 12*gib)
	configure(pgdoc.M{"status": body["status"]})
	configure(pgdoc.M{"config.services": pgdoc.M{"object-store": pgdoc.M{"us-east-1": false}}})
	syncTo("one key for both, switched off", 20*gib, 12*gib)
}

// /datausageinfo is store-wide. Never pair a later project's new read with an old start time,
// or use a count recorded after the shared read to approve it.
func TestRustFSOneSnapshotPerSync(t *testing.T) {
	ctx, db := t.Context(), freshPG(t)
	repo := cloud.NewRepo(db)
	now := time.Now().UTC()
	// Two projects share a provider. A third reaches the same store through another provider.
	names := []string{"first", "second", "third"}
	for _, name := range names {
		serviceID := "s3"
		if name == "third" {
			serviceID = "alias"
		}
		mustInsert(t, db, "project", pgdoc.M{"_id": name, "status": project.StatusEnabled,
			"services": []pgdoc.M{{"serviceId": serviceID, "provider": "rustfs", "region": "us-east-1"}}})
		mustInsert(t, db, "cloudResource", pgdoc.M{"_id": name, "projectId": name, "serviceId": serviceID, "type": cloud.TypeBucket, "externalId": name,
			"createdAt": now, "data": pgdoc.M{"bucketName": name, "sizeInBytes": 0, "usageCountedAt": now.Unix() - 3600}})
	}
	var pass, snapshots, starts, quotas atomic.Int32
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", now.Format(http.TimeFormat))
		if n := pass.Load(); n == 4 || n == 7 { // the store refuses the admin key
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch strings.TrimPrefix(r.URL.Path, "/rustfs/admin/v3/") {
		case "info-canned-policy":
			for _, name := range names {
				if strings.HasSuffix(r.URL.Query().Get("name"), name) {
					fmt.Fprintf(w, `{"policy":{"Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::%s"]}]}}`, name)
					return
				}
			}
			t.Error("unknown project")
		case "datausageinfo":
			snapshots.Add(1)
			fmt.Fprint(w, `{"buckets_usage":{"first":{"size":30,"usage_value_state":"observed"},"second":{"size":40,"usage_value_state":"observed"},"third":{"size":50,"usage_value_state":"observed"}}}`)
		case "info":
			if starts.Add(1) == 1 && pass.Load() == 1 {
				for _, name := range names {
					// A concurrent refresh, without changing updatedAt, for all three projects.
					if _, err := db.C("cloudResource").SetByID(ctx, name, pgdoc.M{"data.sizeInBytes": 10, "data.usageCountedAt": now.Unix() - 60}, nil); err != nil {
						t.Error(err)
					}
				}
			}
			if pass.Load() == 2 || pass.Load() == 3 {
				<-r.Context().Done()
				return
			}
			fmt.Fprint(w, `{"info":{"servers":[{"state":"online","uptime":600}]}}`)
		case "quota/first", "quota/second", "quota/third":
			quotas.Add(1)
			fmt.Fprint(w, `{"quota":null}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	t.Cleanup(store.Close)
	enc := textcrypt.New("test-key")
	body := platformlife.ObjectStoreProviderBody(nil, platformlife.RenderInput{ID: "pi-1", Name: "Store", Region: "sg1"},
		&platformlife.ObjectStoreSpec{Host: "s3.example.test"}, "root", "root-secret")
	cfg := body["config"].(map[string]any)
	cfg["adminApiUrl"] = store.URL
	for _, id := range []string{"s3", "alias"} {
		mustInsert(t, db, "externalService", pgdoc.M{"_id": id, "name": id, "type": body["type"], "status": body["status"], "config": cfg,
			"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("root"), "adminSecretKey": enc.Encrypt("root-secret")}})
	}
	services := externalservice.NewService(externalservice.NewRepo(db), enc)
	job := syncjob.New(project.NewRepo(db), services, repo, nil)
	read, unread := [3]float64{30, 40, 50}, [3]float64{10, 10, 10}
	const slow, refused = "did not answer in time", "it answers /info-canned-policy with HTTP 403"
	var since time.Time // of the outage
	for i, c := range []struct {
		name   string
		sizes  [3]float64
		reads  [3]int32 // of the sizes, the start and the quotas
		off    bool     // the providers' switch for object storage
		alone  bool     // no project uses the store
		reason string
	}{
		{name: "the rows are newer", sizes: unread, reads: [3]int32{1, 1, 3}},
		{name: "no start", sizes: unread, reads: [3]int32{1, 1, 3}, reason: slow},
		{name: "no start again", sizes: unread, reads: [3]int32{1, 1, 3}, reason: slow},
		{name: "every call refused", sizes: unread, reason: refused},
		{name: "not asked", sizes: unread, off: true, reason: refused},
		{name: "read", sizes: read, reads: [3]int32{1, 1, 3}},
		{name: "every call refused, from the start", sizes: read, reason: refused},
		{name: "used by no project", sizes: read, alone: true},
	} {
		pass.Store(int32(i + 1))
		for _, id := range []string{"s3", "alias"} {
			if _, err := db.C("externalService").SetByID(ctx, id, pgdoc.M{"config.services": pgdoc.M{"object-store": pgdoc.M{"sg1": !c.off}}}, nil); err != nil {
				t.Fatal(err)
			}
		}
		if c.alone {
			for _, name := range names {
				if _, err := db.C("project").SetByID(ctx, name, pgdoc.M{"services": []pgdoc.M{}}, nil); err != nil {
					t.Fatal(err)
				}
			}
		}
		began := time.Now().Add(-time.Second)
		run, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := job.Run(run)
		cancel()
		if reads := [3]int32{snapshots.Swap(0), starts.Swap(0), quotas.Swap(0)}; err != nil || reads != c.reads {
			t.Errorf("%s: %v, reads of the sizes, the start and the quotas %v, want %v", c.name, err, reads, c.reads)
		}
		for j, name := range names {
			row, err := repo.FindByID(ctx, name)
			if err != nil || row == nil || row.Data["sizeInBytes"] != c.sizes[j] {
				t.Errorf("%s: %s got %v, %v, want %v bytes", c.name, name, row, err, c.sizes[j])
			}
		}
		// The provider says that the store gives no sizes, since the first sync that missed them, until a sync has them again.
		for _, id := range []string{"s3", "alias"} {
			es, err := services.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			got, has := es.BucketSizes(), es.Config["bucketSizes"] != nil
			if c.reason == "" {
				since = time.Time{}
			} else if since.IsZero() {
				if since = got.Since; since.Before(began) {
					t.Errorf("%s: %s since %v, before the sync that found it", c.name, id, since)
				}
			}
			if has != (c.reason != "") || !strings.Contains(got.Reason, c.reason) || has && (got.Since.Sub(since).Abs() > time.Second || got.At.Before(got.Since)) {
				t.Errorf("%s: %s says %+v, want %q since %v", c.name, id, got, c.reason, since)
			}
		}
	}
}
