//go:build integration

package project

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A name that no store takes is a 400 on every way to an object but the delete, before the store is asked. An object that is gone and a
// value that the store refuses are a 4xx too.
func TestBucketObjectRefusals(t *testing.T) {
	ctx := context.Background()
	db, _ := serverJobDB(ctx, t, map[string]int{"p1": 5})
	asked := 0
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
	}))
	defer store.Close()

	enc := textcrypt.New("test-key")
	creds := cephcred.New(db, enc)
	if err := creds.Save(ctx, &cephcred.Credential{
		ProjectID: "p1", ServiceID: "s3", RGWUID: "pc-p1", AccessKey: "pc-p1", SecretKey: "tenant-secret",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("externalService").InsertOne(ctx, pgdoc.M{
		"_id": "s3", "name": "S3", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "rustfs", "region": "r1", "s3Endpoint": store.URL, "adminApiUrl": store.URL},
		"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("admin"), "adminSecretKey": enc.Encrypt("admin-secret")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{
		"services": []pgdoc.M{{"serviceId": "s3", "provider": "rustfs", "region": "r1"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	h := &Handler{
		cloud:     cloud.NewRepo(db),
		esSvc:     externalservice.NewService(externalservice.NewRepo(db), enc),
		cephCreds: creds,
		downloads: cloud.NewDownloadRepo(db),
		audit:     audit.NewService(audit.NewRepo(db), nil),
	}
	powerReadHandler(t, ctx, db, h)
	row, err := h.cloud.Insert(ctx, &cloud.CloudResource{
		ProjectID: "p1", ServiceID: "s3", Region: "r1", Type: cloud.TypeBucket, ExternalID: "b1", Data: map[string]any{"bucketName": "b1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Post("/project/{id}/cloud/{resourceId}/action", h.cloudAction)
	router.Post("/project/{id}/cloud/{resourceId}/upload-bucket-file", h.cloudUploadBucketFile)
	router.Get("/download/{token}", h.cloudObjectDownload)
	call := func(method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r = r.WithContext(httpx.WithRC(r.Context(), &httpx.RequestContext{Sub: "alice"}))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	base := "/project/p1/cloud/" + row.ID
	act := func(action string, data map[string]any) (int, string) {
		body, _ := json.Marshal(map[string]any{"action": action, "data": data})
		return call(http.MethodPost, base+"/action", string(body))
	}
	for _, name := range []string{"", "../b2/secret.txt", "x\r\ny", strings.Repeat("n", 1025)} {
		for _, action := range []string{"DOWNLOAD", "CREATE_FOLDER", "DELETE_OBJECT", "UPDATE_OBJECT"} {
			if action == "DELETE_OBJECT" && name != "" {
				continue // an odd object of an S3 client must stay deletable
			}
			if code, body := act(action, map[string]any{"objectName": name, "folderName": name}); code != http.StatusBadRequest || !strings.Contains(body, "object name") && !(name == "" && strings.Contains(body, "Name is required")) {
				t.Errorf("%s %.20q: %d %s", action, name, code, body)
			}
		}
		if code, body := call(http.MethodPost, base+"/upload-bucket-file?objectName="+url.QueryEscape(name), "x"); code != http.StatusBadRequest || !strings.Contains(body, "object name") {
			t.Errorf("upload %.20q: %d %s", name, code, body)
		}
	}
	if asked != 0 {
		t.Errorf("the store was asked %d times for names it cannot have", asked)
	}
	for _, name := range []string{"a/../b", "x\r\ny"} {
		before := asked
		if code, body := act("DELETE_OBJECT", map[string]any{"objectName": name}); code == http.StatusBadRequest || asked == before {
			t.Errorf("delete of the odd name %q did not reach the store: %d %s", name, code, body)
		}
	}
	if code, body := act("UPDATE_OBJECT", map[string]any{"objectName": "gone"}); code != http.StatusNotFound {
		t.Errorf("metadata of an object that is gone: %d %s", code, body)
	}
	code, body := act("DOWNLOAD", map[string]any{"objectName": "gone"})
	var link struct {
		Data struct{ Result struct{ URL string } }
	}
	if err := json.Unmarshal([]byte(body), &link); err != nil || code != http.StatusOK {
		t.Fatalf("link: %d %s", code, body)
	}
	if code, body := call(http.MethodGet, strings.TrimPrefix(link.Data.Result.URL, "/api/v1"), ""); code != http.StatusNotFound || !strings.Contains(body, "no object of this name") {
		t.Errorf("download of an object that is gone: %d %s", code, body)
	}
	if code, body := act("SET_QUOTA", map[string]any{"enabled": true, "maxSizeBytes": -1}); code != http.StatusBadRequest {
		t.Errorf("quota -1: %d %s", code, body)
	}
	if code, body := act("SET_OBJECT_LOCK", map[string]any{"mode": "COMPLIANCE", "days": 1}); code != http.StatusBadRequest || !strings.Contains(body, "COMPLIANCE") {
		t.Errorf("COMPLIANCE: %d %s", code, body)
	}
}
