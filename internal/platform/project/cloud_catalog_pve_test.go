package project

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestPVECloudActionCatalogAvailability(t *testing.T) {
	const flavor = `{"slug":"small","active":true,"vcpus":2,"ramMb":2048,"diskGb":10}`
	const vms = `[{"type":"qemu","vmid":9001,"node":"pve1","template":1,"pool":"pc-templates","tags":"pc-public;pc-img-debian-13"}]`
	const providerWithPin = `{"config":{"provider":"proxmox","templates":{"pinned":{"vmid":9002,"node":"pve1"}}}}`
	const providerUnavailable = "Cloud provider unavailable. Try again later."
	for _, tc := range []struct {
		name, action, flavorDoc, vmList, providerDoc string
		wantStatus                                   int
		want                                         string
	}{
		{"flavor read error", "LIST_FLAVORS", "unavailable", "", "", 503, "Flavor catalog unavailable. Try again later."},
		{"flavors", "LIST_FLAVORS", flavor, "", "", 200, `"externalId":"small"`},
		{"empty flavors", "LIST_FLAVORS", "", "", "", 200, "[]"},
		{"image read error", "PUBLIC_IMAGES", "", "", "", 503, "Image catalog unavailable. Try again later."},
		{"image read error with a pin", "PUBLIC_IMAGES_AS_CLOUD_RESOURCE", "", "", providerWithPin, 503, "Image catalog unavailable. Try again later."},
		{"images", "PUBLIC_IMAGES", "", vms, "", 200, `"id":"debian-13"`},
		{"image resources", "PUBLIC_IMAGES_AS_CLOUD_RESOURCE", "", vms, "", 200, `"externalId":"debian-13"`},
		{"empty images", "PUBLIC_IMAGES", "", "[]", "", 200, "[]"},
		{"provider read error for flavors", "LIST_FLAVORS", flavor, "", "unavailable", 503, providerUnavailable},
		{"provider read error for images", "PUBLIC_IMAGES", "", vms, "unavailable", 503, providerUnavailable},
		{"provider read error for image resources", "PUBLIC_IMAGES_AS_CLOUD_RESOURCE", "", vms, "unavailable", 503, providerUnavailable},
		{"provider not found", "LIST_FLAVORS", flavor, "", "missing", 200, "[]"},
		{"non-Proxmox provider", "LIST_FLAVORS", flavor, "", `{"config":{"provider":"ceph-s3"}}`, 200, "[]"},
		{"unhandled action with provider read error", "UNHANDLED", "", "", "unavailable", 200, "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := p8FakeDB(t, &p8DeleteLog{}, false, false, nil, "", tc.providerDoc, false, tc.flavorDoc)
			h := &Handler{
				svc: &Service{repo: NewRepo(db)}, policy: NewPolicy(nil),
				esSvc: externalservice.NewService(externalservice.NewRepo(db), nil), pveFlavors: pveflavor.New(db),
			}
			if tc.action != "LIST_FLAVORS" {
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet || r.URL.Path != "/api2/json/cluster/resources" {
						t.Errorf("unexpected request: %s %s", r.Method, r.URL)
						http.NotFound(w, r)
						return
					}
					switch r.URL.Query().Get("type") {
					case "vm":
						if tc.vmList == "" {
							http.Error(w, `{"errors":{"fixture":"VM inventory read failed"}}`, http.StatusInternalServerError)
							return
						}
						fmt.Fprintf(w, `{"data":%s}`, tc.vmList)
					case "node":
						fmt.Fprint(w, `{"data":[{"type":"node","node":"pve1","status":"online"}]}`)
					default:
						t.Errorf("unexpected inventory request: %s", r.URL)
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(backend.Close)
				h.pveFor = func(es *externalservice.ExternalService) (*pve.Service, error) {
					return pve.NewService(pve.Config{APIURL: backend.URL, TokenID: "fake", Secret: "fixture"}, es.ID, "tp-")
				}
			}
			ctx := httpx.WithRC(t.Context(), &httpx.RequestContext{Sub: "machine", ProjectToken: &httpx.ProjectToken{
				ProjectID: "p1", Level: "full", ServiceAccount: &httpx.ServiceAccount{ID: "machine", OrganizationID: "org1", Level: "full"},
			}})
			router := chi.NewRouter()
			router.Post("/api/v1/project/{id}/cloud/action", h.cloudBulkAction)
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/project/p1/cloud/action?serviceId=svc", strings.NewReader(`{"action":"`+tc.action+`"}`))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.wantStatus, w.Body)
			}
			var res httpx.Response[struct{ Result json.RawMessage }]
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			if tc.wantStatus == http.StatusServiceUnavailable {
				if res.Data != nil || res.Errors == nil || res.Errors.Code != tc.wantStatus || res.Errors.Message != tc.want {
					t.Fatalf("expected only the retry error, got %s", w.Body)
				}
			} else if res.Errors != nil || res.Data == nil || (tc.want == "[]" && string(res.Data.Result) != "[]") || !strings.Contains(string(res.Data.Result), tc.want) {
				t.Fatalf("want result %s, got %s", tc.want, w.Body)
			}
		})
	}
}
