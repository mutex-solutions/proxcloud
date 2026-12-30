package billingjob

import (
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
	"testing"
)

func TestDatabaseArchiveDuringMeter(t *testing.T) {
	type br = billingapi.BillingResource
	live := []*br{{ResourceID: "a", ResourceType: "database_cluster"}, {ResourceID: "a", ResourceType: "server"}, {ResourceID: "a", ResourceType: "server"}}
	archived := []*br{{ResourceID: "a", ResourceType: "database_cluster"}}
	got := mergeEndedDatabases(live, archived)
	if len(got) != 3 || got[0].ResourceType != "server" || got[1].ResourceType != "server" || got[2] != archived[0] {
		t.Fatalf("merged: %+v", got)
	}
}
