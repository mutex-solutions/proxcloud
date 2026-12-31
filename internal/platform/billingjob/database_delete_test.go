package billingjob

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func TestDatabaseArchiveDuringMeter(t *testing.T) {
	type br = billingapi.BillingResource
	live := []*br{{ResourceID: "a", ResourceType: "database_cluster"}, {ResourceID: "a", ResourceType: "server"}, {ResourceID: "a", ResourceType: "server"}}
	archived := []*br{{ResourceID: "a", ResourceType: "database_cluster"}}
	got := mergeEndedResources(live, archived)
	if len(got) != 3 || got[0].ResourceType != "server" || got[1].ResourceType != "server" || got[2] != archived[0] {
		t.Fatalf("merged: %+v", got)
	}
}

func TestClusterArchiveDuringMeter(t *testing.T) {
	type br = billingapi.BillingResource
	cutoff := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	ended := &br{ResourceID: "cluster", ResourceType: "kubernetes_cluster", DeletedAt: &cutoff}
	worker := &br{ResourceID: "cluster", ResourceType: "server"}
	other := &br{ResourceID: "other", ResourceType: "kubernetes_cluster"}
	live := []*br{{ResourceID: "cluster", ResourceType: "kubernetes_cluster"}, worker, other}
	got := mergeEndedResources(live, []*br{ended})
	if len(got) != 3 || got[0] != worker || got[1] != other || got[2] != ended || !got[2].DeletedAt.Equal(cutoff) {
		t.Fatal("archive must replace only the earlier control-plane projection")
	}
}

func TestVolumeUIDArchiveDuringMeter(t *testing.T) {
	type br = billingapi.BillingResource
	live := []*br{{ResourceID: "birth", ResourceType: "volume"}, {ResourceID: "birth", ResourceType: "server"}, {ResourceID: "new", ResourceType: "volume"}}
	ended := &br{ResourceID: "birth", ResourceType: "volume"}
	got := mergeEndedResources(live, []*br{ended})
	if len(got) != 3 || got[0].ResourceType != "server" || got[1].ResourceID != "new" || got[2] != ended {
		t.Fatal(got)
	}
}

func TestMediaArchiveDuringMeter(t *testing.T) {
	type br = billingapi.BillingResource
	ended := &br{ResourceID: "iso", ResourceType: "media"}
	got := mergeEndedResources([]*br{{ResourceID: "iso", ResourceType: "media"}}, []*br{ended})
	if len(got) != 1 || got[0] != ended {
		t.Fatal("charge only the archive when removal commits between reads")
	}
}
