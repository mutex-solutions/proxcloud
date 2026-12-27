package server

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestLoggerHidesMisplacedProjectBearer(t *testing.T) {
	bearer := "pct_" + strings.Repeat("a", 40)
	for _, path := range []string{
		"/api/v1/project/p/service-accounts/sa/access-tokens/" + bearer,
		"/api/v1/project/p/access-tokens/" + bearer,
		"/wrong/path/Bearer%20%70ct_" + bearer[4:] + "/extra",
	} {
		var log bytes.Buffer
		h := requestLogger(slog.New(slog.NewJSONHandler(&log, nil)))(http.NotFoundHandler())
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, path, nil))
		if strings.Contains(log.String(), bearer[4:]) || !strings.Contains(log.String(), "REDACTED") {
			t.Error("request log did not redact a project bearer")
		}
	}
}

func TestAccessLogRedactsPathTokens(t *testing.T) {
	for in, want := range map[string]string{
		"/api/v1/nocloud/abc123/user-data":            "/api/v1/nocloud/REDACTED/user-data",
		"/api/v1/download/abc123":                     "/api/v1/download/REDACTED",
		"/api/v1/console/abc123/websockify":           "/api/v1/console/REDACTED/websockify",
		"/api/v1/project-invites/abc123":              "/api/v1/project-invites/REDACTED",
		"/api/v1/project-invites/accept/abc123":       "/api/v1/project-invites/accept/REDACTED",
		"/api/v1/project-invites/decline/abc123":      "/api/v1/project-invites/decline/REDACTED",
		"/api/v1/organization-invites/abc123":         "/api/v1/organization-invites/REDACTED",
		"/api/v1/organization-invites/accept/abc123":  "/api/v1/organization-invites/accept/REDACTED",
		"/api/v1/project/6aee58/cloud/6aee59/action":  "/api/v1/project/6aee58/cloud/6aee59/action",
		"/api/v1/bill/6aee58/download/6aee59/receipt": "/api/v1/bill/6aee58/download/REDACTED/receipt",
	} {
		if got := redactPath(in); got != want {
			t.Errorf("%s = %s, want %s", in, got, want)
		}
	}
}
