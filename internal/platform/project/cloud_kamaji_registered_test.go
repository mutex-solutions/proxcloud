package project

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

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
