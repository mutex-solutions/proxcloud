//go:build integration

package project

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The Idempotency-Key of a create, against a real PostgreSQL (the primary key is the guard): one create per key
// however many requests carry it, a replay that answers the resource, and a key that a failed create gives back.
func TestCreateIdempotencyKey(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("i"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testcontainers.TerminateContainer(pgc) }()
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)

	h := &Handler{cloud: cloud.NewRepo(db)}
	h.SetIdempotency(db.C("cloudIdempotency"))
	p1, p2 := &Project{ID: "p1"}, &Project{ID: "p2"}
	const body = `{"type":"SERVER","data":{"name":"web-1"}}`

	// create stands for one POST /project/{id}/cloud: the gate, then (when it lets the request through) a create
	// that makes a row and answers it, or fails.
	var made atomic.Int64
	create := func(proj *Project, key, body string, fail bool, during func()) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/project/"+proj.ID+"/cloud", strings.NewReader(body))
		if key != "" {
			r.Header.Set(IdempotencyKeyHeader, key)
		}
		w := httptest.NewRecorder()
		finish, handled := h.idempotentCreate(w, r, proj, []byte(body))
		if handled {
			return w
		}
		if during != nil {
			during()
		}
		if fail {
			httpx.Err(w, http.StatusBadGateway, http.StatusBadGateway, "the cluster refused")
		} else {
			n := made.Add(1)
			now := time.Now().UTC()
			row, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: proj.ID, Type: cloud.TypeServer, ExternalID: "vm-" + proj.ID + "-" + string(rune('a'+n)),
				Data: map[string]any{"server": map[string]any{"name": "web-1"}}, CreatedAt: &now, UpdatedAt: &now})
			if err != nil {
				t.Fatal(err)
			}
			httpx.OK(w, *row)
		}
		finish(w.Code, w.Body.Bytes())
		return w
	}
	rowID := func(w *httptest.ResponseRecorder) string {
		t.Helper()
		var env struct {
			Data cloud.CloudResource `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || env.Data.ID == "" {
			t.Fatalf("no row in the answer (%d): %s", w.Code, w.Body.String())
		}
		return env.Data.ID
	}

	first := create(p1, "key-1", body, false, nil)
	if first.Code != 200 || first.Header().Get(IdempotencyReplayedHeader) != "" {
		t.Fatalf("first: %d %v", first.Code, first.Header())
	}
	again := create(p1, "key-1", body, false, nil)
	if again.Code != 200 || again.Header().Get(IdempotencyReplayedHeader) != "true" || rowID(again) != rowID(first) || made.Load() != 1 {
		t.Fatalf("a repeat made a second resource or another answer: %d %v, %d created", again.Code, again.Header(), made.Load())
	}
	if w := create(p1, "key-1", `{"type":"SERVER","data":{"name":"web-2"}}`, false, nil); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("the key with another body: %d", w.Code)
	}
	// The key is the project's: the same one in another project is a new create.
	if w := create(p2, "key-1", body, false, nil); w.Code != 200 || w.Header().Get(IdempotencyReplayedHeader) != "" || made.Load() != 2 {
		t.Fatalf("another project's request with the same key: %d, %d created", w.Code, made.Load())
	}
	// No key: every request is a create, as before.
	create(p1, "", body, false, nil)
	create(p1, "", body, false, nil)
	if made.Load() != 4 {
		t.Fatalf("requests without a key: %d created, want 4", made.Load())
	}
	for _, bad := range []string{"has space", strings.Repeat("k", 256), "café"} {
		if w := create(p1, bad, body, false, nil); w.Code != http.StatusBadRequest {
			t.Fatalf("key %q: %d", bad, w.Code)
		}
	}

	// A create that failed made nothing to repeat: the same key runs again.
	if w := create(p1, "key-fail", body, true, nil); w.Code != http.StatusBadGateway {
		t.Fatalf("failed create: %d", w.Code)
	}
	before := made.Load()
	if w := create(p1, "key-fail", body, false, nil); w.Code != 200 || made.Load() != before+1 {
		t.Fatalf("the retry of a failed create: %d, %d created", w.Code, made.Load()-before)
	}

	// While the first request still builds, a second one with its key is refused, not run.
	before = made.Load()
	create(p1, "key-slow", body, false, func() {
		w := create(p1, "key-slow", body, false, nil)
		if w.Code != http.StatusConflict || w.Header().Get("Retry-After") == "" {
			t.Errorf("a request beside a running one: %d %v", w.Code, w.Header())
		}
	})
	if made.Load() != before+1 {
		t.Fatalf("%d creates for one key", made.Load()-before)
	}

	// Twenty requests with one key at once: one create.
	before = made.Load()
	var wg sync.WaitGroup
	codes := make([]int, 20)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = create(p1, "key-race", body, false, func() { time.Sleep(50 * time.Millisecond) }).Code
		}()
	}
	wg.Wait()
	if made.Load() != before+1 {
		t.Fatalf("%d creates for 20 parallel requests with one key: %v", made.Load()-before, codes)
	}
	for _, c := range codes {
		if c != 200 && c != http.StatusConflict {
			t.Fatalf("answers = %v, want 200 (the create or its replay) and 409 (beside it)", codes)
		}
	}

	// A resource deleted since is not created again by its key.
	row, _ := h.cloud.FindByID(ctx, rowID(first))
	if err := h.cloud.DeleteAndArchive(ctx, row, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	before = made.Load()
	if w := create(p1, "key-1", body, false, nil); w.Code != http.StatusConflict || made.Load() != before {
		t.Fatalf("the key of a deleted resource: %d, %d created", w.Code, made.Load()-before)
	}

	// A key whose request died with its pod (still IN_PROGRESS) and a finished one both run out.
	col := db.C("cloudIdempotency")
	if _, err := col.SetFields(ctx, pgdoc.M{"projectId": "p1"}, pgdoc.M{"expiresAt": time.Now().UTC().Add(-time.Minute)}, nil); err != nil {
		t.Fatal(err)
	}
	before = made.Load()
	if w := create(p1, "key-slow", body, false, nil); w.Code != 200 || w.Header().Get(IdempotencyReplayedHeader) != "" || made.Load() != before+1 {
		t.Fatalf("a key that ran out: %d, %d created", w.Code, made.Load()-before)
	}
	if n, _ := col.Count(ctx, pgdoc.M{"projectId": "p1"}); n != 1 {
		t.Fatalf("%d keys of p1 left after the ones that ran out were dropped, want 1", n)
	}
	// Nothing of the request or the answer is kept.
	var docs []map[string]any
	if err := col.Find(ctx, pgdoc.M{}, &docs); err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		raw, _ := json.Marshal(d)
		if strings.Contains(string(raw), "web-1") || strings.Contains(string(raw), "key-") {
			t.Fatalf("a remembered create holds the request or its key: %s", raw)
		}
	}
}
