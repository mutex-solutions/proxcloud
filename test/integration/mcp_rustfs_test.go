//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestMCPManagedObjectStorage(t *testing.T) {
	const region = "us-east-1"
	const endpoint = "https://s3.fixture.test"
	const gib = 1 << 30
	const issuer = "https://id.example.test/realms/clients"
	var mu sync.Mutex
	policies := map[string]json.RawMessage{}
	var bucketExists, nonempty, scannerDown, quotaDown bool
	var quota int64
	var failedScannerReads, failedQuotaReads, changedSamples int
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		const admin = "/rustfs/admin/v3/"
		path := r.URL.Path
		switch path {
		case admin + "info-canned-policy":
			if policy := policies[r.URL.Query().Get("name")]; policy != nil {
				fmt.Fprintf(w, `{"policy":%s}`, policy)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case admin + "list-canned-policies":
			_ = json.NewEncoder(w).Encode(policies)
		case admin + "add-canned-policy":
			var policy json.RawMessage
			if json.NewDecoder(r.Body).Decode(&policy) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			policies[r.URL.Query().Get("name")] = policy
		case admin + "set-user-or-group-policy", admin + "add-user":
			w.WriteHeader(http.StatusOK)
		case admin + "datausageinfo":
			if scannerDown {
				failedScannerReads++
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if quotaDown {
				changedSamples++
				fmt.Fprint(w, `{"buckets_usage":{"fixture-bucket":{"size":84,"objects_count":2}}}`)
				return
			}
			fmt.Fprint(w, `{"buckets_usage":{"fixture-bucket":{"size":42,"objects_count":1}}}`)
		case admin + "quota/fixture-bucket":
			if !bucketExists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method == http.MethodPut {
				var req struct {
					Quota int64  `json:"quota"`
					Type  string `json:"quota_type"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || req.Type != "HARD" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				quota = req.Quota
				return
			}
			if quotaDown {
				failedQuotaReads++
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintf(w, `{"quota":%d}`, quota)
		case "/fixture-bucket":
			switch r.Method {
			case http.MethodHead:
				if !bucketExists {
					w.WriteHeader(http.StatusNotFound)
				}
			case http.MethodPut:
				auth := r.Header.Get("Authorization")
				if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") || !strings.Contains(auth, "/"+region+"/s3/aws4_request") {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				bucketExists = true
			case http.MethodDelete:
				if !bucketExists {
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `<Error><Code>NoSuchBucket</Code></Error>`)
					return
				}
				if nonempty {
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, `<Error><Code>BucketNotEmpty</Code></Error>`)
					return
				}
				bucketExists = false
				quota = 0
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		default:
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	t.Cleanup(store.Close)
	checkBucketExists := func(after string, want bool) {
		t.Helper()
		mu.Lock()
		exists := bucketExists
		mu.Unlock()
		if exists != want {
			t.Fatalf("after %s: S3 bucket exists = %t, want %t", after, exists, want)
		}
	}
	db := freshPG(t)
	ctx := t.Context()
	enc := textcrypt.New("test-key")
	creds := cephcred.New(db, enc)
	repo := cloud.NewRepo(db)
	orgs, bills, users := org.NewRepo(db), billing.NewRepo(db), user.NewRepo(db)
	projects := project.NewService(project.NewRepo(db), orgs, bills, users, nil)
	services := externalservice.NewService(externalservice.NewRepo(db), enc)
	const subject = "fixture-owner"
	mustInsert(t, db, "users", pgdoc.M{"sub": subject, "email": "owner@example.test"})
	mustInsert(t, db, "organization", pgdoc.M{"_id": "org1", "name": "Fixture"})
	mustInsert(t, db, "organization_members", pgdoc.M{"organizationId": "org1", "sub": subject, "roles": []string{"OWNER"}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "s3", "name": "Managed S3", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "rustfs", "region": region, "s3Endpoint": endpoint, "adminApiUrl": store.URL,
			"defaultQuotaGiB": 1, "services": pgdoc.M{"object-store": pgdoc.M{region: true}}},
		"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("fixture-admin"), "adminSecretKey": enc.Encrypt("fixture-admin-only")}})
	attached := []pgdoc.M{{"serviceId": "s3", "provider": "rustfs", "region": region}}
	for _, id := range []string{"p1", "p2"} {
		var bindings []pgdoc.M
		if id == "p1" {
			bindings = attached
		}
		mustInsert(t, db, "project", pgdoc.M{"_id": id, "status": project.StatusEnabled, "organizationId": "org1",
			"memberships": []pgdoc.M{{"sub": subject, "role": project.RoleOwner}},
			"services":    bindings})
	}
	h := project.NewHandler(projects, project.NewPolicy(org.NewPolicy(orgs)), org.NewService(orgs, bills, nil), users,
		audit.NewService(audit.NewRepo(db), slog.Default()), bills, repo, services, nil, nil, "")
	h.SetCephCreds(creds, cephcred.NewKeyRepo(db, enc))
	router := chi.NewRouter()
	router.Route("/api/v1", h.Routes)
	agent := mcp.New(slog.Default(), nil, issuer, "https://id.example.test/realms/master", "https://api.example.test")
	agent.SetRoot(router)
	agent.Routes(router)
	rest := func(method, path, body string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v1/project/"+path, strings.NewReader(body))
		r = r.WithContext(httpx.WithRC(r.Context(), &httpx.RequestContext{Sub: subject, Issuer: issuer}))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: HTTP %d, want %d", method, path, w.Code, want)
		}
		return w.Body.Bytes()
	}
	tool := func(name string, args map[string]any, wantError bool) string {
		t.Helper()
		return callBucketMCP(t, router, subject, name, args, wantError)
	}
	checkRefusal := func(name string, args map[string]any, status int, message string) string {
		t.Helper()
		got := tool(name, args, true)
		if !strings.HasPrefix(got, fmt.Sprintf("HTTP %d:", status)) || !strings.Contains(strings.ToLower(got), message) {
			t.Fatalf("%s did not report HTTP %d with expected reason", name, status)
		}
		return got
	}
	const bucketBody = `{"type":"BUCKET","data":{"bucketName":"fixture-bucket"}}`
	create := map[string]any{"id": "p1", "serviceId": "s3", "bucketName": "fixture-bucket"}
	key := map[string]any{"id": "p1", "serviceId": "s3", "name": "fixture-key"}
	const keyURL = "p1/s3-keys?serviceId=s3"
	const keyBody = `{"name":"fixture-key"}`
	const locationsRoute = "/resource-types"
	if strings.Contains(string(rest(http.MethodGet, "p2"+locationsRoute, "", 200)), "s3Endpoint") {
		t.Fatal("unattached object storage must not advertise a location")
	}
	rest(http.MethodPost, "p2/cloud?serviceId=s3", bucketBody, 400)
	checkRefusal("create_bucket", map[string]any{"id": "p2", "serviceId": "s3", "bucketName": "fixture-bucket"}, 400, "not attached")
	if _, err := db.C("project").SetByID(ctx, "p2", pgdoc.M{"services": attached}, nil); err != nil {
		t.Fatal(err)
	}
	rest(http.MethodPost, "p1/cloud?serviceId=s3", bucketBody, 503)
	checkRefusal("create_bucket", create, 503, "not ready")
	rest(http.MethodPost, keyURL, keyBody, 503)
	checkRefusal("create_s3_key", key, 503, "not ready")
	for _, id := range []string{"p1", "p2"} {
		if err := creds.Save(ctx, &cephcred.Credential{ProjectID: id, ServiceID: "s3", RGWUID: "pc-" + id, AccessKey: "pc-" + id, SecretKey: "fixture-tenant"}); err != nil {
			t.Fatal(err)
		}
	}
	var made struct{ Data cloud.CloudResource }
	if json.Unmarshal([]byte(tool("create_bucket", create, false)), &made) != nil || made.Data.ID == "" ||
		made.Data.ExternalID != "fixture-bucket" || made.Data.Data["quotaBytes"] != float64(gib) {
		t.Fatal("create must return the bucket row and the full one-GiB project quota")
	}
	checkBucketExists("MCP create", true)
	checkList := func(id string, count int) (restBuckets, mcpBuckets []cloud.CloudResource) {
		t.Helper()
		var m, r struct{ Data []cloud.CloudResource }
		if json.Unmarshal([]byte(tool("list_buckets", map[string]any{"id": id}, false)), &m) != nil ||
			json.Unmarshal(rest(http.MethodPost, id+"/resource?type=BUCKET&limit=50", "", 200), &r) != nil ||
			len(m.Data) != count || len(r.Data) != count || count == 1 && (m.Data[0].ID != made.Data.ID || r.Data[0].ID != made.Data.ID) {
			t.Fatalf("project %s: REST and MCP must list the same %d bucket(s)", id, count)
		}
		return r.Data, m.Data
	}
	checkList("p1", 1)
	checkList("p2", 0)
	deleteURL := "/cloud/" + made.Data.ID + "?type=BUCKET"
	del := map[string]any{"id": "p1", "resourceId": made.Data.ID}
	rest(http.MethodDelete, "p2"+deleteURL, "", 404)
	checkRefusal("delete_bucket", map[string]any{"id": "p2", "resourceId": made.Data.ID}, 404, "not found")
	const secondBody = `{"type":"BUCKET","data":{"bucketName":"fixture-second"}}`
	rest(http.MethodPost, "p1/cloud?serviceId=s3", secondBody, 409)
	checkRefusal("create_bucket", map[string]any{"id": "p1", "serviceId": "s3", "bucketName": "fixture-second"}, 409, "quota")
	mu.Lock()
	nonempty = true
	mu.Unlock()
	rest(http.MethodDelete, "p1"+deleteURL, "", 409)
	checkRefusal("delete_bucket", del, 409, "not empty")
	checkBucketExists("nonempty delete refusals", true)
	checkList("p1", 1)
	es, err := services.Get(ctx, "s3")
	if err != nil || es == nil {
		t.Fatal("read fixture object-store configuration")
	}
	cc, err := es.ObjectClient(ctx, region, "pc-p1", "fixture-tenant", "pc-p1")
	if err != nil {
		t.Fatal("create fixture object-store client")
	}
	for _, phase := range []string{"healthy", "scanner unavailable", "bucket quota unavailable"} {
		mu.Lock()
		scannerDown = phase == "scanner unavailable"
		quotaDown = phase == "bucket quota unavailable"
		scannerBefore, quotaBefore, changedBefore := failedScannerReads, failedQuotaReads, changedSamples
		mu.Unlock()
		if _, err := providers.Reconcile(ctx, providers.NewBucketProvider(cc, region, "p1"), repo, "s3", time.Now().UTC()); err != nil {
			t.Fatalf("reconcile (%s): %v", phase, err)
		}
		mu.Lock()
		scannerFailed := failedScannerReads > scannerBefore
		quotaFailed := failedQuotaReads > quotaBefore
		changedServed := changedSamples > changedBefore
		mu.Unlock()
		if scannerDown && !scannerFailed {
			t.Fatal("scanner outage: no scanner 503 was exercised")
		}
		if quotaDown && (!quotaFailed || !changedServed) {
			t.Fatalf("quota outage: exercised quota 503 = %t, served changed scanner sample = %t", quotaFailed, changedServed)
		}
		row, err := repo.FindByID(ctx, made.Data.ID)
		if err != nil || row == nil {
			t.Fatalf("%s: read persisted bucket: %v", phase, err)
		}
		restBuckets, mcpBuckets := checkList("p1", 1)
		checkUsage := func(surface string, data map[string]any) {
			t.Helper()
			for _, field := range []struct {
				name string
				want float64
			}{{"sizeInBytes", 42}, {"objectCount", 1}, {"quotaBytes", gib}} {
				if got := data[field.name]; got != field.want {
					t.Errorf("%s %s: %s = %v, want %v", phase, surface, field.name, got, field.want)
				}
			}
		}
		checkUsage("DB", row.Data)
		checkUsage("REST", restBuckets[0].Data)
		checkUsage("MCP", mcpBuckets[0].Data)
	}
	mu.Lock()
	quotaDown = false
	mu.Unlock()
	locations := string(rest(http.MethodGet, "p1"+locationsRoute, "", 200))
	if !strings.Contains(locations, `"s3Endpoint":"`+endpoint+`"`) || !strings.Contains(locations, `"region":"`+region+`"`) || strings.Contains(locations, store.URL) {
		t.Fatal("location must show the data endpoint and signing region only")
	}
	var connection struct {
		Data struct{ S3Endpoint, Region string }
	}
	if json.Unmarshal(rest(http.MethodGet, "p1/s3-credentials?serviceId=s3", "", 200), &connection) != nil ||
		connection.Data.S3Endpoint != endpoint || connection.Data.Region != region {
		t.Fatal("S3 credentials configuration must agree with the dashboard's connection details")
	}
	bucketURLs := rest(http.MethodPost, "p1/cloud/"+made.Data.ID+"/action", `{"action":"LIST_APIS"}`, 200)
	if !strings.Contains(string(bucketURLs), `"s3Apis":["`+endpoint+`/fixture-bucket"]`) {
		t.Fatal("bucket API must advertise a path-style URL at the dashboard's data endpoint")
	}
	var mcpKey, restKey struct {
		Data struct{ Name, AccessKey, SecretKey string }
	}
	if json.Unmarshal([]byte(tool("create_s3_key", key, false)), &mcpKey) != nil ||
		json.Unmarshal(rest(http.MethodPost, keyURL, `{"name":"rest-key"}`, 200), &restKey) != nil ||
		mcpKey.Data.Name != "fixture-key" || mcpKey.Data.AccessKey != "pc-p1-fixture-key" || mcpKey.Data.SecretKey == "" ||
		restKey.Data.Name != "rest-key" || restKey.Data.AccessKey != "pc-p1-rest-key" || restKey.Data.SecretKey == "" {
		t.Fatal("successful key creation through both surfaces must return the named child key and a secret")
	}
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	rest(http.MethodPost, "p1/cloud?serviceId=s3", bucketBody, 409)
	checkRefusal("create_bucket", create, 409, "suspended")
	restRefusal := rest(http.MethodPost, keyURL, keyBody, 409)
	mcpRefusal := checkRefusal("create_s3_key", key, 409, "suspended")
	for _, refusal := range []string{string(restRefusal), mcpRefusal} {
		if strings.Contains(refusal, mcpKey.Data.SecretKey) || strings.Contains(refusal, restKey.Data.SecretKey) {
			t.Fatal("a refused retry must not include a prior key secret")
		}
	}
	checkList("p1", 1)
	mu.Lock()
	nonempty = false
	mu.Unlock()
	_ = tool("delete_bucket", del, false)
	checkBucketExists("MCP delete", false)
	checkList("p1", 0)
	rest(http.MethodDelete, "p1"+deleteURL, "", 404)
	checkRefusal("delete_bucket", del, 404, "not found")
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": project.StatusEnabled}, nil); err != nil {
		t.Fatal(err)
	}
	var recreated struct{ Data cloud.CloudResource }
	if json.Unmarshal(rest(http.MethodPost, "p1/cloud?serviceId=s3", bucketBody, 200), &recreated) != nil ||
		recreated.Data.ID == "" || recreated.Data.ExternalID != "fixture-bucket" || recreated.Data.Data["quotaBytes"] != float64(gib) {
		t.Fatal("REST create must return the same bucket shape and quota after the first bucket is deleted")
	}
	made = recreated
	checkBucketExists("REST create", true)
	checkList("p1", 1)
	rest(http.MethodDelete, "p1/cloud/"+made.Data.ID+"?type=BUCKET", "", 202)
	checkBucketExists("REST delete", false)
	checkList("p1", 0)
	auditRows(t, db, audit.Filter{ProjectID: "p1", Action: "CLOUD_RESOURCE_DELETE", Outcome: audit.OutcomeSuccess}, 2)
}
