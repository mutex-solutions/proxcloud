//go:build integration

package project

import (
	"bufio"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The object routes of a bucket: a delete takes what it names and nothing else, no object call works without a name, and
// an upload may take as long as it needs while its sender still sends.
func TestBucketObjectRoutes(t *testing.T) {
	ctx := t.Context()
	db, _ := serverJobDB(ctx, t, map[string]int{"p1": 5})
	was := uploadStall
	uploadStall = 700 * time.Millisecond
	t.Cleanup(func() { uploadStall = was })

	var mu sync.Mutex
	objects := map[string]int{}
	names := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := []string{}
		for k := range objects {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	size := func(name string) int {
		mu.Lock()
		defer mu.Unlock()
		return objects[name]
	}
	var broken atomic.Bool
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, object := strings.CutPrefix(r.URL.Path, "/b1/")
		switch {
		case broken.Load():
			w.WriteHeader(http.StatusForbidden)
			if r.Method == http.MethodGet { // a HEAD or an empty answer has no code
				_, _ = io.WriteString(w, "<Error><Code>InvalidAccessKeyId</Code></Error>")
			}
		case r.Method == http.MethodHead && object && slices.Contains(names(), key): // the headers a change of metadata keeps
		case r.Header.Get("X-Amz-Copy-Source") != "":
			_, _ = io.WriteString(w, "<CopyObjectResult><ETag>x</ETag></CopyObjectResult>")
		case r.Method == http.MethodPut && object && key != "":
			b, err := io.ReadAll(r.Body)
			if err != nil {
				return
			}
			mu.Lock()
			objects[key] = len(b)
			mu.Unlock()
		case r.Method == http.MethodDelete && object && key != "":
			mu.Lock()
			delete(objects, key)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Query().Get("list-type") == "2":
			type entry struct{ Key string }
			var out struct {
				XMLName  xml.Name `xml:"ListBucketResult"`
				Contents []entry
			}
			for _, k := range names() {
				if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
					out.Contents = append(out.Contents, entry{k})
				}
			}
			_ = xml.NewEncoder(w).Encode(out)
		default: // the usage read after a write: best effort
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer store.Close()

	enc := textcrypt.New("test-key")
	creds := cephcred.New(db, enc)
	if err := creds.Save(ctx, &cephcred.Credential{ProjectID: "p1", ServiceID: "s3", RGWUID: "pc-p1", AccessKey: "pc-p1", SecretKey: "tenant-secret"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("externalService").InsertOne(ctx, pgdoc.M{
		"_id": "s3", "name": "S3", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "rustfs", "region": "r1", "s3Endpoint": store.URL, "adminApiUrl": store.URL},
		"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("admin"), "adminSecretKey": enc.Encrypt("admin-secret")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": StatusEnabled,
		"services": []pgdoc.M{{"serviceId": "s3", "provider": "rustfs", "region": "r1"}}}, nil); err != nil {
		t.Fatal(err)
	}
	h := &Handler{cloud: cloud.NewRepo(db), esSvc: externalservice.NewService(externalservice.NewRepo(db), enc), cephCreds: creds,
		downloads: cloud.NewDownloadRepo(db), audit: audit.NewService(audit.NewRepo(db), nil)}
	powerReadHandler(t, ctx, db, h)
	row, err := h.cloud.Insert(ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "s3", Region: "r1", Type: cloud.TypeBucket,
		ExternalID: "b1", Data: map[string]any{"bucketName": "b1"}})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(httpx.WithRC(r.Context(), &httpx.RequestContext{Sub: "alice"})))
		})
	})
	router.Post("/project/{id}/cloud/{resourceId}/action", h.cloudAction)
	router.Post("/project/{id}/cloud/{resourceId}/upload-bucket-file", h.cloudUploadBucketFile)
	api := httptest.NewServer(router)
	defer api.Close()
	post := func(path, body string) (int, string) {
		t.Helper()
		resp, err := http.Post(api.URL+"/project/p1/cloud/"+row.ID+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	for _, name := range []string{"report", "report-2.txt", "report.bak", "dir", "dir/a", "dir2/c"} {
		if code, body := post("/upload-bucket-file?objectName="+name, "x"); code != http.StatusNoContent {
			t.Fatalf("upload %s: %d %s", name, code, body)
		}
	}
	all := names()
	for _, bad := range []string{
		`{"action":"DELETE_OBJECT","data":{"objectName":""}}`, `{"action":"DELETE_OBJECT","data":{}}`, `{"action":"DELETE_OBJECT"}`,
		`{"action":"DELETE_OBJECT","data":{"objectName":7}}`, `{"action":"DELETE_OBJECT","data":{"objectName":["report"]}}`,
		`{"action":"UPDATE_OBJECT","data":{"metadata":{"a":"b"}}}`, `{"action":"DOWNLOAD","data":{}}`,
		`{"action":"CREATE_FOLDER","data":{}}`, `{"action":"CREATE_FOLDER","data":{"folderName":"/"}}`,
	} {
		if code, body := post("/action", bad); code != http.StatusBadRequest || !slices.Equal(names(), all) {
			t.Errorf("%s: %d %s, objects %v", bad, code, body, names())
		}
	}
	if code, body := post("/upload-bucket-file", "x"); code != http.StatusBadRequest {
		t.Errorf("upload without a name: %d %s", code, body)
	}
	for _, tc := range []struct{ name, left string }{
		{"report", "dir dir/a dir2/c report-2.txt report.bak"},
		{"dir", "dir/a dir2/c report-2.txt report.bak"},
		{"dir/", "dir2/c report-2.txt report.bak"},
	} {
		if code, body := post("/action", fmt.Sprintf(`{"action":"DELETE_OBJECT","data":{"objectName":%q}}`, tc.name)); code != http.StatusOK || strings.Join(names(), " ") != tc.left {
			t.Errorf("delete %s: %d %s, left %v", tc.name, code, body, names())
		}
	}

	// send is an upload of size bytes on a line of its own: one byte after each pause, and then silence.
	send := func(name string, size, sent int, pause time.Duration) (int, time.Duration) {
		t.Helper()
		c, err := net.Dial("tcp", strings.TrimPrefix(api.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(30 * time.Second))
		fmt.Fprintf(c, "POST /project/p1/cloud/%s/upload-bucket-file?objectName=%s HTTP/1.1\r\nHost: api\r\nContent-Length: %d\r\n\r\n", row.ID, name, size)
		for range sent {
			time.Sleep(pause)
			if _, err := c.Write([]byte("x")); err != nil {
				t.Fatalf("%s was cut: %v", name, err)
			}
		}
		silent := time.Now()
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defer resp.Body.Close()
		return resp.StatusCode, time.Since(silent)
	}
	if code, _ := send("slow", 12, 12, 150*time.Millisecond); code != http.StatusNoContent || size("slow") != 12 {
		t.Errorf("an upload longer than the stall time: %d, stored %d bytes", code, size("slow"))
	}
	if code, waited := send("stalled", 12, 3, 0); code != http.StatusRequestTimeout || waited > 10*time.Second || slices.Contains(names(), "stalled") {
		t.Errorf("a sender that stopped: %d after %s, objects %v", code, waited, names())
	}

	// Each change of the objects and each download link is one event that names the action and the bucket. A read, and what
	// the store refused, is none.
	since := len(auditEvents(t, db, "p1", 10)) // so far seven uploads and three deletes: a folder is one event, not one per object
	secrets := []string{"api/v1/download", "tenant-secret", "extra-secret"}
	act := func(action string, want int) {
		t.Helper()
		code, body := post("/action", `{"action":"`+action+`","data":{"objectName":"slow","folderName":"new","metadata":{"a":"b"}}}`)
		if code != want {
			t.Fatalf("%s: %d %s, want %d", action, code, body, want)
		}
		if _, token, ok := strings.Cut(body, "/api/v1/download/"); ok {
			secrets = append(secrets, strings.TrimRight(strings.TrimSpace(token), `"}`))
		}
	}
	changes := []string{"CREATE_FOLDER", "UPDATE_OBJECT", "UPDATE_BUCKET_METADATA", "DOWNLOAD", "DELETE_OBJECT"}
	for _, action := range changes {
		act(action, http.StatusOK)
	}
	act("LIST_OBJECTS", http.StatusOK)
	broken.Store(true)
	for _, action := range []string{"CREATE_FOLDER", "UPDATE_OBJECT", "DELETE_OBJECT"} {
		act(action, http.StatusForbidden)
	}
	// A bucket that cannot be listed is an error that says what to do, never an empty bucket.
	if code, body := post("/action", `{"action":"LIST_OBJECTS","data":{}}`); code != http.StatusConflict || !strings.Contains(body, "Rotate the project's S3 key") {
		t.Errorf("a list with a refused key: %d %s", code, body)
	}
	if len(secrets) != 4 {
		t.Fatalf("no download token in the answers: %v", secrets)
	}
	verbs := []string{}
	for _, ev := range auditEvents(t, db, "p1", since+len(changes))[since:] {
		if ev.Action != "CLOUD_RESOURCE_ACTION" || ev.ResourceID != "b1" || ev.Actor == nil || ev.Actor.ID != "alice" || ev.Outcome != audit.OutcomeSuccess {
			t.Errorf("event %+v", ev)
		}
		verbs = append(verbs, fmt.Sprint(ev.ResourceMetadata["verb"]))
	}
	slices.Sort(verbs)
	slices.Sort(changes)
	if !slices.Equal(verbs, changes) {
		t.Errorf("events for %v, want %v", verbs, changes)
	}

	// The extra S3 keys: an answer with their secrets is one event, one without a secret is none.
	since += len(changes)
	h.cephKeys = cephcred.NewKeyRepo(db, enc)
	router.Get("/project/{id}/s3-keys", h.s3KeyList)
	keys := func(query string, withSecret bool) {
		t.Helper()
		resp, err := http.Get(api.URL + "/project/p1/s3-keys" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if b, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || strings.Contains(string(b), "extra-secret") != withSecret || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("s3-keys%s: %d %s", query, resp.StatusCode, b)
		}
	}
	keys("", false)
	if err := h.cephKeys.Save(ctx, &cephcred.S3Key{ProjectID: "p1", ServiceID: "s3", Name: "ci", RGWUID: "pc-p1-ci", AccessKey: "ak", SecretKey: "extra-secret"}); err != nil {
		t.Fatal(err)
	}
	keys("?secrets=false", false)
	keys("", true)
	logged := auditEvents(t, db, "p1", since+1)
	if ev := logged[since]; ev.Action != "CLOUD_RESOURCE_ACTION" || ev.ResourceID != "p1" || ev.Actor == nil || ev.Actor.ID != "alice" {
		t.Errorf("the read of the secrets: %+v", ev)
	}
	raw, _ := json.Marshal(logged)
	for _, secret := range secrets {
		if strings.Contains(string(raw), secret) {
			t.Errorf("an event holds %q", secret)
		}
	}
}

// auditEvents are the project's audit events, oldest first. They are written in the background: it waits until there
// are want of them, and then a moment longer for one too many.
func auditEvents(t *testing.T, db *pgdoc.DB, project string, want int) []audit.AuditEvent {
	t.Helper()
	read := func() []audit.AuditEvent {
		var evs []audit.AuditEvent
		if err := db.C("auditEvent").Find(t.Context(), pgdoc.M{"projectId": project}, &evs, pgdoc.Sort(pgdoc.Asc("timestamp"))); err != nil && !strings.Contains(err.Error(), "does not exist") {
			t.Fatal(err)
		}
		return evs
	}
	for deadline := time.Now().Add(10 * time.Second); len(read()) < want && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	evs := read()
	if len(evs) != want {
		got := []string{}
		for _, ev := range evs {
			got = append(got, fmt.Sprint(ev.Action, " ", ev.ResourceMetadata["verb"], " ", ev.ResourceID))
		}
		t.Fatalf("%d audit events, want %d: %v", len(evs), want, got)
	}
	return evs
}
