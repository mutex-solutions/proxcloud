package ironic

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSelectedNodeRead(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	const body = `{"uuid":"` + id + `","name":"metal-m1","provision_state":"manageable","power_state":"power off","target_provision_state":null,"target_power_state":null,"maintenance":false}`
	for _, tc := range []struct {
		label, version, body string
		status               int
		ok, pending          bool
	}{
		{"ordinary", Version, body, 200, true, false}, {"pending", Version, strings.Replace(body, "null", `"active"`, 1), 200, true, true},
		{"accepted", Version, body, 202, false, false}, {"redirect", Version, body, 302, false, false}, {"downgrade", "1.1", body, 200, false, false},
		{"missing maintenance", Version, strings.Replace(body, `,"maintenance":false`, "", 1), 200, false, false},
		{"missing target", Version, strings.Replace(body, `,"target_power_state":null`, "", 1), 200, false, false},
		{"extra document", Version, body + "{}", 200, false, false}, {"oversize", Version, body + strings.Repeat(" ", 8192), 200, false, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			calls := 0
			c := Client{origin: "http://ironic-gateway", http: newClient(transport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "GET" || r.URL.Path != "/v1/nodes/"+id || r.URL.Query().Get("fields") != fields || r.Header.Get(versionHeader) != Version {
					t.Fatal("unexpected API request", r.Method, r.URL)
				}
				h := http.Header{}
				h.Set(versionHeader, tc.version)
				h.Set("Location", "http://other.invalid/")
				return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			}))}
			n, err := c.Node(context.Background(), id)
			if (err == nil) != tc.ok || n.Pending != tc.pending || calls != 1 {
				t.Fatalf("read = %+v %v calls=%d", n, err, calls)
			}
			if _, err = c.Node(context.Background(), "node/name"); err == nil || calls != 1 {
				t.Fatal("non-UUID reached transport")
			}
		})
	}
}
