package project

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// A balancer that changed its listeners from certificate A to B serves A no more only when every appliance that is there has the config
// of now, and waits for no other change.
func TestLBSettled(t *testing.T) {
	file := strings.Repeat("b", 64)
	spec := pve.LBSpec{Listeners: []pve.LBListener{{Port: 443, Protocol: "https", Pool: "web", Certificates: []string{"b"}, CertFiles: []string{file}}}, Pools: []pve.LBPool{{Name: "web", Protocol: "http"}}}
	now := lbHash(pve.RenderHAProxy(spec))
	up, old := lbAppliance{State: lbAppUp, HAProxyHash: now}, lbAppliance{State: lbAppUp, HAProxyHash: "a"}
	for what, c := range map[string]struct {
		apps []lbAppliance
		want bool
	}{
		"both":                  {[]lbAppliance{up, up}, true},
		"one has the old one":   {[]lbAppliance{up, old}, false},
		"one is down":           {[]lbAppliance{up, {State: lbAppDown, HAProxyHash: now}}, false},
		"one waits":             {[]lbAppliance{up, {State: lbAppUp, HAProxyHash: now, Reason: lbWaitsPrefix + "x"}}, false},
		"the VM of one is gone": {[]lbAppliance{up, {State: lbAppGone, HAProxyHash: "a"}}, true},
	} {
		if got := lbSettled(&loadBalancer{HA: true, Status: lbStatusActive, AppliedHash: now, Appliances: c.apps, LBSpec: spec}, nil); got != c.want {
			t.Errorf("%s: %v", what, got)
		}
	}

	// The UDP listeners are not looked at: their files hold no certificate. One that takes the place of an https listener changes
	// HAProxy's config as well, and that is waited for.
	udp := pve.LBSpec{Listeners: []pve.LBListener{{Port: 443, Protocol: "udp", Pool: "dns"}}, Pools: append(slices.Clone(spec.Pools), pve.LBPool{Name: "dns", Protocol: "udp", Algorithm: "roundrobin", Members: []pve.LBMember{{Node: true, Port: 53, Weight: 1, Address: "10.0.0.11"}}})}
	both := udp
	both.Listeners = append(slices.Clone(udp.Listeners), pve.LBListener{Port: 8443, Protocol: "https", Pool: "web", Certificates: []string{"b"}, CertFiles: []string{file}})
	if lvs, haproxy := pve.RenderLVS(both, []string{"203.0.113.10"}), pve.RenderHAProxy(both); lvs == "" || strings.Contains(lvs, file) || !strings.Contains(haproxy, file) {
		t.Errorf("a certificate is in the files of the UDP listeners, or not in HAProxy's: %s\n%s", lvs, haproxy)
	}
	for what, c := range map[string]struct {
		spec    pve.LBSpec
		haproxy string
		want    bool
	}{
		"a UDP change that no appliance has":  {both, lbHash(pve.RenderHAProxy(both)), true},
		"an https listener that is a UDP one": {udp, now, false},
	} {
		a := lbAppliance{State: lbAppUp, HAProxyHash: c.haproxy, LVSHash: "of before"}
		if got := lbSettled(&loadBalancer{HA: true, Status: lbStatusActive, Appliances: []lbAppliance{a, a}, LBSpec: c.spec}, nil); got != c.want {
			t.Errorf("%s: %v", what, got)
		}
	}
}

// What a revocation waits for, and which one the page speaks of.
func TestCertificateRevocationViews(t *testing.T) {
	now := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { u := now.Add(d); return &u }
	cur, late := lbCertPlace{Kind: "load-balancer", Ref: "1", Name: "a", State: lbPlaceCurrent}, lbCertPlace{Kind: "load-balancer", Ref: "2", Name: "b", State: lbPlacePartial}
	other := lbCertPlace{Kind: "load-balancer", Ref: "3", Name: "c", State: lbPlaceBehind}
	names := func(places []lbCertPlace) (out []string) {
		for _, p := range places {
			out = append(out, p.Name)
		}
		return out
	}
	for state, waits := range map[string]bool{lbPlaceCurrent: false, lbPlacePartial: true, lbPlaceBehind: true, lbPlaceUpdating: true, lbPlaceWaiting: true, "DELIVERED": true, "NEVER_SEEN": true, "": true} {
		if got := certWaitsFor(&lbCertificate{Generation: 2}, 1, []lbCertPlace{{Name: "p", State: state}}, nil); (len(got) > 0) != waits {
			t.Errorf("a place that is %q: %+v", state, got)
		}
	}
	if got := names(certWaitsFor(nil, 1, nil, []lbCertPlace{other})); !slices.Equal(got, []string{"c"}) {
		t.Errorf("a certificate that was deleted: %v", got)
	}
	if got := names(certWaitsFor(&lbCertificate{Generation: 2}, 1, []lbCertPlace{cur, late}, []lbCertPlace{late, other})); !slices.Equal(got, []string{"b", "c"}) {
		t.Errorf("one that names it is not named twice: %v", got)
	}

	order := func(base int64, r acme.Revocation) acme.Order {
		return acme.Order{CertificateID: "x", BaseGeneration: base, NotAfter: at(time.Hour), Revocation: &r}
	}
	done, open := acme.Revocation{EndedAt: at(-time.Minute), Result: acme.Revoked}, acme.Revocation{At: *at(time.Minute)}
	ended := order(3, done)
	ended.NotAfter = at(-time.Second)
	c := &lbCertificate{ID: "x", Generation: 4}
	for what, w := range map[string]struct {
		rows       []acme.Order
		places     []lbCertPlace
		state      string
		generation int
	}{
		"none":                         {nil, nil, "", 0},
		"another certificate's":        {[]acme.Order{{CertificateID: "y", NotAfter: at(time.Hour), Revocation: &open}}, nil, "", 0},
		"the newest that is done":      {[]acme.Order{order(1, done), order(2, done), order(0, done)}, nil, certRevokeDone, 3},
		"one that is open first":       {[]acme.Order{order(2, done), order(1, open), order(0, open)}, []lbCertPlace{late}, certRevokeWaiting, 2},
		"nothing left to wait for":     {[]acme.Order{order(2, open)}, []lbCertPlace{cur}, certRevokeAsking, 3},
		"its time has come":            {[]acme.Order{order(2, acme.Revocation{At: now})}, []lbCertPlace{late}, certRevokeAsking, 3},
		"one that has ended since":     {[]acme.Order{ended}, nil, "", 0},
		"one that ended too early for": {[]acme.Order{order(2, acme.Revocation{EndedAt: at(0), Result: acme.Expired})}, nil, "", 0},
	} {
		v := certRevocationOf(c, w.rows, w.places, nil, now)
		if v == nil {
			v = &certRevocationView{}
		}
		if v.State != w.state || v.Generation != w.generation || (len(v.WaitsFor) > 0) != (w.state == certRevokeWaiting) {
			t.Errorf("%s: %+v", what, v)
		}
	}
}
