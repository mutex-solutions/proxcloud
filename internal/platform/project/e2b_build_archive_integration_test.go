//go:build integration

package project

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// Embedding the API keeps this test focused on the methods syncBuild actually uses.
type archiveBuildAPI struct {
	sandbox.K8sAPI
	pod       map[string]any
	failLogs  bool
	blockLogs bool
	deleted   bool
}

func (f *archiveBuildAPI) GetCore(context.Context, string, string, string) (map[string]any, error) {
	return f.pod, nil
}
func (f *archiveBuildAPI) DeleteCoreUID(ctx context.Context, plural, ns, name, uid string) error {
	if f.pod != nil && plural == "pods" && f.pod["metadata"].(map[string]any)["uid"] != uid {
		return errors.New("UID precondition failed")
	}
	return f.DeleteCore(ctx, plural, ns, name)
}
func (f *archiveBuildAPI) DeleteCore(_ context.Context, plural, _, _ string) error {
	if plural == "pods" {
		f.deleted, f.pod = true, nil
	}
	return nil
}
func (f *archiveBuildAPI) PodLogs(context.Context, string, string, string, int) (string, error) {
	return "deliberate stderr\n", nil
}
func (f *archiveBuildAPI) PodLogPrefix(ctx context.Context, _, _, _ string, _ int) (string, bool, error) {
	if f.blockLogs {
		<-ctx.Done()
		return "", false, ctx.Err()
	}
	if f.failLogs {
		return "", false, errors.New("internal cluster address")
	}
	const prefix = "2026-11-09T00:00:00Z starting\n"
	if f.pod["status"].(map[string]any)["phase"] == "Running" {
		return prefix, false, nil
	}
	return prefix + "2026-11-09T00:00:01Z deliberate stderr\n", false, nil
}

func TestBuildStatusIncludesTerminalOutput(t *testing.T) {
	h, ctx, router := consoleSessionFixture(t)
	for _, tc := range []struct {
		name, want string
	}{
		{"failure", sandbox.BuildError},
		{"success", sandbox.BuildReady},
		{"unreadable", sandbox.BuildError},
		{"timeout", sandbox.BuildError},
		{"console", sandbox.BuildError},
		{"older-replica", sandbox.BuildError},
		{"older-replica-timeout", sandbox.BuildError},
		{"snapshot", sandbox.BuildReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage, phase := "kaniko", "Failed"
			exit := map[string]any{"exitCode": 7, "reason": "Error"}
			if tc.want == sandbox.BuildReady {
				stage, phase = "push", "Succeeded"
				exit = map[string]any{"exitCode": 0, "message": "sha256:" + strings.Repeat("a", 64)}
			}
			container := map[string]any{"name": stage, "state": map[string]any{"running": map[string]any{}}}
			status := map[string]any{"phase": "Running", "containerStatuses": []any{container}}
			f := &archiveBuildAPI{pod: map[string]any{
				"metadata": map[string]any{"labels": map[string]any{sandbox.LabelProject: "p", sandbox.LabelManagedBy: sandbox.ManagedByValue, sandbox.LabelBuild: "b"}},
				"status":   status,
			}}
			c := &e2bCaller{proj: &Project{ID: "p"}, es: &externalservice.ExternalService{ID: "svc"}, ss: sandbox.NewWithAPI(f, sandbox.Config{Envd: true, Domain: "sandbox.example.org"}, "svc")}
			h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) { return c.ss, nil }
			tpl := &sandboxTemplateDoc{ID: tc.name, ProjectID: "p", ServiceID: "svc", Name: tc.name, Builds: []templateBuild{{BuildID: "b", Status: sandbox.BuildBuilding}}}
			if tc.name == "snapshot" {
				tpl.Kind = "snapshot"
			}
			if err := h.sbTemplates.Upsert(ctx, tpl.ID, tpl); err != nil {
				t.Fatal(err)
			}
			// A running capture just preceded the pod's exit. The SDK stops at the next reply.
			h.syncBuild(ctx, c, tpl, &tpl.Builds[0])
			if len(tpl.Builds[0].Logs) != 1 {
				t.Fatal("missing running prefix")
			}
			status["phase"], container["state"] = phase, map[string]any{"terminated": exit}
			f.failLogs = tc.name == "unreadable"
			f.blockLogs = strings.HasSuffix(tc.name, "timeout")
			unavailable := f.failLogs || f.blockLogs
			if strings.HasPrefix(tc.name, "older-replica") {
				_, _, err := h.finishBuild(ctx, tpl.ProjectID, tpl.ID, "b", func(_ *sandboxTemplateDoc, b *templateBuild) { b.Status = tc.want }, nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			w := httptest.NewRecorder()
			if tc.name == "console" {
				w = consoleSessionRequest(router, ctx, "owner-p", "GET", "/project/p/sandbox-templates/console/builds/b/logs?logsOffset=1", "")
			} else {
				poll, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				r := httptest.NewRequestWithContext(poll, "GET", "/templates/"+tpl.ID+"/builds/b/status?logsOffset=1", nil)
				h.e2bTemplateBuildStatus(w, consoleE2BRequest(r, c, tpl.ID, "b", nil))
				if poll.Err() != nil {
					t.Fatalf("log capture exhausted the status request: %s", w.Body.String())
				}
			}
			body := w.Body.String()
			if w.Code != 200 || !strings.Contains(body, `"status":"`+tc.want+`"`) || strings.Contains(body, "starting") {
				t.Fatalf("first terminal response: %d %s", w.Code, body)
			}
			if unavailable {
				if !strings.Contains(body, `"logsUnavailable":true`) || !strings.Contains(body, "capture will be retried") || strings.Contains(body, "internal cluster address") {
					t.Fatal(body)
				}
			} else if !strings.Contains(body, `"logs":["[`+stage+`] 2026-11-09T00:00:01Z deliberate stderr"]`) || !strings.Contains(body, `"nextLogsOffset":2`) {
				t.Fatal(body)
			}
			// A competing poll still has the running copy. It must adopt the winner's
			// output without counting another capture toward archive stability.
			f.blockLogs = false
			h.syncBuild(ctx, c, tpl, &tpl.Builds[0])
			b := tpl.Builds[0]
			if b.Status != tc.want || b.Diagnostics.TerminalAttempts != 1 || b.Diagnostics.ArchivedAt != nil || b.Diagnostics.LogsUnavailable != unavailable || !unavailable && len(b.Logs) != 2 {
				t.Fatalf("stale poll: %+v", b)
			}
		})
	}
}

