package dbaas

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestExtensionsRequireRunningCluster(t *testing.T) {
	s, api, app, spec := oldDatabase(t)
	cluster := api.crs["clusters"][key(NamespaceFor(spec.ProjectID), spec.ID)]
	for _, status := range []any{nil, map[string]any{"phase": "Starting"}, map[string]any{"phase": phaseHealthy, "readyInstances": 0}} {
		cluster["status"] = status
		if err := s.extensionsReady(t.Context(), spec.ProjectID, spec.ID); err == nil || !strings.Contains(err.Error(), "ready") {
			t.Fatalf("status %v: %v", status, err)
		}
	}
	cluster["status"] = map[string]any{"phase": phaseHealthy, "readyInstances": 3}
	if err := s.extensionsReady(t.Context(), spec.ProjectID, spec.ID); err != nil {
		t.Fatal(err)
	}
	app["metadata"].(map[string]any)["deletionTimestamp"] = "now"
	if err := s.extensionsReady(t.Context(), spec.ProjectID, spec.ID); err == nil {
		t.Fatal("allowed a deleting database")
	}
}

func TestExtensionRefusalIsBounded(t *testing.T) {
	pg := &pgconn.PgError{Code: "2BP01", Message: "cannot drop\r\n", Detail: "column <sample>\n" + strings.Repeat("object\n", 50), Hint: "use CASCADE"}
	var session extensionSession
	text := session.refusal(t.Context(), "vector", pg).Error()
	if !strings.Contains(text, "column <sample>") || strings.ContainsAny(text, "\r\n") || strings.Contains(text, "CASCADE") || strings.Count(text, "object") >= maxNamed {
		t.Fatalf("unexpected refusal: %s", text)
	}
	var refusal *httpx.HTTPError
	if !errors.As(session.refusal(t.Context(), "another", &pgconn.PgError{Code: "55000"}), &refusal) || refusal.Details.(map[string]string)["name"] != "another" {
		t.Fatal("the console cannot mark the unavailable extension")
	}
}
