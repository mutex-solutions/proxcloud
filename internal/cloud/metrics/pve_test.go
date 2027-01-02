package metrics

import (
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func TestCounterDelta(t *testing.T) {
	for _, c := range []struct{ prev, cur, want int64 }{
		{100, 150, 50},
		{100, 100, 0},
		{100, 30, 30}, // the tap was recreated (stop/start, migration): all of it is new
		{0, 42, 42},
	} {
		if got := counterDelta(c.prev, c.cur); got != c.want {
			t.Errorf("delta(%d,%d) = %d, want %d", c.prev, c.cur, got, c.want)
		}
	}
}

func TestNICCounterApply(t *testing.T) {
	var c NICCounter
	c.apply("2026-11", 100, 10) // first sample counts in full: the tap started with the NIC
	c.apply("2026-11", 150, 15)
	c.apply("2026-11", 20, 5) // reset
	if c.InBytes != 170 || c.OutBytes != 20 {
		t.Fatalf("after a reset: in=%d out=%d, want 170/20", c.InBytes, c.OutBytes)
	}
	c.apply("2026-12", 50, 25) // the new month starts at 0 and counts only what moved since
	if c.InBytes != 30 || c.OutBytes != 20 || c.Month != "2026-12" {
		t.Fatalf("after rollover: in=%d out=%d month=%s, want 30/20", c.InBytes, c.OutBytes, c.Month)
	}
}

func TestTapSample(t *testing.T) {
	nics := map[string]pve.NICCounters{"tap105i1": {NetIn: 7, NetOut: 9}}
	tap, s, ok := tapSample("105", "net1", nics)
	if !ok || tap != "tap105i1" || s.NetIn != 7 || s.NetOut != 9 {
		t.Fatalf("got %s %+v %v", tap, s, ok)
	}
	if _, _, ok := tapSample("105", "net0", nics); ok {
		t.Fatal("net0 has no tap here")
	}
	if _, _, ok := tapSample("105", "scsi0", nics); ok {
		t.Fatal("not a NIC")
	}
}

func TestIsPublicTrafficSourceClassified(t *testing.T) {
	yes, no := true, false
	if !isPublicTraffic(Resource{Name: "tap105i1", Public: &yes}, nil, nil) {
		t.Fatal("the source said public")
	}
	if isPublicTraffic(Resource{Name: "tap105i1", Public: &no}, nil, nil) {
		t.Fatal("the source said private")
	}
}

// An appliance of a pair gets one counter for its balancer however many VIPs it carries (C2), next to the counters
// of addresses it holds itself.
func TestTrafficTaps(t *testing.T) {
	fip := func(ext, server, nic string) cloud.CloudResource {
		return cloud.CloudResource{ExternalID: ext, Data: map[string]any{"floatingIp": map[string]any{"server_id": server, "nic": nic}}}
	}
	fips := []cloud.CloudResource{fip("a", "lb:abc", "net1"), fip("b", "lb:abc", "net1"), fip("c", "lb:other", "net1"), fip("d", "201", "net2"), fip("e", "202", "net1")}
	row := &cloud.CloudResource{ExternalID: "201", Data: map[string]any{"server": map[string]any{"loadBalancerId": "abc"}}}
	got := trafficTaps(row, fips)
	if len(got) != 2 || got[0].key != "lb:abc" || got[0].nic != "net1" || got[1].key != "d" || got[1].nic != "net2" {
		t.Fatalf("taps = %+v, want the balancer on net1 and d on net2", got)
	}
	if got := trafficTaps(&cloud.CloudResource{ExternalID: "203"}, fips); len(got) != 0 {
		t.Fatalf("a server with no address of its own and no balancer: %+v", got)
	}
}

func TestTrafficTapOfReusedServerNumber(t *testing.T) {
	row := &cloud.CloudResource{ID: "new", ExternalID: "201"}
	ip := func(owner, addr string) cloud.CloudResource {
		return cloud.CloudResource{ExternalID: addr, Data: map[string]any{"floatingIp": map[string]any{
			"server_id": "201", "server_row_id": owner, "nic": "net1", "floating_network_id": "wan", "floating_ip_address": addr}}}
	}
	old, current := ip("old", "203.0.113.1"), ip("new", "203.0.113.2")
	if got := trafficTaps(row, []cloud.CloudResource{old}); len(got) != 0 {
		t.Fatal("the old address is not on this server")
	}
	var c NICCounter
	for _, rows := range [][]cloud.CloudResource{{old, current}, {current}} {
		taps := trafficTaps(row, rows)
		if len(taps) != 1 || taps[0].key != current.ExternalID {
			t.Fatalf("wrong taps: %+v", taps)
		}
		c.apply("2026-11", 100<<20, 0)
		if c.InBytes != 100<<20 {
			t.Fatalf("traffic: %d", c.InBytes)
		}
	}
	legacy := []cloud.CloudResource{ip("", old.ExternalID), ip("", current.ExternalID)}
	taps := trafficTaps(row, legacy)
	live := []pve.GuestAddress{{UUID: "current", Network: "wan", NIC: "net1", IP: current.ExternalID}}
	if len(taps) != 1 || taps[0].liveKey(live, "current") != current.ExternalID || taps[0].liveKey(live, "other") != "" {
		t.Fatalf("legacy allocation on net1: %+v", taps)
	}
}
