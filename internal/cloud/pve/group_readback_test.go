package pve

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestReadGroupRulesRequiresMatchingOwnerAndCompleteList(t *testing.T) {
	const groups = `[{"group":"g1234567","comment":"st:p1:web"},{"group":"g7654321","comment":"st:p1:db"}]`
	const rule = `{"pos":0,"type":"in","action":"ACCEPT","proto":"tcp","enable":1,"dport":"443","source":"+dc/g7654321-m"}`
	const rules = `[` + rule + `]`
	foreign := strings.Replace(groups, "p1:web", "p2:web", 1)
	for _, tc := range []struct {
		name, before, list, after string
		want                      int // -1 means unavailable
	}{
		{"live", groups, rules, groups, 1},
		{"empty", groups, `[]`, groups, 0},
		{"missing", `[]`, rules, groups, -1},
		{"different project", foreign, rules, groups, -1},
		{"lost ownership", groups, rules, foreign, -1},
		{"renamed", groups, rules, strings.Replace(groups, "web", "new", 1), -1},
		{"remote moved", groups, rules, strings.Replace(groups, "p1:db", "p2:db", 1), -1},
		{"duplicate alias", groups, rules, strings.Replace(groups, "g7654321", "g1234567", 1), -1},
		{"no list", groups, `null`, groups, -1},
		{"position gap", groups, strings.Replace(rules, `"pos":0`, `"pos":2`, 1), groups, -1},
		{"duplicate position", groups, `[` + rule + `,` + rule + `]`, groups, -1},
		{"interface constrained", groups, strings.Replace(rules, `"pos":0`, `"pos":0,"iface":"net0"`, 1), groups, -1},
		{"provider failure", groups, "", groups, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewService(Config{APIURL: "https://fixture.invalid", TokenID: "test", Secret: "test"}, "compute", "")
			if err != nil {
				t.Fatal(err)
			}
			var lists, reads int
			s.C.http.Transport = observationRoundTrip(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					t.Fatal("read issued a write")
				}
				var data string
				switch req.URL.Path {
				case "/api2/json/cluster/firewall/groups":
					lists++
					data = tc.before
					if lists > 1 {
						data = tc.after
					}
				case "/api2/json/cluster/firewall/groups/g1234567":
					reads++
					data = tc.list
				default:
					t.Fatalf("unexpected request: %s", req.URL.Path)
				}
				code := http.StatusOK
				if data == "" {
					code = http.StatusForbidden
					data = `null`
				}
				return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":` + data + `}`)), Request: req}, nil
			})
			got, ok := s.ReadGroupRules(t.Context(), "p1", "g1234567", "web")
			if ok != (tc.want >= 0) || ok && (len(got) != tc.want || got == nil || lists != 2 || reads != 1) || !ok && got != nil {
				t.Fatalf("rules=%v ok=%v lists=%d reads=%d", got, ok, lists, reads)
			}
			if tc.before != groups && reads != 0 {
				t.Fatal("queried rules without ownership")
			}
			if tc.want == 1 {
				r := got[0].(map[string]any)
				if r["remote_group_id"] != "g7654321" || r["remote_ip_prefix"] != "" || r["port_range"] != "443" || !strings.HasPrefix(r["id"].(string), "g1234567-0-") {
					t.Fatal(r)
				}
			}
		})
	}
}
