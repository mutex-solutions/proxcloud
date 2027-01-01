//go:build integration

package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A stored credential of a provider goes only to the server it was entered for: a save with another address needs it again,
// on every route that takes the address. The answer of the metrics test does not repeat what the server replied.
func TestStoredCredentialStaysWithItsAddress(t *testing.T) {
	rig := newAttachRig(t)
	const original = `{"source":"prometheus","prometheus":{"url":"https://old.example/prometheus"}}`
	code, out := rig.do(t, http.MethodPost, "/admin/service", `{"name":"dns",
		"config":{"provider":"powerdns","apiUrl":"https://dns.example","region":"r1","metrics":`+original+`},
		"secret":{"apiKey":"stored-key"},"prometheusAuth":{"bearerToken":"stored-token"}}`)
	data, _ := out["data"].(map[string]any)
	id, _ := data["id"].(string)
	if code != http.StatusOK || id == "" || data["prometheusAuth"] != nil || data["secret"] != nil {
		t.Fatalf("create provider: status %d, expected an id and no credentials", code)
	}
	checkStored := func(key, want, cleared string) {
		t.Helper()
		row := rig.stored(t, id)
		secret, _ := row["secret"].(map[string]any)
		ciphertext, _ := secret[key].(string)
		if row["prometheusAuth"] != nil || secret[cleared] != nil || ciphertext == want || rig.enc.Decrypt(ciphertext) != want {
			t.Fatalf("expected only encrypted %s, not %s or prometheusAuth", key, cleared)
		}
	}
	checkStored("prometheusBearerToken", "stored-token", "prometheusBasicPassword")
	put := func(path, body string, want int) {
		t.Helper()
		code, out := rig.do(t, http.MethodPut, "/admin/service/"+id+path, body)
		if code != want || want == http.StatusBadRequest && !strings.Contains(fmt.Sprint(out), "Enter the credential again") {
			t.Fatalf("PUT /service/{id}%s: status %d, want %d with credential check", path, code, want)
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
		// Both connection saves take the same top-level credentials as the Metrics tab.
		put(path, `{"config":{"metrics":`+moved+`}},"prometheusAuth":{"bearerToken":"","basicPassword":"new-password"}}`, http.StatusBadRequest)
		put(path, `{"config":{"metrics":`+moved+`}},"prometheusAuth":{"bearerToken":"-","basicPassword":"new-password"}}`, http.StatusOK)
		checkStored("prometheusBasicPassword", "new-password", "prometheusBearerToken")
		put(path, `{"config":{"metrics":`+original+`},"prometheusAuth":{"basicPassword":"-","bearerToken":"stored-token"}}`, http.StatusOK)
		checkStored("prometheusBearerToken", "stored-token", "prometheusBasicPassword")
	}
	// Taking the address away first is no way round it.
	put("/metrics-config", `{"source":"none","prometheus":{"url":""}}`, http.StatusOK)
	put("/metrics-config", moved+`}`, http.StatusBadRequest)

	// Entered again, even the same one, it goes to the new address.
	put("", `{"config":{"apiUrl":"`+srv.URL+`"},"secret":{"apiKey":"stored-key"}}`, http.StatusOK)
	put("/metrics-config", moved+`,"prometheusAuth":{"bearerToken":"stored-token"}}`, http.StatusOK)
	put("/metrics-config", `{"source":"prometheus","prometheus":{"url":"`+srv.URL+`/prometheus"}}`, http.StatusOK)

	code, out = rig.do(t, http.MethodPost, "/admin/service/"+id+"/metrics-test", "")
	if text := fmt.Sprint(out); code != http.StatusOK || got != "Bearer stored-token" || !strings.Contains(text, "HTTP 401") || strings.Contains(text, "stored-token") {
		t.Fatalf("metrics test: status %d, expected authenticated request and redacted 401", code)
	}
}
