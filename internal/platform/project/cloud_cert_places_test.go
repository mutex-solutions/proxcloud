package project

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// The loop is about certificates alone: a balancer is behind when an appliance that is there was not seen with the
// generation of now, and neither an update of the portal nor a VM that is down makes it so.
func TestCertBehind(t *testing.T) {
	now := map[string]certNow{
		"new": {CertificateVersion: CertificateVersion{CertificateID: "new", Generation: 2}, projectID: "p1", counted: true},
		"old": {CertificateVersion: CertificateVersion{CertificateID: "old", Generation: 1}, projectID: "p1"},
	}
	seen := func(gen int, state string) lbAppliance {
		return lbAppliance{State: state, CertGenerations: map[string]int{"new": gen}}
	}
	for _, c := range []struct {
		name string
		cert string
		proj string
		lb   loadBalancer
		want bool
	}{
		{"both have it", "new", "p1", loadBalancer{HA: true, Appliances: []lbAppliance{seen(2, lbAppUp), seen(2, lbAppUp)}}, false},
		{"one has the one before", "new", "p1", loadBalancer{HA: true, Appliances: []lbAppliance{seen(2, lbAppUp), seen(1, lbAppUp)}}, true},
		{"one never had it", "new", "p1", loadBalancer{HA: true, Appliances: []lbAppliance{seen(2, lbAppUp), {State: lbAppUp}}}, true},
		{"one is down since", "new", "p1", loadBalancer{HA: true, Appliances: []lbAppliance{seen(2, lbAppUp), seen(2, lbAppDown)}}, false},
		{"one was down when it came", "new", "p1", loadBalancer{HA: true, Appliances: []lbAppliance{seen(2, lbAppUp), seen(1, lbAppDown)}}, true},
		{"one is gone", "new", "p1", loadBalancer{HA: true, Appliances: []lbAppliance{seen(2, lbAppUp), seen(1, lbAppGone)}}, false},
		{"from before generations", "old", "p1", loadBalancer{HA: true, Appliances: []lbAppliance{{State: lbAppUp}, {State: lbAppUp}}}, false},
		{"another project's", "new", "p2", loadBalancer{HA: true, Appliances: []lbAppliance{{State: lbAppUp}}}, false},
		{"without content", "waits", "p1", loadBalancer{HA: true, Appliances: []lbAppliance{{State: lbAppUp}}}, false},
		{"one VM that has it", "new", "p1", loadBalancer{CertGenerations: map[string]int{"new": 2}}, false},
		{"one VM that has not", "new", "p1", loadBalancer{CertGenerations: map[string]int{"new": 1}}, true},
		{"one VM from before generations", "old", "p1", loadBalancer{}, false},
	} {
		c.lb.Listeners = []pve.LBListener{{Port: 80}, {Port: 443, Protocol: "https", Certificates: []string{c.cert}}}
		if got := certBehind(&c.lb, c.proj, now); got != c.want {
			t.Errorf("%s: behind %v", c.name, got)
		}
	}
}

func TestCertNameFor(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	for host, want := range map[string]string{
		"shop.example.org":                       "shop-example-org-01234567",
		"*.example.org":                          "example-org-01234567",
		"a.very-long-name.of-a.shop.example.org": "a-very-long-name-of-a-s-01234567",
		"abcdefghijklmnopqrstuv.example.org":     "abcdefghijklmnopqrstuv-01234567",
	} {
		if got := certNameFor(host, id); got != want || !pve.LBNameOK(got) {
			t.Errorf("%s: %q", host, got)
		}
	}
}

// So many are tried side by side, all are waited for, and none is begun once the portal stops.
func TestCertTries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		var at, most, begun, ended atomic.Int32
		try := func(int) {
			begun.Add(1)
			most.Store(max(most.Load(), at.Add(1)))
			time.Sleep(time.Second)
			at.Add(-1)
			ended.Add(1)
		}
		certTries(ctx, 20, try)
		if most.Load() != certPlacesAtOnce || ended.Load() != 20 {
			t.Errorf("%d at once, %d of 20 had ended", most.Load(), ended.Load())
		}
		begun.Store(0)
		ended.Store(0)
		time.AfterFunc(1500*time.Millisecond, stop)
		certTries(ctx, 100, try)
		if begun.Load() != 2*certPlacesAtOnce || ended.Load() != begun.Load() {
			t.Errorf("after the stop: %d begun, %d ended", begun.Load(), ended.Load())
		}
	})
}
