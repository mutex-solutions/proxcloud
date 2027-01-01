package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestWireMetalMachines(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		hosts, rental, off, noEngine bool
	}{
		{name: "hosts only", hosts: true}, {name: "rental only", rental: true}, {name: "both", hosts: true, rental: true},
		{name: "neither"}, {name: "no engine", hosts: true, noEngine: true}, {name: "jobs off", hosts: true, rental: true, off: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{MetalSite: &config.MetalSite{Site: "example", ServiceID: "pve"}}
			cfg.Jobs.MaintenanceOff = tc.off
			cfg.Encryption.DefaultKey = "test-key"
			if tc.hosts {
				cfg.MetalSite.Hosts = &config.MetalHosts{
					ISO: "/images/proxmox.iso", CIDR: "198.51.100.0/24", Gateway: "198.51.100.1", DNS: "192.0.2.53",
					Domain: "pve.example", Filesystem: "zfs", Mailto: "ops@example.com", Country: "de", Keyboard: "en-us", Timezone: "Europe/Berlin",
					SSHKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f ops@example"},
				}
			}
			if tc.rental {
				cfg.MetalSite.Rental = &config.MetalRental{Service: config.MetalServiceNetwork{
					CIDR: "192.0.2.0/24", Gateway: "192.0.2.1", AgentFirst: "192.0.2.10", AgentLast: "192.0.2.19", ConductorCIDR: "192.0.2.0/28",
				}}
			}
			runner := &metal.Maintainer{}
			if !tc.noEngine && (tc.hosts || tc.rental) {
				runner.Engine = &ironic.Client{} // wiring performs no network request
			}
			api := adminapi.NewHandler(nil, nil, nil, nil, nil, "", "")
			api.SetMetal(metal.New(nil))
			api.SetMetalStock(cfg.MetalSite)
			err := wireMetalMachines(cfg, runner, api, &project.Handler{}, nil, nil, nil, nil)
			if tc.noEngine {
				if err == nil {
					t.Fatal("host provisioning accepted without an engine")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			r := chi.NewRouter()
			api.Routes(r)
			for _, route := range []struct {
				method, path string
				mounted      bool
			}{
				{"GET", "/metal/hosts", tc.hosts}, {"GET", "/metal/stock", tc.rental},
				{"POST", "/metal/machines/m1/prepare", tc.rental && !tc.off},
			} {
				if r.Match(chi.NewRouteContext(), route.method, route.path) != route.mounted {
					t.Errorf("%s %s mount: want %t", route.method, route.path, route.mounted)
				}
			}
			if (runner.HostMedia != nil) != (tc.hosts && !tc.off) || (runner.Fleet != nil) != (tc.hosts && !tc.off) ||
				(runner.Port != nil) != (tc.rental && !tc.off) || (runner.Rows != nil) != (tc.rental && !tc.off) {
				t.Fatal("host and rental runner effects are not independent")
			}
			if tc.hosts && tc.off {
				for _, suffix := range []string{"", "/m1/install", "/m1/join", "/m1/test", "/m1/open", "/m1/stop", "/m1/retry", "/m1/cancel"} {
					req := httptest.NewRequest(http.MethodPost, "/metal/hosts"+suffix, strings.NewReader(`{}`))
					w := httptest.NewRecorder()
					r.ServeHTTP(w, req.WithContext(httpx.WithRC(t.Context(), &httpx.RequestContext{SigV4KeyID: "key"})))
					if w.Code != http.StatusConflict {
						t.Errorf("jobs off: POST %s: %d, want 409", suffix, w.Code)
					}
				}
			}
		})
	}
}
