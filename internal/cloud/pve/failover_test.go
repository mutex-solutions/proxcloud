package pve

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/observability"
)

func TestUpstreamMetricsCountEachAttempt(t *testing.T) {
	m := observability.NewMetrics("test")
	defer observability.Use(observability.Current())
	observability.Use(m)
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/version": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"version":"9"}}`))
		},
		"POST /api2/json/nodes/node/storage/iso/upload": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(403)
		},
	})
	c.bases = append([]string{deadURL(t)}, c.bases...)
	if _, err := c.Version(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UploadISO(t.Context(), "node", "iso", "test.iso", nil); !IsForbidden(err) {
		t.Fatalf("expected refused upload: %v", err)
	}
	token := strings.Repeat("t", 32)
	r := httptest.NewRequest("GET", "/metrics", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	m.Handler(token).ServeHTTP(w, r)
	for _, outcome := range []string{"network", "ok", "4xx"} {
		if !strings.Contains(w.Body.String(), `proxcloud_upstream_request_duration_seconds_count{outcome="`+outcome+`",system="pve"} 1`+"\n") {
			t.Errorf("want one %s attempt", outcome)
		}
	}
}

// deadURL is an endpoint nothing listens on: port 1 (tcpmux), which no unprivileged test server can bind. Not a port
// freed from a closed listener: another test's server can be given that port and answer in its place.
func deadURL(*testing.T) string { return "http://127.0.0.1:1" }

func TestFailsOverToAnotherEndpointAndRemembersIt(t *testing.T) {
	hits := 0
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"data":{"version":"9.2"}}`))
	}))
	defer live.Close()
	cfg := Config{APIURL: deadURL(t), APIURLs: []string{live.URL}, TokenID: "t", Secret: "s"}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Version(context.Background()); err != nil {
		t.Fatalf("no failover: %v", err)
	}
	// A new client, as every request gets, starts at the one that answered.
	c2, _ := New(cfg)
	if c2.goodIndex() != 1 || c2.BaseURL() != live.URL+"/api2/json" {
		t.Fatalf("goodIndex = %d, base %s", c2.goodIndex(), c2.BaseURL())
	}
	// A refused connection never sent the request, so a mutation may move on too.
	c3, _ := New(Config{APIURL: deadURL(t), APIURLs: []string{live.URL}, TokenID: "t", Secret: "s"})
	if err := c3.post(context.Background(), "/x", nil, nil); err != nil {
		t.Fatalf("post did not fail over: %v", err)
	}
}

func TestMutationIsNotRetriedOnceSent(t *testing.T) {
	second := 0
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	}))
	defer broken.Close()
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { second++ }))
	defer other.Close()
	c, _ := New(Config{APIURL: broken.URL, APIURLs: []string{other.URL}, TokenID: "t", Secret: "s"})
	if err := c.post(context.Background(), "/x", nil, nil); err == nil {
		t.Fatal("expected the broken connection to surface")
	}
	if second != 0 {
		t.Fatal("a mutation that may have run was sent again")
	}
	if err := c.get(context.Background(), "/x", nil, nil); err != nil || second != 1 {
		t.Fatalf("a read should fail over: %v, %d", err, second)
	}
}
