package project

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
)

func TestRegisteredLB(t *testing.T) {
	a := cloud.ClusterLifecycle{ServiceID: "k8s", ProjectID: "p", ComputeID: "compute", Bridge: "vnet", ClusterID: "pc-c-12345678"}
	cred := &lbgw.Credential{ID: a.ClusterID, ProjectID: a.ProjectID, ComputeServiceID: a.ComputeID, KubernetesServiceID: a.ServiceID, Vnet: a.Bridge, NetworkID: "network"}
	state := &lbgw.State{ID: a.ClusterID}
	cr := &cloud.CloudResource{ServiceID: a.ComputeID, ProjectID: a.ProjectID, Type: cloud.TypeLoadBalancer, ExternalID: lbClusterExternalID(a.ClusterID)}
	b := &loadBalancer{ID: cr.ExternalID[3:], Cluster: &lbCluster{ID: a.ClusterID}, NetworkID: a.Bridge, NetworkRef: cred.NetworkID}
	if err := setLBRow(cr, b); err != nil {
		t.Fatal(err)
	}
	if !registeredLB(a, nil, nil, nil, false) || registeredLB(a, cred, nil, nil, false) || registeredLB(a, nil, state, nil, false) || registeredLB(a, nil, nil, cr, false) {
		t.Fatal("accepted unexpected gateway ownership")
	}
	a.SecretUIDs = map[string]string{kamaji.LBGatewaySecretName(a.ClusterID): "gateway-uid"}
	if !registeredLB(a, cred, state, cr, false) || registeredLB(a, nil, nil, nil, false) || registeredLB(a, cred, nil, nil, true) {
		t.Fatal("incorrect gateway preflight")
	}
	other := *cred
	other.ProjectID = "another"
	if registeredLB(a, &other, state, cr, false) {
		t.Fatal("foreign gateway accepted")
	}
	b.ID = "wrong"
	if err := setLBRow(cr, b); err != nil {
		t.Fatal(err)
	}
	if registeredLB(a, cred, state, cr, false) {
		t.Fatal("foreign balancer accepted")
	}
	now := time.Now().UTC()
	cred.RevokedAt = &now
	if !registeredLB(a, cred, nil, nil, true) || registeredLB(a, cred, state, nil, true) || registeredLB(a, cred, nil, cr, true) {
		t.Fatal("incomplete gateway cleanup")
	}
}

func TestRegisteredAddresses(t *testing.T) {
	now := time.Now().UTC()
	a := cloud.ClusterLifecycle{ComputeID: "compute", ProjectID: "p", Bridge: "bridge", ClusterID: "pc-c-12345678", AddressStamp: now}
	var rows []PublicIP
	for i := range kamajiWorkerAddrs + kamajiLBAddrs {
		ip := fmt.Sprintf("192.0.2.%d", i+1)
		a.Addresses = append(a.Addresses, ip)
		rows = append(rows, PublicIP{ID: "compute/bridge/" + ip, ServiceID: "compute", ProjectID: "p", NetworkID: "bridge", ServerID: kamajiReservation(a.ClusterID), NIC: ReservedNIC, IP: ip, CreatedAt: &now})
	}
	if !registeredAddresses(a, rows) || registeredAddresses(a, nil) || registeredAddresses(a, rows[:len(rows)-1]) {
		t.Fatal("missing or partial allocation proof")
	}
	for _, change := range []func(*PublicIP){func(r *PublicIP) { r.ProjectID = "other" }, func(r *PublicIP) { r.ServiceID = "other" }, func(r *PublicIP) { r.NIC = "metal" }, func(r *PublicIP) { r.NetworkID = "other" }, func(r *PublicIP) { *r = rows[1] }, func(r *PublicIP) { later := now.Add(time.Second); r.CreatedAt = &later }} {
		changed := slices.Clone(rows)
		change(&changed[0])
		if registeredAddresses(a, changed) {
			t.Fatal("foreign, duplicate or reused address accepted")
		}
	}
}
