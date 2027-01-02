package project

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
)

// The freed number of a runner VM went to a guest that the portal's token cannot see: not listed, config 403.
func TestRunnerCleanupWhoseNumberAHiddenGuestHas(t *testing.T) {
	const task = "UPID:n:1:2:3:qmdestroy:150:u:"
	ca := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, task, status string
		gone               bool
	}{
		{"destroyed", task, `{"data":{"status":"stopped","exitstatus":"OK"}}`, true},
		{"destroy runs", task, `{"data":{"status":"running"}}`, false},
		{"destroy failed", task, `{"data":{"status":"stopped","exitstatus":"error"}}`, false},
		{"task log gone", task, "", false},
		{"no destroy", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("changed a foreign guest: %s %s", r.Method, r.URL)
				}
				switch strings.TrimPrefix(r.URL.Path, "/api2/json") {
				case "/nodes/n/certificates/info":
					fmt.Fprintf(w, `{"data":[{"filename":"pve-root-ca.pem","fingerprint":%q}]}`, ca)
				case "/nodes":
					fmt.Fprint(w, `{"data":[{"node":"n","status":"online"}]}`)
				case "/pools/proxcloud-runners":
					fmt.Fprint(w, `{"data":{"poolid":"proxcloud-runners","members":[]}}`)
				case "/cluster/nextid":
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"data":null,"errors":{"vmid":"VM 150 already exists"}}`)
				case "/cluster/resources":
					fmt.Fprint(w, `{"data":[]}`)
				case "/nodes/n/tasks/" + task + "/status":
					if tc.status == "" {
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, `{"data":null,"errors":{"upid":"no such task"}}`)
						return
					}
					fmt.Fprint(w, tc.status)
				default:
					w.WriteHeader(http.StatusForbidden)
				}
			}))
			defer srv.Close()
			c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "t@pve!x", Secret: "x"})
			if err != nil {
				t.Fatal(err)
			}
			v := runners.VM{ID: "slot", VMID: 150, Cluster: ca, UUID: "owned", BuildName: "pc-build-1800000000-0123456789ab", DeleteTask: pve.UPID(tc.task),
				Placement: runners.Placement{Node: "n", Storage: "runner", TemplateID: 9010}}
			b := runnerBootEffects{runnerPVEffects{c, nil}, nil}
			err = b.Cleanup(t.Context(), runners.Pool{ID: "pool"}, v, func(runners.VM, runners.VM) error { return nil })
			if (err == nil) != tc.gone {
				t.Fatalf("%v, want gone=%v", err, tc.gone)
			}
		})
	}
}

func TestRunnerRuntimeOffAndDedicatedAddresses(t *testing.T) {
	h := new(Handler)
	if h.RunnerRuntimeConfigured() || NewRunnerSiteLeases(nil, nil) != nil {
		t.Fatal("enabled without site/registrar")
	}
	s := RunnerNetworkSettings{CIDR: "10.55.0.0/29", Gateway: "10.55.0.2"}
	used := map[string]bool{"10.55.0.1": true}
	for _, want := range []string{"10.55.0.3", "10.55.0.4", "10.55.0.5", "10.55.0.6"} {
		got, e := runnerAddress(s, used)
		if got != want || e != nil {
			t.Fatal(got, e)
		}
		used[got] = true
	}
	if _, e := runnerAddress(s, used); e != runners.ErrBlocked {
		t.Fatal("exhausted subnet allocated")
	}
	for _, cidr := range []string{"::/0", "0.0.0.0/0", "10.55.0.1/29"} {
		s.CIDR = cidr
		if _, e := runnerAddress(s, nil); e == nil {
			t.Fatal(cidr)
		}
	}
}
