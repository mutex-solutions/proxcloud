package project

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/sandboxenv"
)

// execCluster holds one Ready sandbox whose runtime has answered that it has `sandbox-init -exec`; every command in
// it gets answer.
type execCluster struct {
	sandbox.K8sAPI
	answer kamajik8s.ExecResult
}

func (execCluster) GetCR(_ context.Context, _, _, _, _, name string) (map[string]any, error) {
	return map[string]any{
		"metadata": map[string]any{"name": name,
			"labels":      map[string]any{sandbox.LabelManagedBy: sandbox.ManagedByValue, sandbox.LabelService: "svc", sandbox.LabelProject: "p1"},
			"annotations": map[string]any{sandbox.AnnotationExecKill: "true"}},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
	}, nil
}

func (execCluster) MergePatchCR(context.Context, string, string, string, string, string, map[string]any) (map[string]any, error) {
	return nil, nil
}

func (c execCluster) Exec(context.Context, string, string, string, []string, []byte, int) (*kamajik8s.ExecResult, error) {
	return &c.answer, nil
}

// execOneSecond runs EXEC with a timeout of one second against a sandbox that answers answer; on the service's clock
// the command takes that second.
func execOneSecond(answer kamajik8s.ExecResult) *httptest.ResponseRecorder {
	ss := sandbox.NewWithAPI(execCluster{answer: answer}, sandbox.Config{}, "svc")
	at := time.Unix(0, 0)
	ss.SetNowForTest(func() time.Time { at = at.Add(time.Second); return at })
	h := &Handler{sandboxFor: func(*externalservice.ExternalService) (*sandbox.Service, error) { return ss, nil }}
	w := httptest.NewRecorder()
	h.sandboxExec(w, httptest.NewRequest(http.MethodPost, "/", nil), &Project{ID: "p1"}, &externalservice.ExternalService{ID: "svc"},
		&cloud.CloudResource{ExternalID: "sbx-0123456789abcdef"}, map[string]any{"cmd": "sleep 20", "timeoutSeconds": float64(1)})
	return w
}

// A command killed at its timeout answers 504 with what it wrote until then in errors.details.
func TestSandboxExecTimeoutCarriesTheOutputSoFar(t *testing.T) {
	w := execOneSecond(kamajik8s.ExecResult{Stdout: "so far", Stderr: "warned", ExitCode: sandboxenv.ExecTimedOut})
	var body struct {
		Errors struct {
			Code    int
			Details map[string]any
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"stdout": "so far", "stderr": "warned", "truncated": false}
	if w.Code != http.StatusGatewayTimeout || body.Errors.Code != http.StatusGatewayTimeout || fmt.Sprint(body.Errors.Details) != fmt.Sprint(want) {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}

// A command that did not run, here because the runtime no longer knows -exec, is a 503 to retry and no timeout.
func TestSandboxExecThatDidNotRunIsA503(t *testing.T) {
	w := execOneSecond(kamajik8s.ExecResult{ExitCode: 2, Stderr: sandboxenv.ExecUnknownPrefix + "s [\"-exec\"]\n"})
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "the command was not run: the sandbox's runtime changed; try again") {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}
