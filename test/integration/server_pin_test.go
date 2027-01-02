//go:build integration

package integration

import (
	"slices"
	"strings"
	"testing"
)

const netPin = "10.0.0.30" // the private address of server 101 of restoredSite

func (f *netPVE) filter(id int, nic string) (set []string, exists bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	set, exists = f.sets[id]["ipfilter-"+nic]
	return slices.Clone(set), exists
}

// A public network is attached with one set of firewall writes for its own card. The filter of the running server's
// private card is not rebuilt: an attach that stopped in between left that card without one, and it sent nothing more.
func TestPublicAttachLeavesThePrivateFilterAlone(t *testing.T) {
	s := newRestoredSite(t)
	s.sync()
	if got, _ := s.f.filter(101, "net0"); !slices.Equal(got, []string{netPin}) {
		t.Fatalf("before the attach the private card's filter is %v", got)
	}
	s.f.mu.Lock()
	s.f.writes = nil
	s.f.mu.Unlock()
	ip := s.attach("p1", 101)
	if got, _ := s.f.filter(101, "net1"); !slices.Equal(got, []string{ip}) {
		t.Fatalf("the public card's filter is %v, its address %s", got, ip)
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	made := 0
	for _, w := range s.f.writes {
		if strings.Contains(w, "ipfilter-net0") {
			t.Errorf("the attach wrote the private card's filter: %s", w)
		}
		if strings.HasSuffix(w, "/firewall/ipset") {
			made++
		}
	}
	if made != 1 || !slices.Equal(s.f.sets[101]["ipfilter-net0"], []string{netPin}) {
		t.Errorf("%d sets made, the private card's is %v", made, s.f.sets[101]["ipfilter-net0"])
	}
}

// What an attach of an older version left when it was cut off is mended by the sync. A set that holds anything the
// attach does not write is somebody's, and a server on which an action runs waits.
func TestSyncMendsThePrivateFilter(t *testing.T) {
	s := newRestoredSite(t)
	s.sync()
	set := func(entries []string, exists bool) {
		s.f.mu.Lock()
		defer s.f.mu.Unlock()
		if delete(s.f.sets[101], "ipfilter-net0"); exists {
			s.f.sets[101]["ipfilter-net0"] = entries
		}
	}
	for _, tc := range []struct {
		name   string
		had    []string
		exists bool
		want   []string
	}{
		{"no set", nil, false, []string{netPin}},
		{"an empty set", nil, true, []string{netPin}},
		{"the whole subnet", []string{"10.0.0.0/24"}, true, []string{netPin}},
		{"an address of the operator", []string{netPin, "10.0.0.99"}, true, []string{netPin, "10.0.0.99"}},
	} {
		set(tc.had, tc.exists)
		s.sync()
		if got, _ := s.f.filter(101, "net0"); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v after the sync, want %v", tc.name, got, tc.want)
		}
	}
	if got, exists := s.f.filter(102, "net0"); exists {
		t.Errorf("a server with an address of DHCP got the filter %v", got)
	}

	set(nil, false)
	_, release, held, err := s.ps.HoldServer(t.Context(), 101, 0)
	if err != nil || !held {
		t.Fatal(held, err)
	}
	s.sync()
	if got, exists := s.f.filter(101, "net0"); exists {
		t.Errorf("written while an action runs on the server: %v", got)
	}
	release()
	s.sync()
	if got, _ := s.f.filter(101, "net0"); !slices.Equal(got, []string{netPin}) {
		t.Errorf("after the action: %v", got)
	}
}
