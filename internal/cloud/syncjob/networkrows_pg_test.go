//go:build integration

package syncjob

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// The sync read the subnets while a removal held the lock and had already taken one off the row. That list must not
// put it back, however the removal ended; a list read with the lock free does.
func TestNetworkRowGetsNoSubnetFromAListDuringAChange(t *testing.T) {
	ctx := t.Context()
	db := sweepPG(t)
	repo, sdn := cloud.NewRepo(db), lock.New(db)
	during := func() {}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
		switch path := strings.TrimPrefix(r.URL.Path, "/api2/json"); path {
		case "/access/permissions":
			write(map[string]any{r.URL.Query().Get("path"): map[string]int{"SDN.Audit": 1}})
		case "/cluster/sdn/zones":
			write([]any{map[string]any{"zone": "z", "type": "evpn"}})
		case "/cluster/sdn/vnets":
			write([]any{map[string]any{"vnet": "v1", "zone": "z", "alias": pve.OwnershipAlias("p1", "web")}})
		case "/cluster/sdn/vnets/v1/subnets":
			write([]any{map[string]any{"cidr": "10.0.0.0/24"}, map[string]any{"cidr": "10.0.1.0/24"}})
			during()
		default:
			t.Errorf("unexpected %s", path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "portal@pve!t", Secret: "key"})
	if err != nil {
		t.Fatal(err)
	}
	row, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "s", ProjectID: "p1", Type: cloud.TypeNetwork, ExternalID: "v1",
		Data: pve.NetworkData("v1", "web", "z", map[string]any{"cidr": "10.0.0.0/24", "subnets": []any{"10.0.0.0/24"}})})
	if err != nil {
		t.Fatal(err)
	}
	sync := func() ([]string, error) {
		t.Helper()
		p := &networkRows{NetworkSyncProvider: (&pve.Service{C: c}).NetworkSyncProvider("r", "p1"), sdnLock: sdn}
		_, err := providers.Reconcile(ctx, p, repo, "s", time.Now().UTC())
		got, ferr := repo.FindByID(ctx, row.ID)
		if ferr != nil || got == nil {
			t.Fatalf("row: %+v %v", got, ferr)
		}
		return pve.NetworkCIDRs(got), err
	}
	// Held before the list and still held; then held only while the list was read.
	_, release, ok, err := sdn.HoldWork(ctx, project.SDNApplyLockName, project.SDNApplyMaxFor, 0)
	if err != nil || !ok {
		t.Fatalf("lock: %v %v", ok, err)
	}
	if got, err := sync(); !errors.Is(err, errNetworkChanging) || !slices.Equal(got, []string{"10.0.0.0/24"}) {
		t.Fatalf("during a change: %v %v", got, err)
	}
	during = release
	if got, err := sync(); !errors.Is(err, errNetworkChanging) || !slices.Equal(got, []string{"10.0.0.0/24"}) {
		t.Fatalf("a change that ended during the list: %v %v", got, err)
	}
	during = func() {}
	time.Sleep(200 * time.Millisecond) // more than HeldSince allows for the clocks
	if got, err := sync(); err != nil || !slices.Equal(got, []string{"10.0.0.0/24", "10.0.1.0/24"}) {
		t.Fatalf("with the lock free: %v %v", got, err)
	}
}
