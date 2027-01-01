//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// Named capture/export remains a real executed positive path. It is not a
// successful managed pause/resume test and does not bypass production admission.
func TestNamedSnapshotCapturePinnedCreateAndTenantIsolationRemain(t *testing.T) {
	f, pc, key, keyB := newPauseFixture(t)
	id := f.e2bCreate(key)
	if c, b := f.e2b(key, http.MethodPost, "/sandboxes/"+id+"/snapshots", `{"name":"keep1"}`); c != 201 {
		t.Fatal(c, b)
	}
	if c, b := f.e2b(key, http.MethodGet, "/snapshots", ""); c != 200 || !contains(b, "keep1") {
		t.Fatal(c, b)
	}
	if c, _ := f.e2b(keyB, http.MethodPost, "/sandboxes", `{"templateID":"keep1"}`); c == 201 {
		t.Fatal("foreign snapshot started")
	}
	if c, b := f.e2b(key, http.MethodPost, "/sandboxes", `{"templateID":"keep1","timeout":60}`); c != 201 {
		t.Fatal("pinned snapshot CREATE", c, b)
	}
	if captureCount(pc) != 1 || f.cluster.count() != 2 {
		t.Fatal("capture/create positive not exercised")
	}
}
func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
func TestNamedSnapshotTruncatedCaptureAndFailedAssemblyKeepSource(t *testing.T) {
	for _, mode := range []string{"cut", "failed-assembly"} {
		t.Run(mode, func(t *testing.T) {
			f, pc, key, _ := newPauseFixture(t)
			ctx := context.Background()
			id := f.e2bCreate(key)
			if mode == "cut" {
				pc.cut = true
			} else {
				f.h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
					return sandbox.NewWithAPI(failingAssembly{pc}, es.SandboxConfig(), es.ID), nil
				})
			}
			c, b := f.e2b(key, http.MethodPost, "/sandboxes/"+id+"/snapshots", `{"name":"broken"}`)
			if mode == "cut" {
				if c != http.StatusInternalServerError || !contains(b, "internal error") {
					t.Fatal("truncated gzip must return the fixed capture failure", c, b)
				}
				if n, _ := f.db.C("sandbox_templates").Count(ctx, pgdoc.M{}); n != 0 {
					t.Fatal("cut capture retained partial template")
				}
			} else {
				if c != 201 {
					t.Fatal(c, b)
				}
				var doc struct{ Builds []struct{ Status string } }
				deadline := time.Now().Add(5 * time.Second)
				for {
					f.h.SyncSandboxBuilds(ctx)
					ok, e := f.db.C("sandbox_templates").FindOne(ctx, pgdoc.M{"name": "broken"}, &doc)
					if e != nil || !ok {
						t.Fatal(e)
					}
					if len(doc.Builds) > 0 && doc.Builds[0].Status == sandbox.BuildError {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("failed assembly not recorded")
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			if f.cluster.count() != 1 || len(f.snapshotRows("pa")) != 0 {
				t.Fatal("bad named capture/assembly deleted source or billed failed output")
			}
		})
	}
}

// ownBucket gives the sandbox provider a build bucket the test can look into.
func (f *sbxFixture) ownBucket() *s3Bucket {
	f.t.Helper()
	bucket := &s3Bucket{objects: map[string][]byte{}}
	srv := httptest.NewServer(bucket)
	f.t.Cleanup(srv.Close)
	if _, err := f.db.C("externalService").SetByID(context.Background(), "sbx", pgdoc.M{"config.sandbox.buildStorage.endpoint": srv.URL}, nil); err != nil {
		f.t.Fatal(err)
	}
	return bucket
}

func (b *s3Bucket) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.objects)
}

// The worker slot of a snapshot is the reservation of its bytes: it is taken before the capture and given back once the
// layer is out of the bucket, whether the image was made, failed or its assembly disappeared.
func TestSnapshotSlotCoversItsLayerInTheBucket(t *testing.T) {
	f, pc, key, _ := newPauseFixture(t)
	bucket := f.ownBucket()
	staged := bucket.count
	settled := func(what string) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); staged() != 0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %d layers left in the bucket", what, staged())
			}
		}
	}
	id := f.e2bCreate(key)
	snapshot := func(name string) (int, string) {
		return f.e2b(key, http.MethodPost, "/sandboxes/"+id+"/snapshots", `{"name":"`+name+`"}`)
	}
	pc.hold = true
	for _, name := range []string{"one", "two"} {
		if c, b := snapshot(name); c != http.StatusCreated {
			t.Fatal(c, b)
		}
	}
	if c, b := snapshot("three"); c == http.StatusCreated || captureCount(pc) != 2 || staged() != 2 {
		t.Fatalf("a third snapshot beside two: %d %s, %d captures, %d layers", c, b, captureCount(pc), staged())
	}
	pc.release()
	settled("made")

	// The assembly pod is gone: nobody else would delete the layer.
	pc.pmu.Lock()
	pc.hold = true
	pc.pmu.Unlock()
	if c, b := snapshot("four"); c != http.StatusCreated {
		t.Fatal(c, b)
	}
	pc.pmu.Lock()
	clear(pc.pods)
	pc.pmu.Unlock()
	settled("gone")
}

