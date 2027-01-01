package metal_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestHostFleetReadsAllProviders(t *testing.T) {
	for _, tc := range []struct {
		name, failPath, want string
	}{
		{name: "both providers"},
		{"unreadable provider", "/cluster/status", `provider "second": could not read the cluster members`},
		{"unreadable node list", "/nodes", `provider "second": could not read which nodes are online`},
		{"offline member", "offline", `member "second" is not online`},
		{"unreadable disks", "/nodes/second/disks/list", `could not read disks of member "second"`},
		{"duplicate address", "duplicate", "the cluster is registered twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db := metalDB(t)
			col := db.C("externalService")
			if err := col.Ensure(ctx); err != nil {
				t.Fatal(err)
			}
			var diskReads atomic.Int32
			for i, node := range []string{"first", "second"} {
				address, state := fmt.Sprintf("198.51.100.%d", i+2), "online"
				if node == "second" && tc.failPath == "duplicate" {
					address = "198.51.100.2"
				}
				if node == "second" && tc.failPath == "offline" {
					state = "offline"
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					path := strings.TrimPrefix(r.URL.Path, "/api2/json")
					if node == "second" && path == tc.failPath {
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprintf(w, `{"errors":{"test":%q}}`, bmcPassword)
						return
					}
					switch path {
					case "/cluster/status":
						fmt.Fprintf(w, `{"data":[{"type":"node","name":%q,"ip":%q}]}`, node, address)
					case "/nodes":
						fmt.Fprintf(w, `{"data":[{"node":%q,"status":%q}]}`, node, state)
					case "/nodes/" + node + "/disks/list":
						diskReads.Add(1)
						fmt.Fprintf(w, `{"data":[{"devpath":"/dev/sda","serial":%q,"size":1000}]}`, node+"-disk")
					default:
						t.Errorf("unexpected path %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				t.Cleanup(srv.Close)
				var status string
				if node == "second" {
					status = externalservice.StatusDisabled
				}
				if _, err := col.InsertOne(ctx, pgdoc.M{"_id": node, "type": externalservice.TypeCloud, "status": status,
					"config": pgdoc.M{"provider": "proxmox", "apiUrl": srv.URL, "tokenId": "portal@pve!portal"}, "secret": pgdoc.M{"tokenSecret": "test"}}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := col.InsertOne(ctx, pgdoc.M{"_id": "not-pve", "type": externalservice.TypeCloud, "config": pgdoc.M{"provider": "kamaji"}}); err != nil {
				t.Fatal(err)
			}
			es := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
			es.ClosedNodes = func(_ context.Context, _ string) ([]string, error) { return []string{"second"}, nil }
			members, err := (metal.Fleet{Services: es}).Read(ctx)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), bmcPassword) || members != nil {
					t.Fatalf("fleet: %v, %v; want %s", members, err, tc.want)
				}
				return
			}
			if err != nil || len(members) != 2 || diskReads.Load() != 2 {
				t.Fatalf("fleet: %v, %v, disk reads %d", members, err, diskReads.Load())
			}
			for _, m := range members {
				if m.ServiceID != m.Node || len(m.Disks) != 1 || m.Disks[0].Serial != m.Node+"-disk" {
					t.Fatalf("member: %+v", m)
				}
			}
		})
	}
}
