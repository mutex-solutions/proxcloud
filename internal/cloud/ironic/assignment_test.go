package ironic

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestAssignedNodeRequiresSelectedInstance(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		extra, want string
		ok          bool
	}{{`,"instance_uuid":"` + id + `"`, id, true}, {`,"instance_uuid":null`, "", true}, {``, "", false}, {`,"instance_uuid":""`, "", false}} {
		c := Client{origin: "http://ironic-gateway", http: newClient(transport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.Query().Get("fields") != fields+",instance_uuid" {
				t.Fatal(r.Method, r.URL)
			}
			h := http.Header{}
			h.Set(versionHeader, Version)
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(`{"uuid":"` + id + `","name":"metal-m1","provision_state":"active","power_state":"power off","target_provision_state":null,"target_power_state":null,"maintenance":false` + tc.extra + `}`))}, nil
		}))}
		_, owner, err := c.AssignedNode(context.Background(), id)
		if (err == nil) != tc.ok || owner != tc.want {
			t.Fatalf("%q: %q %v", tc.extra, owner, err)
		}
	}
}
