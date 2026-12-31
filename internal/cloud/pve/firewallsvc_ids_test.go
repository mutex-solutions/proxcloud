package pve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type firewallGroupTransport func(*http.Request) (*http.Response, error)

func (f firewallGroupTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// exactGroupService serves ListFirewallGroups from a fixture over a fake HTTP transport.
func exactGroupService(t *testing.T, groups string, calls *[]string) *Service {
	t.Helper()
	c, err := New(Config{APIURL: "https://pve.invalid", TokenID: "proxcloud@pve!t1", Secret: "sec"})
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = firewallGroupTransport(func(r *http.Request) (*http.Response, error) {
		if calls != nil {
			*calls = append(*calls, r.Method+" "+r.URL.Path)
		}
		if r.Method != http.MethodGet || r.URL.Path != "/api2/json/cluster/firewall/groups" {
			return nil, fmt.Errorf("unexpected provider call %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK, Status: "200 OK", Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(groups)), Request: r,
		}, nil
	})
	return &Service{C: c, PoolPrefix: "pc-"}
}

func TestServerSecurityGroupIDsExactSelection(t *testing.T) {
	const groups = `{"data":[
		{"group":"gshadow1","comment":"st:p1:gweb0002"},
		{"group":"gweba001","comment":"st:p1:web"},
		{"group":"gweb0002","comment":"st:p1:web"},
		{"group":"gdb00001","comment":"st:p1:db"},
		{"group":"gfor0001","comment":"st:p2:web"},
		{"group":"gunm0001","comment":"hand-made"},
		{"group":"gk8s0001","comment":"st:p1:k8s-cluster1"},
		{"group":"gname001","comment":"st:p1:gmiss001"}
	]}`
	var calls []string
	s := exactGroupService(t, groups, &calls)
	got, err := s.ServerSecurityGroupIDs(context.Background(), "p1", []string{"gweb0002", "gdb00001", "gweba001"})
	if err != nil || len(got) != 3 || got[0] != "gweb0002" || got[1] != "gdb00001" || got[2] != "gweba001" {
		t.Fatalf("got %v, %v; want exact ids in order", got, err)
	}
	if len(calls) != 1 || calls[0] != "GET /api2/json/cluster/firewall/groups" {
		t.Fatalf("calls = %v; want one group list read and no default-group write", calls)
	}
}

func TestServerSecurityGroupIDsRefusesWithoutFallback(t *testing.T) {
	const groups = `{"data":[
		{"group":"gweba001","comment":"st:p1:web"},
		{"group":"gfor0001","comment":"st:p2:web"},
		{"group":"gunm0001","comment":"hand-made"},
		{"group":"gk8s0001","comment":"st:p1:k8s-cluster1"},
		{"group":"gname001","comment":"st:p1:gmiss001"}
	]}`
	longBad := strings.Repeat("x", 4096)
	tests := []struct {
		name     string
		ids      []string
		notFound string
		invalid  bool
	}{
		{"empty does not fall back to default", nil, "", true},
		{"display name is not an id", []string{"web"}, "", true},
		{"malformed id", []string{"g123"}, "", true},
		{"long malformed id is not echoed", []string{longBad}, "", true},
		{"repeated id", []string{"gweba001", "gweba001"}, "", true},
		{"missing id", []string{"gabsent1"}, "gabsent1", false},
		{"missing id not matched by group name", []string{"gmiss001"}, "gmiss001", false},
		{"another project's id", []string{"gfor0001"}, "gfor0001", false},
		{"unmanaged id", []string{"gunm0001"}, "gunm0001", false},
		{"worker group id", []string{"gk8s0001"}, "", true},
		{"valid then missing omits fallback", []string{"gweba001", "gmiss001"}, "gmiss001", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			s := exactGroupService(t, groups, &calls)
			got, err := s.ServerSecurityGroupIDs(context.Background(), "p1", tt.ids)
			if err == nil {
				t.Fatalf("got %v, nil; want refusal", got)
			}
			if got != nil {
				t.Fatalf("got partial result %v with err %v", got, err)
			}
			if tt.notFound != "" {
				var nf *SecurityGroupNotFoundError
				if !errors.As(err, &nf) || nf.Ref != tt.notFound {
					t.Fatalf("err = %v; want not-found %q", err, tt.notFound)
				}
			}
			if tt.invalid {
				var inv *SecurityGroupInvalidError
				if !errors.As(err, &inv) || inv.Msg == "" {
					t.Fatalf("err = %v; want SecurityGroupInvalidError", err)
				}
				if tt.name == "long malformed id is not echoed" && strings.Contains(err.Error(), longBad) {
					t.Fatalf("refusal echoed the raw malformed id")
				}
			}
			for _, c := range calls {
				if strings.HasPrefix(c, "POST ") || strings.Contains(c, "/firewall/groups/") {
					t.Fatalf("refusal touched the provider: %v", calls)
				}
			}
		})
	}
}

func TestServerSecurityGroupIDsRefusesDuplicateLiveGroupRows(t *testing.T) {
	const groups = `{"data":[
		{"group":"gdup0001","comment":"st:p1:web"},
		{"group":"gdup0001","comment":"st:p1:db"}
	]}`
	var calls []string
	s := exactGroupService(t, groups, &calls)
	got, err := s.ServerSecurityGroupIDs(context.Background(), "p1", []string{"gdup0001"})
	if err == nil || got != nil {
		t.Fatalf("got %v, %v; want refusal for ambiguous live group rows", got, err)
	}
	var nf *SecurityGroupNotFoundError
	if !errors.As(err, &nf) || nf.Ref != "gdup0001" {
		t.Fatalf("err = %v; want not-found gdup0001", err)
	}
}
