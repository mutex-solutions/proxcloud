//go:build integration

package project

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestCustomerGatewayNetworkSelection(t *testing.T) {
	ctx := t.Context()
	s := newLBBuildSite(t, 2, "net-1")
	es, proj := s.site()
	// A sync by an older release knows the VNet but has not written gatewayMode.
	const vnet = "xfw12abc"
	row, err := s.h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: es.ID, ProjectID: proj.ID, Type: cloud.TypeNetwork,
		ExternalID: vnet, Data: map[string]any{"network": map[string]any{"vnet": vnet, "zone": "z1"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{row.ID, vnet} {
		// A client server may still join this network even with the provider setting off.
		if bridge, herr := s.h.pveResolveBridge(ctx, es, proj, map[string]any{"networkIds": []any{ref}}); bridge != vnet || herr != nil {
			t.Fatalf("server: %q, %v", bridge, herr)
		}
		for _, pair := range []bool{false, true} {
			w := httptest.NewRecorder()
			s.h.pveCreateLoadBalancer(w, httptest.NewRequest(http.MethodPost, "/", nil), nil, proj, es,
				map[string]any{"name": "web", "networkId": ref, "publicNetworkId": "vmbr1", "ha": pair})
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "own gateway server") {
				t.Errorf("load balancer ha=%t: %d %s", pair, w.Code, w.Body)
			}
		}
		_, _, clusterErr := s.h.kamajiNetwork(ctx, proj, es, ref)
		_, migrationErr := s.h.migrationNetwork(ctx, &pve.Staging{Service: s.ps}, es, proj, ref, &Migration{})
		for use, err := range map[string]error{"worker nodes": clusterErr, "import or migration": migrationErr} {
			var he *httpx.HTTPError
			if !errors.As(err, &he) || he.Status != http.StatusBadRequest || !strings.Contains(he.Msg, "own gateway server") {
				t.Errorf("%s: %v", use, err)
			}
		}
	}
}

// F2 after ADD_SUBNET / REMOVE_SUBNET / SET_SNAT: the row is refreshed from the vnet's live zone. A network made
// before v0.8.1 in a simple zone without a DHCP server has a dhcp-range and a row that says dhcp true; the refresh
// must store false, not write true back until the next sync.
func TestPVESubnetRefreshFollowsTheLiveZone(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("net"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testcontainers.TerminateContainer(pgc) }()
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api2/json/cluster/sdn/zones":
			fmt.Fprint(w, `{"data":[{"zone":"pc","type":"simple"}]}`)
		case "GET /api2/json/cluster/sdn/vnets":
			fmt.Fprint(w, `{"data":[{"vnet":"v1","zone":"pc","alias":"st:p1:web"}]}`)
		case "GET /api2/json/cluster/sdn/vnets/v1/subnets":
			fmt.Fprint(w, `{"data":[{"cidr":"10.100.0.0/24","gateway":"10.100.0.1","snat":1,"dhcp-range":[{"start-address":"10.100.0.10","end-address":"10.100.0.254"}]}]}`)
		default:
			t.Errorf("reached PVE: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cloud: cloud.NewRepo(db)}
	cr := &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeNetwork, ExternalID: "v1",
		Data: map[string]any{"network": map[string]any{"name": "web", "zone": "pc", "dhcp": true, "snat": false}}}
	if cr, err = h.cloud.Insert(ctx, cr); err != nil {
		t.Fatal(err)
	}
	if err := h.pveRefreshSubnetRow(ctx, ps, cr); err != nil {
		t.Fatal(err)
	}
	stored, err := h.cloud.FindByID(ctx, cr.ID)
	if err != nil || stored == nil {
		t.Fatalf("stored row: %v, %v", stored, err)
	}
	net, _ := stored.Data["network"].(map[string]any)
	if net["dhcp"] != false || net["staticPool"] != true || net["snat"] != true || net["cidr"] != "10.100.0.0/24" || net["name"] != "web" {
		t.Fatalf("stored network: %v", net)
	}
}
