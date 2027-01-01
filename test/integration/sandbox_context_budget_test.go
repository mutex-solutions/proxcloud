//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// contextBucket is a build bucket that holds one recent context of stored bytes. A PUT reports on started, waits for
// hold to close and is answered with status. A listing takes list.
type contextBucket struct {
	stored  int64
	list    time.Duration
	started chan struct{}
	hold    chan struct{}
	status  atomic.Int32
}

func (b *contextBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
		time.Sleep(b.list)
		_, _ = fmt.Fprintf(w, `<ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated><Contents><Key>pa/t/old.tar</Key><Size>%d</Size><LastModified>%s</LastModified></Contents></ListBucketResult>`,
			b.stored, time.Now().UTC().Format(time.RFC3339))
	case r.Method == http.MethodPut:
		_, _ = io.Copy(io.Discard, r.Body)
		b.started <- struct{}{}
		<-b.hold
		w.WriteHeader(int(b.status.Load()))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// contextUploadPath asks for the upload URL of a context, as an SDK does, and returns its path and query.
func contextUploadPath(t *testing.T, f *sbxFixture, key, tid, hash string) string {
	t.Helper()
	code, body := f.e2b(key, http.MethodGet, "/templates/"+tid+"/files/"+hash, "")
	var got struct{ URL string }
	if err := json.Unmarshal([]byte(body), &got); err != nil || got.URL == "" {
		t.Fatalf("upload URL of %s: %d %s", hash, code, body)
	}
	return got.URL[strings.Index(got.URL, "/e2b/"):]
}

// Uploads that run side by side share the project's cap: the second is refused while the first is not stored yet, and
// an upload that failed gives its share back.
func TestContextUploadsShareTheProjectBudget(t *testing.T) {
	const mib = 1 << 20
	f, _, key := newTemplateFixture(t)
	bucket := &contextBucket{stored: 10<<30 - 3*mib/2, started: make(chan struct{}, 8), hold: make(chan struct{})}
	bucket.status.Store(http.StatusOK)
	srv := httptest.NewServer(bucket)
	defer srv.Close()
	ctx := context.Background()
	if _, err := f.db.C("externalService").SetByID(ctx, "sbx", pgdoc.M{"config.sandbox.buildStorage.endpoint": srv.URL}, nil); err != nil {
		t.Fatal(err)
	}
	tid, _ := requestBuild(t, f, key, "app")
	upload := func(hash string) int {
		req := httptest.NewRequest(http.MethodPut, contextUploadPath(t, f, key, tid, hash), strings.NewReader(strings.Repeat("x", mib)))
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req)
		return w.Code
	}
	first, second := make(chan int, 1), make(chan int, 1)
	go func() { first <- upload("hash-one") }()
	<-bucket.started
	go func() { second <- upload("hash-two") }()
	select {
	case code := <-second:
		if code != http.StatusInsufficientStorage {
			t.Errorf("a second upload of 1 MiB with 1.5 MiB left: %d, want 507", code)
		}
	case <-bucket.started:
		t.Error("a second upload of 1 MiB with 1.5 MiB left reached the bucket")
	}
	close(bucket.hold)
	if code := <-first; code != http.StatusOK {
		t.Fatalf("the first upload: %d", code)
	}

	uploads := f.db.C("sandbox_context_uploads")
	bucket.status.Store(http.StatusForbidden)
	if code := upload("hash-three"); code != http.StatusServiceUnavailable {
		t.Fatalf("an upload the bucket refuses: %d", code)
	}
	if n, err := uploads.Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Fatalf("%d reservations left: %v", n, err)
	}
	bucket.status.Store(http.StatusOK)

	// What another replica is storing counts, until it is past its time.
	row := mustInsertID(t, f.db, "sandbox_context_uploads", pgdoc.M{"projectId": "pa", "bytes": mib, "until": time.Now().UTC().Add(time.Minute)})
	if code := upload("hash-four"); code != http.StatusInsufficientStorage {
		t.Fatalf("beside an upload of another replica: %d, want 507", code)
	}
	if _, err := uploads.SetByID(ctx, row, pgdoc.M{"until": time.Now().UTC().Add(-time.Second)}, nil); err != nil {
		t.Fatal(err)
	}
	if code := upload("hash-four"); code != http.StatusOK {
		t.Fatalf("after an upload that never ended: %d, want 200", code)
	}
}

// Uploads of one project that wait for each other leave the database's lock sessions to other projects.
func TestContextUploadsLeaveLockSessionsToOthers(t *testing.T) {
	f, _, key := newTemplateFixture(t)
	bucket := &contextBucket{list: 300 * time.Millisecond, started: make(chan struct{}, 1024), hold: make(chan struct{})}
	bucket.status.Store(http.StatusOK)
	close(bucket.hold)
	srv := httptest.NewServer(bucket)
	defer srv.Close()
	ctx := context.Background()
	if _, err := f.db.C("externalService").SetByID(ctx, "sbx", pgdoc.M{"config.sandbox.buildStorage.endpoint": srv.URL}, nil); err != nil {
		t.Fatal(err)
	}
	tid, _ := requestBuild(t, f, key, "app")

	uploads, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	for i := range 40 {
		path := contextUploadPath(t, f, key, tid, fmt.Sprintf("hash-%04d", i))
		wg.Go(func() {
			for uploads.Err() == nil {
				req := httptest.NewRequest(http.MethodPut, path, strings.NewReader("x"))
				w := httptest.NewRecorder()
				f.router.ServeHTTP(w, req.WithContext(uploads))
				if w.Code != http.StatusOK && uploads.Err() == nil {
					t.Errorf("upload %d: %d %s", i, w.Code, w.Body)
					return
				}
			}
		})
	}
	for range 2 { // the others wait by now
		select {
		case <-bucket.started:
		case <-time.After(20 * time.Second):
			t.Fatal("no upload reached the bucket")
		}
	}
	began := time.Now()
	if err := f.db.WithAdvisoryLockWait(ctx, "vault:another-project", false, 5*time.Second, func(context.Context) error { return nil }); err != nil {
		t.Errorf("another project's lock beside 40 uploads, after %s: %v", time.Since(began), err)
	}
}

// An upload waits for its turn also when other work holds every lock session for a while.
func TestContextUploadWaitsForALockSession(t *testing.T) {
	f, _, key := newTemplateFixture(t)
	bucket := &contextBucket{started: make(chan struct{}, 8), hold: make(chan struct{})}
	bucket.status.Store(http.StatusOK)
	close(bucket.hold)
	srv := httptest.NewServer(bucket)
	defer srv.Close()
	if _, err := f.db.C("externalService").SetByID(t.Context(), "sbx", pgdoc.M{"config.sandbox.buildStorage.endpoint": srv.URL}, nil); err != nil {
		t.Fatal(err)
	}
	tid, _ := requestBuild(t, f, key, "app")
	path := contextUploadPath(t, f, key, tid, "hash-one")
	for i := range 8 { // the whole pool
		release, ok, err := f.db.TryAdvisoryLock(t.Context(), fmt.Sprint("other-work-", i))
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		time.AfterFunc(2500*time.Millisecond, release)
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, path, strings.NewReader("x")))
	if w.Code != http.StatusOK {
		t.Fatalf("an upload while every lock session was taken for 2.5 seconds: %d %s", w.Code, w.Body)
	}
}
