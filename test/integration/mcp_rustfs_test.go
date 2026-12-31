//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"io"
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

// TestMCPManagedObjectStorage compares tenant bucket and key operations through REST and MCP.
func TestMCPManagedObjectStorage(t *testing.T) {
	const region = "us-east-1"
	const endpoint = "https://s3.fixture.test"
	const gib = 1 << 30
	const issuer = "https://id.example.test/realms/clients"
	var mu sync.Mutex
	policies := map[string]json.RawMessage{}
	var bucketExists, nonempty, scannerDown, quotaDown bool
	var quota int64
	var policy string
	var policyDown, policyStuck bool
	var failedScannerReads, failedQuotaReads, changedSamples, usersWritten int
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
		case admin + "add-user":
			usersWritten++
		case admin + "set-user-or-group-policy", admin + "remove-user":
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
			if r.URL.Query().Has("policy") {
				switch {
				case policyDown:
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, `<Error><Code>AccessDenied</Code></Error>`)
				case r.Method == http.MethodGet && policy == "":
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `<Error><Code>NoSuchBucketPolicy</Code></Error>`)
				case r.Method == http.MethodGet:
					fmt.Fprint(w, policy)
				case policyStuck: // answers well and changes nothing
				case r.Method == http.MethodPut:
					body, _ := io.ReadAll(r.Body)
					policy = string(body)
				case r.Method == http.MethodDelete:
					policy = ""
				}
				return
			}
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
	checkBucketExists := func(t *testing.T, want bool) {
		t.Helper()
		mu.Lock()
		exists := bucketExists
		mu.Unlock()
		if exists != want {
			t.Fatalf("S3 bucket exists = %t, want %t", exists, want)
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
	rest := func(t *testing.T, method, path, body string, want int) []byte {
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
	tool := func(t *testing.T, name string, args map[string]any, wantError bool) string {
		t.Helper()
		return callBucketMCP(t, router, subject, name, args, wantError)
	}
	refusedByBoth := func(t *testing.T, method, path, body, name string, args map[string]any, status int, reason string) (string, string) {
		t.Helper()
		restBody := rest(t, method, path, body, status)
		toolText := tool(t, name, args, true)
		if !strings.HasPrefix(toolText, fmt.Sprintf("HTTP %d:", status)) || !strings.Contains(strings.ToLower(toolText), reason) {
			t.Fatalf("%s did not report HTTP %d with expected reason %q", name, status, reason)
		}
		return string(restBody), toolText
	}
	const bucketBody = `{"type":"BUCKET","data":{"bucketName":"fixture-bucket"}}`
	const bucketURL = "p1/cloud?serviceId=s3"
	create := map[string]any{"id": "p1", "serviceId": "s3", "bucketName": "fixture-bucket"}
	key := map[string]any{"id": "p1", "serviceId": "s3", "name": "fixture-key"}
	const keyURL = "p1/s3-keys?serviceId=s3"
	const keyBody = `{"name":"fixture-key"}`
	t.Run("unattached location", func(t *testing.T) {
		if strings.Contains(string(rest(t, http.MethodGet, "p2/resource-types", "", 200)), "s3Endpoint") {
			t.Fatal("unattached object storage must not advertise a location")
		}
	})
	t.Run("unattached bucket creation", func(t *testing.T) {
		refusedByBoth(t, http.MethodPost, "p2/cloud?serviceId=s3", bucketBody,
			"create_bucket", map[string]any{"id": "p2", "serviceId": "s3", "bucketName": "fixture-bucket"}, 400, "not attached")
	})
	if _, err := db.C("project").SetByID(ctx, "p2", pgdoc.M{"services": attached}, nil); err != nil {
		t.Fatal(err)
	}
	t.Run("bucket creation before readiness", func(t *testing.T) {
		refusedByBoth(t, http.MethodPost, bucketURL, bucketBody, "create_bucket", create, 503, "not ready")
	})
	t.Run("key creation before readiness", func(t *testing.T) {
		refusedByBoth(t, http.MethodPost, keyURL, keyBody, "create_s3_key", key, 503, "not ready")
	})
	for _, id := range []string{"p1", "p2"} {
		if err := creds.Save(ctx, &cephcred.Credential{ProjectID: id, ServiceID: "s3", RGWUID: "pc-" + id, AccessKey: "pc-" + id, SecretKey: "fixture-tenant"}); err != nil {
			t.Fatal(err)
		}
	}
	checkCreate := func(t *testing.T, body []byte) string {
		t.Helper()
		var response struct{ Data cloud.CloudResource }
		if json.Unmarshal(body, &response) != nil || response.Data.ID == "" {
			t.Fatal("create must return a bucket resource ID")
		}
		if response.Data.ExternalID != "fixture-bucket" {
			t.Error("create must return the expected bucket name")
		}
		if response.Data.Data["quotaBytes"] != float64(gib) {
			t.Error("create must return the full one-GiB project quota")
		}
		return response.Data.ID
	}
	checkList := func(t *testing.T, projectID, wantBucketID string) (restBuckets, mcpBuckets []cloud.CloudResource) {
		t.Helper()
		var m, r struct{ Data []cloud.CloudResource }
		if json.Unmarshal([]byte(tool(t, "list_buckets", map[string]any{"id": projectID}, false)), &m) != nil {
			t.Fatal("decode MCP bucket list")
		}
		if json.Unmarshal(rest(t, http.MethodPost, projectID+"/resource?type=BUCKET&limit=50", "", 200), &r) != nil {
			t.Fatal("decode REST bucket list")
		}
		for _, list := range []struct {
			name string
			rows []cloud.CloudResource
		}{{"REST", r.Data}, {"MCP", m.Data}} {
			if wantBucketID == "" {
				if len(list.rows) != 0 {
					t.Errorf("project %s: %s must list no buckets", projectID, list.name)
				}
			} else if len(list.rows) != 1 || list.rows[0].ID != wantBucketID {
				t.Fatalf("project %s: %s must list exactly the expected bucket", projectID, list.name)
			}
		}
		return r.Data, m.Data
	}
	// Every later case that uses the bucket must have it even when run alone.
	bucketID := checkCreate(t, []byte(tool(t, "create_bucket", create, false)))
	checkBucketExists(t, true)
	deleteURL := "/cloud/" + bucketID + "?type=BUCKET"
	del := map[string]any{"id": "p1", "resourceId": bucketID}
	t.Run("project isolation", func(t *testing.T) {
		checkList(t, "p1", bucketID)
		checkList(t, "p2", "")
		refusedByBoth(t, http.MethodDelete, "p2"+deleteURL, "",
			"delete_bucket", map[string]any{"id": "p2", "resourceId": bucketID}, 404, "not found")
	})
	t.Run("quota limit", func(t *testing.T) {
		const secondBody = `{"type":"BUCKET","data":{"bucketName":"fixture-second"}}`
		refusedByBoth(t, http.MethodPost, bucketURL, secondBody,
			"create_bucket", map[string]any{"id": "p1", "serviceId": "s3", "bucketName": "fixture-second"}, 409, "quota")
	})
	t.Run("nonempty delete refusal", func(t *testing.T) {
		mu.Lock()
		nonempty = true
		mu.Unlock()
		t.Cleanup(func() {
			mu.Lock()
			nonempty = false
			mu.Unlock()
		})
		refusedByBoth(t, http.MethodDelete, "p1"+deleteURL, "", "delete_bucket", del, 409, "not empty")
		checkBucketExists(t, true)
		checkList(t, "p1", bucketID)
	})
	t.Run("bucket usage", func(t *testing.T) {
		es, err := services.Get(ctx, "s3")
		if err != nil || es == nil {
			t.Fatal("read fixture object-store configuration")
		}
		cc, err := es.ObjectClient(ctx, region, "pc-p1", "fixture-tenant", "pc-p1", db)
		if err != nil {
			t.Fatal("create fixture object-store client")
		}
		reconcileAndCheck := func(t *testing.T, failScanner, failQuota bool) {
			t.Helper()
			mu.Lock()
			scannerDown, quotaDown = failScanner, failQuota
			scannerBefore, quotaBefore, changedBefore := failedScannerReads, failedQuotaReads, changedSamples
			mu.Unlock()
			defer func() {
				mu.Lock()
				scannerDown, quotaDown = false, false
				mu.Unlock()
			}()
			if _, err := providers.Reconcile(ctx, providers.NewBucketProvider(cc, region, "p1"), repo, "s3", time.Now().UTC()); err != nil {
				t.Fatal("reconcile fixture bucket usage")
			}
			mu.Lock()
			scannerFailed := failedScannerReads > scannerBefore
			quotaFailed := failedQuotaReads > quotaBefore
			changedServed := changedSamples > changedBefore
			mu.Unlock()
			if failScanner && !scannerFailed {
				t.Error("no scanner 503 was exercised")
			}
			if failQuota && (!quotaFailed || !changedServed) {
				t.Errorf("exercised quota 503 = %t, served changed scanner sample = %t", quotaFailed, changedServed)
			}
			row, err := repo.FindByID(ctx, bucketID)
			if err != nil || row == nil {
				t.Fatalf("read persisted fixture bucket: %v", err)
			}
			checkUsage := func(surface string, data map[string]any) {
				t.Helper()
				for _, field := range []struct {
					name string
					want float64
				}{{"sizeInBytes", 42}, {"objectCount", 1}, {"quotaBytes", gib}} {
					if got, ok := data[field.name].(float64); !ok {
						t.Errorf("%s: %s must be numeric", surface, field.name)
					} else if got != field.want {
						t.Errorf("%s: %s = %v, want %v", surface, field.name, got, field.want)
					}
				}
			}
			checkUsage("DB", row.Data)
			restBuckets, mcpBuckets := checkList(t, "p1", bucketID)
			checkUsage("REST", restBuckets[0].Data)
			checkUsage("MCP", mcpBuckets[0].Data)
		}
		// Seed the healthy sample even when only one outage is selected.
		reconcileAndCheck(t, false, false)
		t.Run("scanner unavailable", func(t *testing.T) {
			reconcileAndCheck(t, true, false)
		})
		t.Run("bucket quota unavailable", func(t *testing.T) {
			reconcileAndCheck(t, false, true)
		})
	})
	t.Run("endpoint advertisement", func(t *testing.T) {
		locations := string(rest(t, http.MethodGet, "p1/resource-types", "", 200))
		if !strings.Contains(locations, `"s3Endpoint":"`+endpoint+`"`) || !strings.Contains(locations, `"region":"`+region+`"`) || strings.Contains(locations, store.URL) {
			t.Error("location must show the data endpoint and signing region only")
		}
		var connection struct {
			Data struct{ S3Endpoint, Region string }
		}
		if json.Unmarshal(rest(t, http.MethodGet, "p1/s3-credentials?serviceId=s3", "", 200), &connection) != nil ||
			connection.Data.S3Endpoint != endpoint || connection.Data.Region != region {
			t.Error("S3 credentials configuration must agree with the dashboard's connection details")
		}
		bucketURLs := rest(t, http.MethodPost, "p1/cloud/"+bucketID+"/action", `{"action":"LIST_APIS"}`, 200)
		if !strings.Contains(string(bucketURLs), `"s3Apis":["`+endpoint+`/fixture-bucket"]`) {
			t.Error("bucket API must advertise a path-style URL at the dashboard's data endpoint")
		}
	})
	t.Run("public access", func(t *testing.T) {
		set := func(doc string, down, stuck bool) {
			mu.Lock()
			policy, policyDown, policyStuck = doc, down, stuck
			mu.Unlock()
		}
		// The policy is read and written over the data endpoint, which has no server in this fixture.
		dataEndpoint := func(url string) {
			if _, err := db.C("externalService").SetByID(ctx, "s3", pgdoc.M{"config.s3Endpoint": url}, nil); err != nil {
				t.Fatal(err)
			}
		}
		dataEndpoint(store.URL)
		t.Cleanup(func() { set("", false, false); dataEndpoint(endpoint) })
		act := func(action string, status int) (public bool, state, answer string) {
			t.Helper()
			body := rest(t, http.MethodPost, "p1/cloud/"+bucketID+"/action", `{"action":"`+action+`"}`, status)
			var out struct {
				Data struct {
					Result bool
					Access struct{ State string }
				}
			}
			if err := json.Unmarshal(body, &out); err != nil {
				t.Fatal(err)
			}
			return out.Data.Result, out.Data.Access.State, string(body)
		}
		const own = `{"Version":"2012-10-17","Statement":[
			{"Sid":"Everybody","Effect":"Allow","Principal":"*","Action":["s3:GetObject"],"Resource":["arn:aws:s3:::fixture-bucket/*"]},
			{"Sid":"Mine","Effect":"Allow","Principal":{"AWS":["pc-p1-app"]},"Action":["s3:GetObject"],"Resource":["arn:aws:s3:::fixture-bucket/*"]}]}`
		if public, state, _ := act("IS_BUCKET_PUBLIC", 200); public || state != "private" {
			t.Fatalf("no policy: %t %q", public, state)
		}
		set(own, false, false)
		if public, state, answer := act("IS_BUCKET_PUBLIC", 200); !public || state != "public" || !strings.Contains(answer, "Everybody") {
			t.Fatalf("a customer's own statement for everybody: %s", answer)
		}
		set(own, false, true)
		if _, _, answer := act("MAKE_BUCKET_PRIVATE", 409); !strings.Contains(answer, "Everybody") {
			t.Fatalf("the refusal must name the statement: %s", answer)
		}
		set(own, false, false)
		if public, state, answer := act("MAKE_BUCKET_PRIVATE", 200); public || state != "private" {
			t.Fatalf("made private: %s", answer)
		}
		mu.Lock()
		left := policy
		mu.Unlock()
		if strings.Contains(left, "Everybody") || !strings.Contains(left, "Mine") {
			t.Fatalf("policy after private: %s", left)
		}
		events := auditRows(t, db, audit.Filter{ProjectID: "p1", ResourceType: cloud.TypeBucket, Action: "CLOUD_RESOURCE_ACTION"}, 1)
		if events[0].ResourceMetadata["verb"] != "MAKE_BUCKET_PRIVATE" {
			t.Fatalf("audit: %+v", events[0])
		}
		if public, _, _ := act("MAKE_BUCKET_PUBLIC", 200); !public {
			t.Fatal("made public")
		}
		// A store that does not say must never read as private.
		set(own, true, false)
		act("IS_BUCKET_PUBLIC", 503)
	})
	setProjectStatus := func(t *testing.T, status string) {
		t.Helper()
		if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": status}, nil); err != nil {
			t.Fatalf("set fixture project status: %v", err)
		}
	}
	t.Run("key issuance and suspended retry", func(t *testing.T) {
		checkKey := func(body, wantName string) string {
			t.Helper()
			var response struct {
				Data struct{ Name, AccessKey, SecretKey string }
			}
			if json.Unmarshal([]byte(body), &response) != nil {
				t.Fatalf("decode %s key response", wantName)
			}
			if response.Data.Name != wantName || response.Data.AccessKey != "pc-p1-"+wantName {
				t.Errorf("key creation must return the named child key for %s", wantName)
			}
			if response.Data.SecretKey == "" {
				t.Fatalf("key creation must return a secret for %s", wantName)
			}
			return response.Data.SecretKey
		}
		mcpSecret := checkKey(tool(t, "create_s3_key", key, false), "fixture-key")
		restSecret := checkKey(string(rest(t, http.MethodPost, keyURL, `{"name":"rest-key"}`, 200)), "rest-key")
		// The name is taken: the store is not asked, so the secret in use stays.
		mu.Lock()
		before := usersWritten
		mu.Unlock()
		refusedByBoth(t, http.MethodPost, keyURL, keyBody, "create_s3_key", key, 409, "fixture-key")
		mu.Lock()
		after := usersWritten
		mu.Unlock()
		if after != before {
			t.Errorf("a refused create wrote %d users at the store", after-before)
		}
		setProjectStatus(t, project.StatusDisabled)
		t.Cleanup(func() { setProjectStatus(t, project.StatusEnabled) })
		restRefusal, mcpRefusal := refusedByBoth(t, http.MethodPost, keyURL, keyBody, "create_s3_key", key, 409, "suspended")
		for _, refusal := range []string{restRefusal, mcpRefusal} {
			if strings.Contains(refusal, mcpSecret) || strings.Contains(refusal, restSecret) {
				t.Fatal("a refused retry must not include a prior key secret")
			}
		}
	})
	t.Run("deletion lifecycle", func(t *testing.T) {
		setProjectStatus(t, project.StatusDisabled)
		refusedByBoth(t, http.MethodPost, bucketURL, bucketBody, "create_bucket", create, 409, "suspended")
		checkList(t, "p1", bucketID)

		var response struct{ Status int }
		if json.Unmarshal([]byte(tool(t, "delete_bucket", del, false)), &response) != nil {
			t.Error("decode MCP delete response")
		} else if response.Status != http.StatusAccepted {
			t.Errorf("MCP delete must report HTTP 202 Accepted, got %d", response.Status)
		}
		checkBucketExists(t, false)
		checkList(t, "p1", "")
		refusedByBoth(t, http.MethodDelete, "p1"+deleteURL, "", "delete_bucket", del, 404, "not found")

		setProjectStatus(t, project.StatusEnabled)
		recreatedID := checkCreate(t, rest(t, http.MethodPost, bucketURL, bucketBody, 200))
		checkBucketExists(t, true)
		checkList(t, "p1", recreatedID)
		rest(t, http.MethodDelete, "p1/cloud/"+recreatedID+"?type=BUCKET", "", 202)
		checkBucketExists(t, false)
		checkList(t, "p1", "")
		auditRows(t, db, audit.Filter{ProjectID: "p1", Action: "CLOUD_RESOURCE_DELETE", Outcome: audit.OutcomeSuccess}, 2)
	})
	// Each event of a key says which key, and holds neither half of its pair.
	t.Run("key events name the key", func(t *testing.T) {
		var made struct {
			Data struct{ ID, AccessKey, SecretKey string }
		}
		if json.Unmarshal(rest(t, http.MethodPost, keyURL, `{"name":"gone-key"}`, 200), &made) != nil || made.Data.ID == "" {
			t.Fatal("decode the key")
		}
		rest(t, http.MethodPost, "p1/s3-keys/"+made.Data.ID+"/rotate?serviceId=s3", "", 200)
		rest(t, http.MethodDelete, "p1/s3-keys/"+made.Data.ID+"?serviceId=s3", "", 202)
		for _, action := range []string{"CLOUD_RESOURCE_CREATE", "CLOUD_RESOURCE_ACTION", "CLOUD_RESOURCE_DELETE"} {
			ev := auditEvents(t, db, pgdoc.M{"action": action, "resourceMetadata.keyId": made.Data.ID})[0]
			if ev.ProjectID != "p1" || ev.ResourceMetadata["name"] != "gone-key" {
				t.Errorf("%s: %+v", action, ev)
			}
			if b, _ := json.Marshal(ev); strings.Contains(string(b), made.Data.AccessKey) || strings.Contains(string(b), made.Data.SecretKey) {
				t.Errorf("%s holds a part of the pair", action)
			}
		}
	})
}
