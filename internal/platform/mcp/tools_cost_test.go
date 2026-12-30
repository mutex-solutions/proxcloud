package mcp

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// Keep the distinction between project costs and shared funds, even when
// permissions or a failed read leave only part of the answer available.
func TestProjectCostToolPassesTheAnswerOn(t *testing.T) {
	const answer = `{"data":{"currency":"USD","accountCredit":0,"payableCurrency":"EUR"}}`
	root := chi.NewRouter()
	root.Get("/api/v1/project/p1/cost-info", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) })
	h := testHandler()
	h.SetRoot(root)
	d := bucketTool(t, "get_project_cost")
	ctx := context.WithValue(context.Background(), credKey{}, cred{jwt: "x.y.z"})
	if status, body, err := h.dispatch(ctx, d, map[string]any{"id": "p1"}); err != nil || status != http.StatusOK || string(body) != answer {
		t.Fatalf("get_project_cost = %d %s (%v), want %s", status, body, err, answer)
	}
	for _, part := range []string{
		"projects[id]", "all projects on the paying billing profile",
		"payableAmount is what is left to pay with tax on issued bills, in payableCurrency",
		"issued and open bills before tax", "a missing field is unknown, not zero",
		"A negative balance alone does not block resource creation", "manually or by policy",
	} {
		if !strings.Contains(d.desc, part) {
			t.Errorf("description lacks %q: %s", part, d.desc)
		}
	}
}