func TestBuildArchiveSurvivesCleanupAndRestart(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("archive"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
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
	h := &Handler{sbTemplates: db.C("sandbox_templates"), cloud: cloud.NewRepo(db)}
	_ = h.sbTemplates.Ensure(ctx)
	_ = db.C("cloudResource").Ensure(ctx)
	f := &archiveBuildAPI{failLogs: true, pod: map[string]any{
		"metadata": map[string]any{"name": sandbox.BuildResourceID("b1"), "uid": "archive-worker", "labels": map[string]any{sandbox.LabelProject: "p1", sandbox.LabelManagedBy: sandbox.ManagedByValue, sandbox.LabelBuild: "b1", sandbox.LabelTemplateID: "t1"}},
		"status":   map[string]any{"phase": "Failed", "initContainerStatuses": []any{map[string]any{"name": "kaniko", "state": map[string]any{"terminated": map[string]any{"exitCode": 2, "reason": "Error"}}}}},
	}}
	c := &e2bCaller{proj: &Project{ID: "p1"}, es: &externalservice.ExternalService{ID: "s1"}, ss: sandbox.NewWithAPI(f, sandbox.Config{}, "s1")}
	now := time.Now().UTC()
	tpl := &sandboxTemplateDoc{ID: "t1", ProjectID: "p1", Name: "app", Tags: map[string]string{}, Builds: []templateBuild{{BuildID: "b1", Status: sandbox.BuildBuilding, CreatedAt: &now}}}
	if err := h.sbTemplates.Upsert(ctx, tpl.ID, tpl); err != nil {
		t.Fatal(err)
	}
	h.syncBuild(ctx, c, tpl, &tpl.Builds[0])
	if b := &tpl.Builds[0]; b.Status != sandbox.BuildError || !b.Diagnostics.LogsUnavailable || f.deleted {
		t.Fatalf("first failure: %+v", b)
	}
	past := now.Add(-3 * time.Minute)
	tpl.Builds[0].Diagnostics.LastCaptureAt, tpl.Builds[0].FinishedAt = &past, &past
	if err := h.saveTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	f.failLogs = false
	h.syncBuild(ctx, c, tpl, &tpl.Builds[0])
	if f.deleted {
		t.Fatal("recovered terminal output was not confirmed")
	}
	tpl.Builds[0].Diagnostics.LastCaptureAt = &past
	if err := h.saveTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	h.syncBuild(ctx, c, tpl, &tpl.Builds[0])
	if !f.deleted || tpl.Builds[0].Diagnostics.ArchivedAt == nil || tpl.Builds[0].Diagnostics.CleanedAt == nil || buildNeedsSync(&tpl.Builds[0]) {
		t.Fatal("successful durable recapture did not authorize cleanup")
	}
	// A newly constructed handler reads the archive, not a process-local buffer/pod.
	restarted := &Handler{sbTemplates: db.C("sandbox_templates")}
	r := httptest.NewRequest("GET", "/templates/t1/builds/b1/status?logsOffset=1", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("templateID", "t1")
	rctx.URLParams.Add("buildID", "b1")
	r = r.WithContext(context.WithValue(context.WithValue(r.Context(), chi.RouteCtxKey, rctx), e2bCtxKey{}, c))
	w := httptest.NewRecorder()
	restarted.e2bTemplateBuildStatus(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "deliberate stderr") || strings.Contains(w.Body.String(), "starting") {
		t.Fatalf("archive response: %d %s", w.Code, w.Body.String())
	}
}
