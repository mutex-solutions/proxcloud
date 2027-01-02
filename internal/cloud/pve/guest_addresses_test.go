package pve

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// The addresses that VMs have on one network: static ones off the config, and the ip filter for a load balancer pair and
// the port VM of a physical server. A VM on a node that is away is left out. One that cannot be read otherwise is an
// error, or its address would count as free.
func TestGuestAddresses(t *testing.T) {
	broken := false
	answers := map[string]string{
		"/cluster/resources": `[{"type":"node","node":"n1","status":"online"},{"type":"node","node":"n2","status":"online"},{"type":"node","node":"n3","status":"offline"},
			{"type":"qemu","vmid":101,"node":"n1","name":"web","status":"running"},
			{"type":"qemu","vmid":102,"node":"n1","name":"lb","tags":"proxcloud;pc-lb-abc","status":"running"},
			{"type":"qemu","vmid":103,"node":"n2","name":"port","pool":"` + MetalPortPool + `","status":"running"},
			{"type":"qemu","vmid":104,"node":"n2","name":"dhcp","status":"running"},
			{"type":"qemu","vmid":105,"node":"n2","name":"image","template":1,"status":"stopped"},
			{"type":"qemu","vmid":106,"node":"n3","name":"away","status":"unknown"},
			{"type":"qemu","vmid":107,"node":"n2","name":"gone","status":"stopped"},
			{"type":"lxc","vmid":108,"node":"n2","name":"ct","status":"running"}]`,
		"/nodes/n1/qemu/101/config":                       `{"smbios1":"uuid=original","net0":"virtio=BC:24:11:00:00:01,bridge=v1","ipconfig0":"ip=10.0.0.5/24","net1":"virtio=BC:24:11:00:00:02,bridge=pub,firewall=1","ipconfig1":"ip=198.51.100.5/24,gw=198.51.100.1"}`,
		"/nodes/n1/qemu/102/config":                       `{"tags":"proxcloud;pc-lb-abc","net0":"virtio=BC:24:11:00:00:03,bridge=v1","ipconfig0":"ip=10.0.0.6/24","net1":"virtio=BC:24:11:00:00:04,bridge=pub"}`,
		"/nodes/n1/qemu/102/firewall/ipset":               `[{"name":"ipfilter-net0"},{"name":"ipfilter-net1"}]`,
		"/nodes/n1/qemu/102/firewall/ipset/ipfilter-net1": `[{"cidr":"198.51.100.9"},{"cidr":"fe80::/10"}]`,
		"/nodes/n2/qemu/103/config":                       `{"net0":"virtio=BC:24:11:00:00:05,bridge=pub"}`,
		"/nodes/n2/qemu/103/firewall/ipset":               `[{"name":"ipfilter-net0"}]`,
		"/nodes/n2/qemu/103/firewall/ipset/ipfilter-net0": `[{"cidr":"198.51.100.12/32"}]`,
		"/nodes/n2/qemu/104/config":                       `{"net0":"virtio=BC:24:11:00:00:06,bridge=pub","ipconfig0":"ip=dhcp"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api2/json")
		switch body, ok := answers[path]; {
		case broken && path == "/nodes/n1/qemu/101/config":
			http.Error(w, "permission denied", http.StatusForbidden)
		case ok:
			_, _ = w.Write([]byte(`{"data":` + body + `}`))
		case strings.HasPrefix(path, "/nodes/n2/qemu/107/"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errors":{"vmid":"Configuration file 'nodes/n2/qemu-server/107.conf' does not exist"}}`))
		default:
			t.Errorf("read %s", path)
			http.Error(w, "no fake", http.StatusNotImplemented)
		}
	}))
	defer srv.Close()
	s, err := NewService(Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GuestAddresses(t.Context(), "pub")
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(got, func(a, b GuestAddress) int { return a.VMID - b.VMID })
	want := []GuestAddress{
		{Node: "n1", VMID: 101, UUID: "original", NIC: "net1", Network: "pub", IP: "198.51.100.5", Prefix: 24},
		{Node: "n1", VMID: 102, NIC: "net1", Network: "pub", IP: "198.51.100.9", LB: "abc"},
		{Node: "n2", VMID: 103, NIC: "net0", Network: "pub", IP: "198.51.100.12"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if has, err := s.HasGuestAddress(t.Context(), want[1]); err != nil || !has {
		t.Fatalf("the balancer's address read again: %v %v", has, err)
	}
	// An address that the card's filter does not allow is not in use: the config is that of an old snapshot.
	const filter = "/nodes/n1/qemu/101/firewall/ipset"
	for entries, in := range map[string]bool{`[{"cidr":"198.51.100.5"}]`: true, `[{"cidr":"198.51.100.7"}]`: false, `[]`: false, "": true} {
		answers[filter], answers[filter+"/ipfilter-net1"] = `[{"name":"ipfilter-net1"}]`, entries
		if entries == "" { // a server without such a filter
			answers[filter] = `[]`
		}
		if has, err := s.HasGuestAddress(t.Context(), want[0]); err != nil || has != in {
			t.Fatalf("with the filter %q: %v %v, want %v", entries, has, err, in)
		}
	}
	other := want[0]
	other.UUID = "replacement"
	if has, err := s.HasGuestAddress(t.Context(), other); err != nil || has {
		t.Fatalf("same NIC on another VM: %v %v", has, err)
	}
	other = want[0]
	other.IP = "198.51.100.6"
	if has, err := s.HasGuestAddress(t.Context(), other); err != nil || has {
		t.Fatalf("an address the VM does not have: %v %v", has, err)
	}
	broken = true
	if got, err := s.GuestAddresses(t.Context(), "pub"); err == nil {
		t.Fatalf("a VM that cannot be read counts as one without an address: %+v", got)
	}
}
