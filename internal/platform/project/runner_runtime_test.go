package project

import (
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"testing"
)

func TestRunnerRuntimeOffAndDedicatedAddresses(t *testing.T) {
	h := new(Handler)
	if h.RunnerRuntimeConfigured() || NewRunnerSiteLeases(nil, nil) != nil {
		t.Fatal("enabled without site/registrar")
	}
	s := RunnerNetworkSettings{CIDR: "10.55.0.0/29", Gateway: "10.55.0.2"}
	used := map[string]bool{"10.55.0.1": true}
	for _, want := range []string{"10.55.0.3", "10.55.0.4", "10.55.0.5", "10.55.0.6"} {
		got, e := runnerAddress(s, used)
		if got != want || e != nil {
			t.Fatal(got, e)
		}
		used[got] = true
	}
	if _, e := runnerAddress(s, used); e != runners.ErrBlocked {
		t.Fatal("exhausted subnet allocated")
	}
	for _, cidr := range []string{"::/0", "0.0.0.0/0", "10.55.0.1/29"} {
		s.CIDR = cidr
		if _, e := runnerAddress(s, nil); e == nil {
			t.Fatal(cidr)
		}
	}
}
