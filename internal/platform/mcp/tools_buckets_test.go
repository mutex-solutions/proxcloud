package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestClientListBuckets(t *testing.T) {
	const path = "/api/v1/project/p1/resource?"
	runToolCases(t, clientTools, []toolCase{
		{"list_buckets", map[string]any{"id": "p1"}, sent{"POST", path + "limit=50&type=BUCKET", nil}},
		{"list_buckets", map[string]any{"id": "p1", "after": "a+b/c="}, sent{"POST", path + "after=a%2Bb%2Fc%3D&limit=50&type=BUCKET", nil}},
		{"list_buckets", map[string]any{"id": "p1", "type": "SERVER", "limit": 1000}, sent{"POST", path + "limit=50&type=BUCKET", nil}},
	})
	if slices.ContainsFunc(adminAllTools(), func(d toolDef) bool { return d.name == "list_buckets" }) {
		t.Fatal("project tool in operator toolset")
	}
}

func TestBucketPageContract(t *testing.T) {
	idx := slices.IndexFunc(clientTools, func(d toolDef) bool { return d.name == "list_buckets" })
	if idx < 0 {
		t.Fatal("missing list_buckets")
	}
	def := clientTools[idx]
	if !toolAnnotations(def).ReadOnlyHint || !def.strict {
		t.Fatal("want strict read-only tool")
	}
	ctx := context.WithValue(t.Context(), credKey{}, cred{jwt: "fixture"})
	root := chi.NewRouter()
	calls := 0
	root.Post("/api/v1/project/{id}/resource", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if chi.URLParam(r, "id") != "p1" || r.URL.Query().Get("type") != "BUCKET" {
			t.Fatal(r.URL)
		}
		pg, ok := paging.FromRequest(w, r)
		if !ok || !pg.Active || pg.Limit != 50 {
			t.Fatal(pg)
		}
		switch pg.After {
		case "":
			next := "bucket-02"
			httpx.CursorList(w, []string{"bucket-02"}, pg.Limit, &next, nil)
		case "bucket-02":
			httpx.CursorList(w, []string{"bucket-01"}, pg.Limit, nil, nil)
		default:
			t.Fatalf("unexpected marker %q", pg.After)
		}
	})
	h := testHandler()
	h.SetRoot(root)
	for _, args := range []map[string]any{nil, {"id": "p1", "prefix": "unrelated"}} {
		if _, _, err := h.dispatch(ctx, def, args); err == nil {
			t.Fatal("missing project or unsupported filter accepted")
		}
	}
	if calls != 0 {
		t.Fatal("invalid input reached router")
	}
	args := map[string]any{"id": "p1"}
	for i, want := range []string{"bucket-02", "bucket-01"} {
		status, body, err := h.dispatch(ctx, def, args)
		if err != nil || status != http.StatusOK {
			t.Fatal(status, err)
		}
		var page struct {
			Data   []string `json:"data"`
			Paging struct {
				Next *string `json:"nextMarker"`
			} `json:"paging"`
		}
		if err := json.Unmarshal(body, &page); err != nil || !slices.Equal(page.Data, []string{want}) {
			t.Fatalf("bad page: %s", body)
		}
		if i == 0 {
			if page.Paging.Next == nil {
				t.Fatal("missing cursor")
			}
			args["after"] = *page.Paging.Next
		} else if page.Paging.Next != nil {
			t.Fatal("last page has a cursor")
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
}
