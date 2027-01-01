package main

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// No test can call run, where the constructor of the services that write isolation rules is: without this line every
// accepted peering stays without a rule.
func TestEveryIsolationWriterKnowsThePeerings(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ := strings.Cut(string(src), "pveWithHolderLock := func(")
	body, _, ok := strings.Cut(body, "projectH.SetProxmox(pveWithHolderLock)")
	if !ok || !strings.Contains(body, "s.Peers = peerGrants(peerings.Grants, es)") {
		t.Fatal("pveWithHolderLock does not set Peers")
	}
}

func TestPeerGrantsNameZoneAndGateway(t *testing.T) {
	here := []pve.PeerEnd{{ProjectID: "p1", VNet: "v1", CIDRs: []string{"10.1.1.0/24"}}}
	away := errors.New("database is away")
	agreed := func(_ context.Context, service, project string) ([]pve.PeerGrant, error) {
		if service != "s1" || project != "p1" {
			return nil, away
		}
		return []pve.PeerGrant{{ID: "local", Here: here}, {ID: "far", Here: here, Remote: []string{"10.2.1.0/24"}}}, nil
	}
	es := func(peering map[string]any) *externalservice.ExternalService {
		return &externalservice.ExternalService{ID: "s1", Config: map[string]any{"network": map[string]any{"defaultZone": "overlay", "peering": peering}}}
	}
	local := pve.PeerGrant{ID: "local", Here: here, Zone: "overlay"}
	far := pve.PeerGrant{ID: "far", Here: here, Remote: []string{"10.2.1.0/24"}, Zone: "overlay", Gateway: "pve1"}
	for _, tc := range []struct {
		peering map[string]any
		want    []pve.PeerGrant
	}{
		{map[string]any{"enabled": true}, []pve.PeerGrant{local}},
		{map[string]any{"enabled": true, "gateway": map[string]any{"node": "pve1", "address": "203.0.113.10", "port": 51820.0}}, []pve.PeerGrant{local, far}},
	} {
		got, err := peerGrants(agreed, es(tc.peering))(t.Context(), "p1")
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%v: %+v, %v; want %+v", tc.peering, got, err, tc.want)
		}
	}
	if _, err := peerGrants(agreed, es(nil))(t.Context(), "p2"); !errors.Is(err, away) {
		t.Errorf("the error of the store is lost: %v", err)
	}
}