// While the layer is uploaded no assembly pod exists yet: neither a delete of the snapshot nor a create that waits for it
// takes that for a failed assembly and gives the build slot back.
func TestSnapshotKeepsItsSlotWhileItIsCaptured(t *testing.T) {
	f, pc, key, _ := newPauseFixture(t)
	bucket := f.ownBucket()
	bucket.puts = make(chan struct{})
	before := project.SnapshotRequestWait
	project.SnapshotRequestWait = 3 * time.Second
	t.Cleanup(func() { project.SnapshotRequestWait = before })
	id := f.e2bCreate(key)
	type answer struct {
		code int
		body string
	}
	taken := make(chan answer, 1)
	go func() {
		c, b := f.e2b(key, http.MethodPost, "/sandboxes/"+id+"/snapshots", `{"name":"slow"}`)
		taken <- answer{c, b}
	}()
	for end := time.Now().Add(10 * time.Second); captureCount(pc) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the capture did not begin")
		}
	}
	if c, b := f.e2b(key, http.MethodDelete, "/templates/slow", ""); c != http.StatusConflict {
		t.Errorf("a delete during the capture: %d %s, want 409", c, b)
	}
	if c, b := f.e2b(key, http.MethodPost, "/sandboxes", `{"templateID":"slow","timeout":60}`); c != http.StatusServiceUnavailable {
		t.Errorf("a create during the capture: %d %s, want 503", c, b)
	}
	close(bucket.puts)
	if a := <-taken; a.code != http.StatusCreated {
		t.Fatalf("the snapshot: %d %s", a.code, a.body)
	}
	for end := time.Now().Add(10 * time.Second); bucket.count() != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the layer is still in the bucket")
		}
	}
	if c, b := f.e2b(key, http.MethodDelete, "/templates/slow", ""); c != http.StatusNoContent {
		t.Errorf("a delete after the capture: %d %s", c, b)
	}
}

// A layer the bucket did not delete counts as a build slot, whether its snapshot failed or was made, until the minutely job
// has deleted it.
func TestUndeletedSnapshotLayerKeepsItsSlot(t *testing.T) {
	f, pc, key, _ := newPauseFixture(t)
	ctx := context.Background()
	bucket := f.ownBucket()
	bucket.keep = true
	id := f.e2bCreate(key)
	snapshot := func(name string) (int, string) {
		return f.e2b(key, http.MethodPost, "/sandboxes/"+id+"/snapshots", `{"name":"`+name+`"}`)
	}
	pc.cut = true
	if c, b := snapshot("broken"); c != http.StatusInternalServerError {
		t.Fatal(c, b)
	}
	pc.cut = false
	if c, b := snapshot("made"); c != http.StatusCreated {
		t.Fatal(c, b)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var doc struct{ Builds []struct{ Status string } }
		if _, err := f.db.C("sandbox_templates").FindOne(ctx, pgdoc.M{"name": "made"}, &doc); err != nil {
			t.Fatal(err)
		} else if len(doc.Builds) == 1 && doc.Builds[0].Status == sandbox.BuildReady {
			break
		} else if time.Now().After(end) {
			t.Fatalf("the snapshot was not made: %+v", doc)
		}
	}
	if c, b := snapshot("next"); c != http.StatusTooManyRequests || captureCount(pc) != 2 || bucket.count() != 2 {
		t.Fatalf("a snapshot beside two layers: %d %s, %d captures, %d layers", c, b, captureCount(pc), bucket.count())
	}
	f.h.SyncSandboxBuilds(ctx)
	if c, _ := snapshot("next"); c != http.StatusTooManyRequests {
		t.Fatalf("the bucket still refuses: %d", c)
	}

	bucket.mu.Lock()
	bucket.keep = false
	bucket.mu.Unlock()
	f.h.SyncSandboxBuilds(ctx)
	if n, err := f.db.C("sandbox_templates").Count(ctx, pgdoc.M{"name": "broken"}); err != nil || n != 0 || bucket.count() != 0 {
		t.Errorf("after the job: %d records of the failed snapshot, %v, %d layers", n, err, bucket.count())
	}
	if c, b := snapshot("next"); c != http.StatusCreated {
		t.Errorf("the next snapshot: %d %s", c, b)
	}
}
