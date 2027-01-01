package admin

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// applyMetrics drives the named apply closure the way serviceFieldSet would (body → doc
// mutation), without the repo. nil esSvc → setSecretLeaf stores plaintext (same fallback the
// connection-save path uses), which is exactly what these at-rest assertions want to see.
func applyMetrics(t *testing.T, doc pgdoc.M, body string) *httpx.HTTPError {
	t.Helper()
	req := httptest.NewRequest("PUT", "/service/svc-1/metrics-config", strings.NewReader(body))
	return (&Handler{}).applyMetricsConfig(req, doc)
}

func promCfgOf(t *testing.T, doc pgdoc.M) map[string]any {
	t.Helper()
	cfg, _ := doc["config"].(pgdoc.M)
	m, _ := cfg["metrics"].(pgdoc.M)
	p, _ := m["prometheus"].(map[string]any)
	if p == nil {
		if pm, ok := m["prometheus"].(pgdoc.M); ok {
			p = pm
		}
	}
	return p
}

// TestMetricsConfigMergeSemantics: a source-only toggle must NOT wipe the stored prometheus
// connection config — switching none→prometheus and back keeps the URL.
func TestMetricsConfigMergeSemantics(t *testing.T) {
	doc := pgdoc.M{"config": pgdoc.M{"metrics": map[string]any{
		"source":     "prometheus",
		"prometheus": map[string]any{"url": "https://mimir.example/prometheus", "schema": "libvirt-exporter"},
	}}}
	if err := applyMetrics(t, doc, `{"source":"none"}`); err != nil {
		t.Fatalf("toggle to none: %v", err)
	}
	if p := promCfgOf(t, doc); p["url"] != "https://mimir.example/prometheus" {
		t.Fatalf("stored prometheus config wiped by source toggle: %#v", p)
	}
	if err := applyMetrics(t, doc, `{"source":"prometheus"}`); err != nil {
		t.Fatalf("toggle back to prometheus with stored url must pass: %v", err)
	}
}

// TestMetricsConfigValidationMatrix: every save-time guard.
func TestMetricsConfigValidationMatrix(t *testing.T) {
	cases := []struct {
		name, body, wantErr string
	}{
		{"bad-source", `{"source":"graphite"}`, "source must be one of"},
		{"prometheus-without-url", `{"source":"prometheus"}`, "url is required"},
		{"non-http-url", `{"source":"prometheus","prometheus":{"url":"mimir.example"}}`, "http(s)"},
		{"userinfo-url", `{"source":"prometheus","prometheus":{"url":"https://u:p@mimir.example"}}`, "prometheusAuth"},
		{"authorization-header", `{"source":"prometheus","prometheus":{"url":"https://m.example","headers":{"authorization":"Bearer x"}}}`, "prometheusAuth"},
		{"key-header", `{"source":"prometheus","prometheus":{"url":"https://m.example","headers":{"X-Api-Key":"s3cret"}}}`, "prometheusAuth"},
		{"cookie-header", `{"source":"prometheus","prometheus":{"url":"https://m.example","headers":{"Cookie":"a=b"}}}`, "prometheusAuth"},
		{"unreadable-url", `{"source":"prometheus","prometheus":{"url":"https://u:p%@mimir.example"}}`, "http(s)"},
		{"bad-schema", `{"source":"prometheus","prometheus":{"url":"https://m.example","schema":"nope"}}`, "schema must be one of"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := applyMetrics(t, pgdoc.M{}, c.body)
			if err == nil || !strings.Contains(err.Msg, c.wantErr) {
				t.Fatalf("want error containing %q, got %v", c.wantErr, err)
			}
		})
	}
	// The happy path with a full block.
	doc := pgdoc.M{}
	if err := applyMetrics(t, doc,
		`{"source":"prometheus","prometheus":{"url":"https://m.example/prometheus","schema":"libvirt-exporter","headers":{"X-Scope-OrgID":"tenant-a"}}}`); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	p := promCfgOf(t, doc)
	if p["url"] != "https://m.example/prometheus" {
		t.Fatalf("url not stored: %#v", p)
	}
	if hs, _ := p["headers"].(pgdoc.M); hs["X-Scope-OrgID"] != "tenant-a" {
		t.Fatalf("tenant header not stored: %#v", p["headers"])
	}
}

// TestMetricsConfigSecretLeaves: blank keeps, value sets, "-" clears — on the encrypted
// secret leaves (plaintext here because esSvc is nil; the encrypt branch is the same
// EncryptSecret call every other secret-writing PUT uses).
func TestMetricsConfigSecretLeaves(t *testing.T) {
	doc := pgdoc.M{"config": pgdoc.M{"metrics": map[string]any{
		"source": "none", "prometheus": map[string]any{"url": "https://m.example"},
	}}}
	if err := applyMetrics(t, doc, `{"source":"none","prometheusAuth":{"bearerToken":"tok1"}}`); err != nil {
		t.Fatalf("set token: %v", err)
	}
	secret := doc["secret"].(pgdoc.M)
	if secret["prometheusBearerToken"] != "tok1" {
		t.Fatalf("token not stored: %#v", secret)
	}
	if _, ok := secret["prometheusBasicPassword"]; ok {
		t.Fatalf("blank password must not be written")
	}
	if err := applyMetrics(t, doc, `{"source":"none","prometheusAuth":{"bearerToken":""}}`); err != nil {
		t.Fatalf("blank keep: %v", err)
	}
	if secret["prometheusBearerToken"] != "tok1" {
		t.Fatalf("blank must keep the stored token: %#v", secret)
	}
	if err := applyMetrics(t, doc, `{"source":"none","prometheusAuth":{"bearerToken":"-"}}`); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if _, ok := secret["prometheusBearerToken"]; ok {
		t.Fatalf("\"-\" must clear the stored token: %#v", secret)
	}
}

