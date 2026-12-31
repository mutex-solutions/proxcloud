//go:build integration

package project

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// Uploads of a project that run at the same time share its room for build contexts and a fixed number of places, and
// one that sends nothing more ends by itself.
func TestContextUploadsShareTheProjectsRoom(t *testing.T) {
	h, ctx, _ := consoleSessionFixture(t)
	h.sandboxGates = func(context.Context, *externalservice.ExternalService) []sandbox.Gate {
		return []sandbox.Gate{{Name: "fixture", OK: true}}
	}
	var stored atomic.Int64 // what the bucket lists for every project, too young to be evicted
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `<ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated><Contents><Key>x</Key><Size>%d</Size><LastModified>%s</LastModified></Contents></ListBucketResult>`,
				stored.Load(), time.Now().UTC().Format(time.RFC3339))
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer store.Close()
	ss := sandbox.NewWithAPI(&portImportAPI{pods: map[string]map[string]any{}}, sandbox.Config{TemplateRegistry: "registry.example.org/t",
		BuildStorage: sandbox.BuildStorage{Endpoint: store.URL, Bucket: "b", AccessKey: "a", SecretKey: "s"}}, "svc")
	h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) { return ss, nil }
	for _, project := range []string{"p", "foreign"} {
		if err := h.sbTemplates.Upsert(ctx, "of-"+project, &sandboxTemplateDoc{ID: "of-" + project, Name: "app", ProjectID: project, ServiceID: "svc", UploadToken: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	was := uploadStall
	t.Cleanup(func() { uploadStall = was })
	router := chi.NewRouter()
	router.Put("/templates/{templateID}/files/{hash}/upload", h.e2bTemplateUpload)
	api := httptest.NewServer(router)
	defer api.Close()

	upload := func(project string, size int64, body io.Reader) (int, string) {
		expires := time.Now().Add(time.Minute).Unix()
		token := uploadSignature(&sandboxTemplateDoc{ID: "of-" + project, UploadToken: "test"}, "0123456789", expires)
		req, _ := http.NewRequest(http.MethodPut, fmt.Sprintf("%s/templates/of-%s/files/0123456789/upload?expires=%d&token=%s", api.URL, project, expires, token), body)
		req.ContentLength = size
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	running := func() int {
		n, err := h.sbTemplates.DB().C(contextUploads).Count(ctx, pgdoc.M{"projectId": "p"})
		if err != nil {
			t.Fatal(err)
		}
		return int(n)
	}
	until := func(n int) {
		t.Helper()
		for end := time.Now().Add(15 * time.Second); running() != n; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%d uploads running, want %d", running(), n)
			}
		}
	}
	// hold starts n uploads that announce size bytes and send none; stop ends them, results has their answers.
	hold := func(n int, size int64) (stop func(), results chan int) {
		pr, pw := io.Pipe()
		results = make(chan int, n)
		for range n {
			go func() {
				code, _ := upload("p", size, struct{ io.Reader }{pr})
				results <- code
			}()
		}
		until(n)
		return func() { pw.CloseWithError(io.ErrClosedPipe) }, results
	}

	// 9 GiB of 10 are stored and one upload of 1 GiB is running: there is no room for another byte.
	stored.Store(9 << 30)
	stop, _ := hold(1, 1<<30)
	if code, body := upload("p", 1, strings.NewReader("x")); code != http.StatusInsufficientStorage {
		t.Errorf("beside an upload that takes the rest: %d %s, want 507", code, body)
	}
	if code, body := upload("foreign", 1, strings.NewReader("x")); code != http.StatusOK {
		t.Errorf("another project: %d %s, want 200", code, body)
	}
	stop()
	until(0)
	if code, body := upload("p", 1, strings.NewReader("x")); code != http.StatusOK {
		t.Errorf("after the upload has ended: %d %s, want 200", code, body)
	}

	stored.Store(0)
	stop, _ = hold(maxContextUploads, 1<<20)
	if code, body := upload("p", 1, strings.NewReader("x")); code != http.StatusTooManyRequests {
		t.Errorf("upload %d of a project: %d %s, want 429", maxContextUploads+1, code, body)
	}
	stop()
	until(0)

	uploadStall = 300 * time.Millisecond
	stop, results := hold(1, 1<<20)
	defer stop()
	select {
	case code := <-results:
		if code != http.StatusRequestTimeout {
			t.Errorf("an upload that sends nothing: %d, want 408", code)
		}
	case <-time.After(15 * time.Second):
		t.Error("an upload that sends nothing did not end")
	}
	until(0)
}
