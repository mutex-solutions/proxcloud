package dbaas

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestExtensionsRequireRunningCluster(t *testing.T) {
	s, api, app, spec := oldDatabase(t)
	cluster := api.crs["clusters"][key(NamespaceFor(spec.ProjectID), spec.ID)]
	for _, status := range []any{nil, map[string]any{"phase": "Starting"}, map[string]any{"phase": phaseHealthy, "readyInstances": 0}} {
		cluster["status"] = status
		if _, err := s.extensionApp(t.Context(), spec.ProjectID, spec.ID); err == nil || !strings.Contains(err.Error(), "ready") {
			t.Fatalf("status %v: %v", status, err)
		}
	}
	cluster["status"] = map[string]any{"phase": phaseHealthy, "readyInstances": 3}
	if _, err := s.extensionApp(t.Context(), spec.ProjectID, spec.ID); err != nil {
		t.Fatal(err)
	}
	app["metadata"].(map[string]any)["deletionTimestamp"] = "now"
	if _, err := s.extensionApp(t.Context(), spec.ProjectID, spec.ID); err == nil {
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

func TestExtensionStartupPolicyBlocksDirectAndDependencyChanges(t *testing.T) {
	for name, why := range map[string]string{
		"pg_stat_statements": "Managed by CloudNativePG",
		"pg_prewarm":         "Manual installation requires",
		"pgaudit":            "audit log policy",
	} {
		t.Run(name, func(t *testing.T) {
			result := Extensions{Extensions: []Extension{
				{Name: name, DefaultVersion: "1.0"},
				{Name: "other", DefaultVersion: "1.0", Missing: []string{name}},
			}}
			for _, action := range []struct {
				name         string
				enable       bool
				dependencies []string
			}{
				{name, true, nil}, {"other", true, []string{name}},
			} {
				// A nil connection proves a held action never opens a write transaction.
				session := extensionSession{result: &result}
				if err := session.change(t.Context(), nil, action.name, action.enable, action.dependencies); !isConflict(err) || !strings.Contains(err.Error(), why) {
					t.Fatalf("change %+v: %v, want a conflict containing %q", action, err, why)
				}
			}
			if name != prewarmName {
				session := extensionSession{result: &result}
				if err := session.change(t.Context(), nil, name, false, nil); !isConflict(err) {
					t.Fatalf("cluster-managed removal: %v", err)
				}
			}
		})
	}
}

func TestExtensionChangeOrderRetainsNativeSQLState(t *testing.T) {
	pgss := Extension{Name: "pg_stat_statements", Unavailable: "Loaded, but not installed in this database yet."}
	result := Extensions{}
	if got := result.changeHold(pgss, true); got != pgss.Unavailable {
		t.Fatalf("statistics runtime distinction was lost: %q", got)
	}
	prewarm := Extension{Name: "pg_prewarm", DefaultVersion: "1.2", InstalledVersion: "1.2"}
	result.Extensions = []Extension{prewarm}
	if got, err := result.changeOrder(prewarmName, false, nil); err != nil || !slices.Equal(got, []string{prewarmName}) {
		t.Fatalf("existing native install can still be removed: %v, %v", got, err)
	}
	result.Extensions = []Extension{{Name: "cube"}, {Name: "earthdistance", Missing: []string{"cube"}}}
	if got, err := result.changeOrder("earthdistance", true, []string{"cube"}); err != nil || !slices.Equal(got, []string{"cube", "earthdistance"}) {
		t.Fatalf("ordinary SQL-only dependencies: %v, %v", got, err)
	}
}

func TestExtensionPrewarmQualificationAndStockPin(t *testing.T) {
	spec := testSpec(EnginePostgreSQL, "18")
	cfg := postgresTestConfig("0.7.6")
	values := BuildValues(cfg, spec)
	app := BuildApplication(cfg, spec, "svc", "", values)
	if !prewarmProfile(app) {
		t.Fatal("new PostgreSQL 18 does not have the expected stock profile")
	}
	cluster, _ := postgresCluster(t, values)
	if digStr(cluster, "spec", "imageName") != prewarmImage || dig(cluster, "spec", "postgresql", "shared_preload_libraries") != nil {
		t.Fatal("the supported stock chart must match the tested package and not add a preload")
	}
	for _, tc := range []struct {
		name, image, actual, ready string
		want                       bool
	}{
		{"stock", prewarmImage, prewarmImage, "True", true},
		{"unready", prewarmImage, prewarmImage, "False", false},
		{"older patch", "ghcr.io/cloudnative-pg/postgresql:18.6", prewarmImage, "True", false},
		{"mixed rollout", prewarmImage, "ghcr.io/cloudnative-pg/postgresql:18.6", "True", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := map[string]any{
				"metadata": map[string]any{"name": spec.ID + "-1", "labels": map[string]any{
					"cnpg.io/cluster": spec.ID, "cnpg.io/podRole": "instance", "cnpg.io/instanceRole": "primary",
				}},
				"spec": map[string]any{"containers": []any{map[string]any{"name": "postgres", "image": tc.image}}},
				"status": map[string]any{
					"conditions":        []any{map[string]any{"type": "Ready", "status": tc.ready}},
					"containerStatuses": []any{map[string]any{"name": "postgres", "image": tc.actual, "imageID": "sha256:amd64-fixture", "state": map[string]any{"running": map[string]any{}}}},
				},
			}
			if got := prewarmPodsQualified(app, []map[string]any{pod}); got != tc.want {
				t.Errorf("pod qualification = %v, want %v", got, tc.want)
			}
		})
	}
	for _, tc := range []struct{ version, unavailable string }{
		{prewarmVersion, ""}, {"1.1", prewarmInstallHold}, {prewarmVersion, "Only trusted extensions are available with this login."},
	} {
		unavailable := tc.unavailable
		if tc.version != prewarmVersion {
			unavailable = ""
		}
		result := Extensions{prewarmQualified: true, Extensions: []Extension{{Name: prewarmName, DefaultVersion: tc.version, Unavailable: unavailable}}}
		if got := result.changeHold(result.Extensions[0], true); got != tc.unavailable {
			t.Errorf("version %s: %q, want %q", tc.version, got, tc.unavailable)
		}
	}
}

type prewarmWriterProbe struct {
	query     string
	qualified bool
	err       error
}

func (p *prewarmWriterProbe) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	p.query = query
	return p
}

func (p *prewarmWriterProbe) Scan(dest ...any) error {
	*dest[0].(*bool) = p.qualified
	return p.err
}

func TestExtensionPrewarmWriterProbeFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		qualified bool
		err       error
		want      bool
	}{
		{true, nil, true}, {false, nil, false}, {true, pgx.ErrNoRows, false},
	} {
		probe := &prewarmWriterProbe{qualified: tc.qualified, err: tc.err}
		if got := prewarmWriterQualified(t.Context(), probe); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
		for _, required := range []string{"'180007'", "x86_64-pc-linux-gnu", "'$system'", "'$libdir'", "NOT pg_catalog.pg_is_in_recovery()"} {
			if !strings.Contains(probe.query, required) {
				t.Errorf("writer check omits %q", required)
			}
		}
	}
}
