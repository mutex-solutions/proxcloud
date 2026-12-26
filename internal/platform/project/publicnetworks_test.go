package project

import "testing"

func TestPublicNetworkAllowed(t *testing.T) {
	// nil allow-list = all allowed
	if !publicNetworkAllowed(&Project{}, "west", "vmbr0") {
		t.Fatal("nil list must allow")
	}
	// empty list = none
	if publicNetworkAllowed(&Project{PublicNetworkIds: []string{}}, "west", "vmbr0") {
		t.Fatal("empty list must deny")
	}
	p := &Project{PublicNetworkIds: []string{"vmbr0", "east/vmbr1"}}
	for _, provider := range []string{"east", "west"} {
		if !publicNetworkAllowed(p, provider, "vmbr0") || publicNetworkAllowed(p, provider, "vmbr1") != (provider == "east") {
			t.Errorf("wrong allow-list on %s", provider)
		}
	}
	if publicNetworkAllowed(p, "west", "east/vmbr1") {
		t.Fatal("a scoped entry is not a bare network ID")
	}
}
