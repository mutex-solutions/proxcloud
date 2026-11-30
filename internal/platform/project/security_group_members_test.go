package project

import (
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// The members of a cluster's security group are the addresses its create gave the workers: the first
// kamajiWorkerAddrs of what Reserve handed out. The rows keep no order and no mark of which is which, so
// kamajiWorkerAddresses must pick the same ones from the rows alone, in any order, with a gap in the pool, and never
// one of the load balancer addresses (a rule "from the workers" would admit a Service's address).
func TestKamajiWorkerAddresses(t *testing.T) {
	pn := externalservice.PVEPublicNetwork{ID: "v1", CIDR: "10.0.0.0/24", Gateway: "10.0.0.1", Ranges: []string{"10.0.0.2-10.0.0.120"}}
	reserved, _, herr := freeAddresses(pn, []string{"10.0.0.118", "10.0.0.99", "10.0.0.9"}, kamajiWorkerAddrs+kamajiLBAddrs)
	if herr != nil {
		t.Fatal(herr)
	}
	want := slices.Clone(reserved[:kamajiWorkerAddrs]) // cloud_kamaji_create.go: in.Addresses
	rows := slices.Clone(reserved)
	slices.Sort(rows) // as text: 10.0.0.100 before 10.0.0.99
	got := kamajiWorkerAddresses(rows)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("worker addresses from the rows = %v, want the ones the create gave the workers, %v", got, want)
	}
	if got := kamajiWorkerAddresses(rows[:3]); len(got) != 3 {
		t.Errorf("a reservation of three rows: %v", got)
	}
}
