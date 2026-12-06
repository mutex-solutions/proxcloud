package project

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// The sandbox error contract (sandboxHTTPError; docs/managed-sandbox.md §3.1).
func TestSandboxHTTPError(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		ok     bool
	}{
		{"billing gate", errSandboxForbidden("the billing profile is suspended"), http.StatusForbidden, true},
		{"live quota", fmt.Errorf("%w: at most 10 sandboxes", sandbox.ErrQuotaExceeded), http.StatusTooManyRequests, true},
		{"not found", sandbox.ErrNotFound, http.StatusNotFound, true},
		{"gone during startup", &sandbox.StartupError{Progress: sandbox.StartupProgress{Phase: "control-plane", Reason: "sandbox disappeared during startup", Terminal: true}, Cause: sandbox.ErrNotFound}, http.StatusNotFound, true},
		{"resourcequota backstop", fmt.Errorf("sandbox: create: %w", &kamajik8s.APIError{Status: 403, Message: `sandboxes "sbx-1" is forbidden: exceeded quota: proxcloud-sandbox`}), http.StatusTooManyRequests, true},
		{"exec start failure", &kamajik8s.APIError{Status: 400, Message: "exec failed: executable file not found in $PATH"}, http.StatusBadRequest, true},
		{"k8s validation", &kamajik8s.APIError{Status: 422, Message: "spec.podTemplate: Invalid value"}, http.StatusBadRequest, true},
		{"rbac / other k8s", &kamajik8s.APIError{Status: 403, Message: "forbidden: User system:serviceaccount:proxcloud-system:proxcloud"}, http.StatusServiceUnavailable, true},
		{"cluster unreachable", fmt.Errorf("%w: dial tcp 10.0.0.1:6443: i/o timeout", kamajik8s.ErrUnreachable), http.StatusServiceUnavailable, true},
		{"anything else", errors.New("boom"), 0, false},
	}
	for _, c := range cases {
		status, msg, ok := sandboxHTTPError(c.err)
		if status != c.status || ok != c.ok || (ok && msg == "") {
			t.Errorf("%s: got (%d, %q, %v), want (%d, _, %v)", c.name, status, msg, ok, c.status, c.ok)
		}
	}
	// A create that ran out of time names the phase it stopped in, not only "deadline".
	startup := &sandbox.StartupError{Progress: sandbox.StartupProgress{Phase: "scheduling", Reason: "waiting for a schedulable node"}, Cause: context.DeadlineExceeded}
	if status, msg, _ := sandboxHTTPError(startup); status != http.StatusServiceUnavailable || msg != "sandbox startup scheduling: waiting for a schedulable node" {
		t.Errorf("startup deadline: got (%d, %q)", status, msg)
	}
	// An RBAC/internal message must not leak to the customer.
	if _, msg, _ := sandboxHTTPError(&kamajik8s.APIError{Status: 403, Message: "forbidden: User system:serviceaccount:x"}); msg != "sandboxes are not available" {
		t.Errorf("internal 403 leaked: %q", msg)
	}
}

// A create that names no template says so: the bare "template not usable" named no cause.
func TestCreateWithoutATemplateSaysWhatIsMissing(t *testing.T) {
	_, _, _, err := (&Handler{}).resolveRuntimeCreateTemplate(context.Background(), "p1", "")
	if !errors.Is(err, sandbox.ErrBadTemplate) || err.Error() != "template not usable: a template name of 1 to 128 characters is required" {
		t.Fatalf("no template: %v", err)
	}
}

// logsCluster is execCluster's sandbox with logs to give; it keeps the number of lines it was asked for.
type logsCluster struct {
	execCluster
	asked int
}

func (c *logsCluster) PodLogs(_ context.Context, _, _, _ string, tailLines int) (string, error) {
	c.asked = tailLines
	return "line\n", nil
}

// GET_LOGS above the documented maximum is answered, and the cluster is asked for the maximum only.
func TestSandboxLogsCapsTailLinesAtTheMaximum(t *testing.T) {
	cluster := &logsCluster{}
	h := &Handler{sandboxFor: func(*externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(cluster, sandbox.Config{}, "svc"), nil
	}}
	w := httptest.NewRecorder()
	h.sandboxLogs(w, httptest.NewRequest(http.MethodPost, "/", nil), &Project{ID: "p1"}, &externalservice.ExternalService{ID: "svc"},
		&cloud.CloudResource{ExternalID: "sbx-0123456789abcdef"}, map[string]any{"tailLines": float64(maxLogLines + 1)})
	if w.Code != http.StatusOK || cluster.asked != maxLogLines {
		t.Fatalf("got %d %s, asked the cluster for %d lines", w.Code, w.Body, cluster.asked)
	}
}
