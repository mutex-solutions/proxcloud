package project

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

var errAPIAway = fmt.Errorf("%w: dial tcp 192.0.2.7:6443: i/o timeout", kamajik8s.ErrUnreachable)

// awayAPI is a database platform whose API server does not answer.
type awayAPI struct{ dbaas.K8sAPI }

func (awayAPI) GetApplication(context.Context, string, string) (map[string]any, error) {
	return nil, errAPIAway
}

func wantAway(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "does not answer right now") || strings.Contains(w.Body.String(), "192.0.2.7") {
		t.Fatalf("%d %s, want 503 with a sentence and no address", w.Code, w.Body)
	}
}

// An API server that does not answer is a 503 to try again, not an internal error; an answer that is worded already stays.
func TestPlatformAwayAnswers503(t *testing.T) {
	h, _, p, es, cr := readInvariantFixture(dbaas.EnginePostgreSQL, 1, false)
	away := dbaas.NewWithAPI(awayAPI{}, dbaas.Config{}, "service")
	h.dbaasFor = func(*externalservice.ExternalService) (*dbaas.Service, error) { return away, nil }
	wantAway(t, callReadInvariantAction(t, h, p, es, cr, "RESTART", map[string]any{}))

	w := httptest.NewRecorder()
	h.fail(w, fmt.Errorf("%w: %w", httpx.NewError(http.StatusConflict, http.StatusConflict, "worded"), errAPIAway))
	if w.Code != http.StatusConflict {
		t.Fatalf("a worded answer became %d %s", w.Code, w.Body)
	}
}
