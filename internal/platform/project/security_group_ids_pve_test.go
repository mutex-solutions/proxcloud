package project

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func TestPVESecurityGroupIDsParse(t *testing.T) {
	tests := []struct {
		name    string
		data    map[string]any
		present bool
		ids     []string
		errPart string
	}{
		{"absent keeps legacy path", map[string]any{"securityGroupNames": []any{"web"}}, false, nil, ""},
		{"valid json array", map[string]any{"securityGroupIds": []any{"gweb1234", "gdb05678"}}, true, []string{"gweb1234", "gdb05678"}, ""},
		{"valid with other gates", map[string]any{"securityGroupIds": []any{"gweb1234"}, "egressPolicy": "deny", "gpuSameSocket": true}, true, []string{"gweb1234"}, ""},
		{"null", map[string]any{"securityGroupIds": nil}, true, nil, "non-empty array"},
		{"empty", map[string]any{"securityGroupIds": []any{}}, true, nil, "non-empty array"},
		{"not array", map[string]any{"securityGroupIds": "gweb1234"}, true, nil, "non-empty array"},
		{"non string element", map[string]any{"securityGroupIds": []any{"gweb1234", 7}}, true, nil, "array of security group IDs"},
		{"bad format handed to resolver", map[string]any{"securityGroupIds": []any{"web"}}, true, []string{"web"}, ""},
		{"duplicate handed to resolver", map[string]any{"securityGroupIds": []any{"gweb1234", "gweb1234"}}, true, []string{"gweb1234", "gweb1234"}, ""},
		{"valid before a malformed id", map[string]any{"securityGroupIds": []any{"gweb1234", "not-an-id"}}, true, []string{"gweb1234", "not-an-id"}, ""},
		{"both fields", map[string]any{"securityGroupIds": []any{"gweb1234"}, "securityGroupNames": []any{"web"}}, true, nil, "not both"},
		{"both fields empty names", map[string]any{"securityGroupIds": []any{"gweb1234"}, "securityGroupNames": []any{}}, true, nil, "not both"},
		{"both fields null names", map[string]any{"securityGroupIds": []any{"gweb1234"}, "securityGroupNames": nil}, true, nil, "not both"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ids, present, herr := pveSecurityGroupIDs(tt.data)
			if present != tt.present {
				t.Fatalf("present = %v; want %v", present, tt.present)
			}
			if tt.errPart != "" {
				if herr == nil || herr.Status != http.StatusBadRequest || !strings.Contains(herr.Msg, tt.errPart) {
					t.Fatalf("herr = %v; want 400 containing %q", herr, tt.errPart)
				}
				return
			}
			if herr != nil {
				t.Fatalf("unexpected error %v", herr)
			}
			if len(ids) != len(tt.ids) {
				t.Fatalf("ids = %v; want %v", ids, tt.ids)
			}
			for i := range ids {
				if ids[i] != tt.ids[i] {
					t.Fatalf("ids = %v; want %v", ids, tt.ids)
				}
			}
		})
	}
}

// The server create job stores pveServerPlan and rebuilds from Plan.Req; the selected group ids
// must survive that JSON round trip instead of being dropped or re-derived from names.
func TestPVEServerBuildPlanCarriesSecurityGroupIDs(t *testing.T) {
	build := pveServerBuild{
		ID: "pc-build-1-a", RowID: "row1", JobID: "job1", ServiceID: "svc", ProjectID: "p1",
		Plan: pveServerPlan{Req: pve.CreateServerReq{
			ProjectID: "p1", Name: "web", Spec: pve.ServerSpec{Slug: "small", VCPUs: 1, RAMMb: 512},
			SecurityGroups: []string{"gweb1234", "gdb05678"},
		}},
	}
	raw, err := json.Marshal(build)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"SecurityGroups":["gweb1234","gdb05678"]`) {
		t.Fatalf("job record does not carry resolved ids: %s", raw)
	}
	var got pveServerBuild
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Plan.Req.SecurityGroups) != 2 || got.Plan.Req.SecurityGroups[0] != "gweb1234" || got.Plan.Req.SecurityGroups[1] != "gdb05678" {
		t.Fatalf("job plan groups = %v; want exact ids", got.Plan.Req.SecurityGroups)
	}
}
