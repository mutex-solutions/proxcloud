//go:build integration

package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A stored credential of a provider goes only to the server it was entered for: a save with another address needs it again,
// on every route that takes the address. The answer of the metrics test does not repeat what the server replied.
func TestStoredCredentialStaysWithItsAddress(t *testing.T) {
	rig := newAttachRig(t)
	row := dnsRow("dns", pgdoc.M{"metrics": pgdoc.M{"source": "prometheus", "prometheus": pgdoc.M{"url": "https://old.example/prometheus"}}})
	row["secret"] = pgdoc.M{"prometheusBearerToken": rig.enc.Encrypt("stored-token"), "apiKey": rig.enc.Encrypt("stored-key")}
	mustInsert(t, rig.db, "externalService", row)
	put := func(path, body string, want int) {
		t.Helper()
		code, out := rig.do(t, http.MethodPut, "/admin/service/dns"+path, body)
		if code != want || want == http.StatusBadRequest && !strings.Contains(fmt.Sprint(out), "Enter the credential again") {
			t.Fatalf("PUT %s %s: %d %v, want %d", path, body, code, out, want)
		}
	}
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, got)
	}))
	defer srv.Close()

	moved := `{"source":"prometheus","prometheus":{"url":"` + srv.URL + `"}`
	put("/metrics-config", moved+`,"prometheusAuth":{"bearerToken":""}}`, http.StatusBadRequest)
	for _, path := range []string{"", "/update"} {
		put(path, `{"config":{"metrics":`+moved+`}}}`, http.StatusBadRequest)
		put(path, `{"config":{"apiUrl":"`+srv.URL+`"},"secret":{"apiKey":""}}`, http.StatusBadRequest)
	}
	// Taking the address away first is no way round it.
	put("/metrics-config", `{"source":"none","prometheus":{"url":""}}`, http.StatusOK)
	put("/metrics-config", moved+`}`, http.StatusBadRequest)

	// Entered again, even the same one, it goes to the new address.
	put("", `{"config":{"apiUrl":"`+srv.URL+`"},"secret":{"apiKey":"stored-key"}}`, http.StatusOK)
	put("/metrics-config", moved+`,"prometheusAuth":{"bearerToken":"stored-token"}}`, http.StatusOK)
	put("/metrics-config", `{"source":"prometheus","prometheus":{"url":"`+srv.URL+`/prometheus"}}`, http.StatusOK)

	code, out := rig.do(t, http.MethodPost, "/admin/service/dns/metrics-test", "")
	if text := fmt.Sprint(out); code != http.StatusOK || got != "Bearer stored-token" || !strings.Contains(text, "HTTP 401") || strings.Contains(text, "stored-token") {
		t.Fatalf("metrics test: %d %v, the server got %q", code, out, got)
	}
}
