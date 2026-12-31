//go:build integration

package project

import (
	"bufio"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, object := strings.CutPrefix(r.URL.Path, "/b1/")
		switch {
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
}