// The connection save and the create take the whole config.metrics block, so they hold it to the same rule. A block that
// comes back as it is stored passes: a row from before the rule keeps working.
func TestMetricsBlockCarriesNoCredential(t *testing.T) {
	save := func(doc pgdoc.M, metrics string) *httpx.HTTPError {
		req := httptest.NewRequest("PUT", "/service/svc-1", strings.NewReader(`{"config":{"metrics":`+metrics+`}}`))
		return (&Handler{}).applyServiceConnectionBody(req, doc)
	}
	old := `{"source":"prometheus","prometheus":{"url":"https://m.example","headers":{"Authorization":"Bearer x"}}}`
	for metrics, refused := range map[string]bool{
		old: true,
		`{"source":"prometheus","prometheus":{"url":"https://u:p@m.example"}}`:                                  true,
		`{"source":"prometheus","prometheus":{"url":"https://m.example","headers":{"X-Scope-OrgID":"tenant"}}}`: false,
	} {
		if err := save(pgdoc.M{"config": pgdoc.M{"provider": "powerdns"}}, metrics); (err != nil) != refused {
			t.Errorf("connection save of %s: %v", metrics, err)
		}
		if !refused {
			continue
		}
		var block map[string]any
		_ = json.Unmarshal([]byte(metrics), &block)
		if _, err := (&Handler{}).createExternalService(t.Context(), map[string]any{"name": "p", "config": map[string]any{"provider": "powerdns", "metrics": block}}); err == nil || !strings.Contains(err.Error(), "prometheusAuth") {
			t.Errorf("create with %s: %v", metrics, err)
		}
		if err := save(pgdoc.M{"config": pgdoc.M{"provider": "powerdns", "metrics": block}}, metrics); err != nil {
			t.Errorf("a stored block sent back unchanged: %v", err)
		}
	}
}

// What counts as another server for a stored credential.
func TestMovedCredential(t *testing.T) {
	for _, tc := range []struct {
		was, now string
		refused  bool
	}{
		{"https://m.example", "https://M.example:443/prometheus", false},
		{"https://m.example", "", false},
		{"https://m.example", "https://other.example", true},
		{"https://m.example", "http://m.example", true},
		{"https://m.example", "https://m.example:8443", true},
		{"https://m.example", "https://m.example@other.example", true},
		{"", "https://other.example", true},
	} {
		row := func(address, secret string) pgdoc.M {
			return pgdoc.M{"config": pgdoc.M{"apiUrl": address}, "secret": pgdoc.M{"apiKey": secret}}
		}
		if err := movedCredentialErr(sentCredentials(row(tc.was, "a")), sentCredentials(row(tc.now, "a"))); (err != nil) != tc.refused {
			t.Errorf("%q to %q: %v", tc.was, tc.now, err)
		}
		for _, secret := range []string{"", "b"} {
			if err := movedCredentialErr(sentCredentials(row(tc.was, "a")), sentCredentials(row(tc.now, secret))); err != nil {
				t.Errorf("%q to %q with the secret %q: %v", tc.was, tc.now, secret, err)
			}
		}
	}
}

// The accounts of the template registry go to the host that config.sandbox.templateRegistry names.
func TestMovedTemplateRegistry(t *testing.T) {
	row := func(registry, gc, mirror string) pgdoc.M {
		return pgdoc.M{"config": pgdoc.M{"provider": "sandbox", "sandbox": pgdoc.M{"templateRegistry": registry}},
			"secret": pgdoc.M{"registryGcPassword": gc, "registryMirror": mirror}}
	}
	was := row("registry.example:5443/t", "a", "b")
	for name, tc := range map[string]struct {
		now     pgdoc.M
		refused bool
	}{
		"another path":             {row("registry.example:5443/other", "a", "b"), false},
		"no registry":              {row("", "a", "b"), false},
		"another host":             {row("other.example/t", "a", "b"), true},
		"only one entered again":   {row("other.example/t", "a2", "b"), true},
		"both entered again":       {row("other.example/t", "a2", "b2"), false},
		"another port of the host": {row("registry.example/t", "a", "b"), true},
	} {
		if err := movedCredentialErr(sentCredentials(was), sentCredentials(tc.now)); (err != nil) != tc.refused {
			t.Errorf("%s: %v", name, err)
		}
	}
}
