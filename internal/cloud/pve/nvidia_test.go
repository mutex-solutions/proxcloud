package pve

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNvidiaImage(t *testing.T) {
	for slug, want := range map[string]bool{
		"ubuntu-2604-nvidia": true, "ubuntu-2404-nvidia": true,
		"ubuntu-2604": false, "ubuntu-2604-desktop": false, "9001": false, "": false,
		// An operator's own image: nothing is known of its driver, and it went with every card before.
		"debian-13-nvidia": false, "my-ubuntu-2404-nvidia": false, "ubuntu-24.04-nvidia": false, "ubuntu-2204-nvidia": false,
	} {
		if NvidiaImage(slug) != want {
			t.Errorf("NvidiaImage(%q) = %v", slug, !want)
		}
	}
}

func TestGPUMappings(t *testing.T) {
	cfg := VMConfig{"hostpci0": "mapping=gpu1,pcie=1", "hostpci1": "mapping=nic1", "hostpci2": "0000:41:00", "tags": "g-p40x1"}
	if got := GPUMappings(cfg, p40s); !slices.Equal(got, []string{"gpu1"}) {
		t.Errorf("%v", got)
	}
}

// Which cards the driver image goes with: by the PCI id of the mapping entry, then by the name its node has for the card.
func TestDriverCards(t *testing.T) {
	defer func(d time.Duration) { gpuReadTimeout = d }(gpuReadTimeout)
	gpuReadTimeout = 50 * time.Millisecond
	at := func(node, bus, id string) string {
		return "id=" + id + ",iommugroup=1,node=" + node + ",path=0000:" + bus
	}
	maps := map[string]string{
		"gpu-3090":  at("n1", "01:00", "10de:2204"),
		"gpu-a6000": at("n1", "02:00.0", "10de:2230"),
		"gpu-titan": at("n1", "03:00.0", "10de:1e02"), // the lowest id of Turing
		"gpu-bare":  at("n1", "04:00.0", "10de:2235"), // its node has no name for it
		"gpu-gone":  at("n1", "05:00.0", "10de:2230"), // its node has no such device
		"gpu-p40":   at("n1", "06:00.0", "10de:1b38"),
		"gpu-v100":  at("n1", "07:00.0", "10DE:1DF6"), // the highest id below Turing
		"gpu-amd":   at("n1", "08:00.0", "1002:744c"),
		"gpu-pair":  at("n1", "02:00.0", "10de:2230") + `","` + at("n2", "02:00.0", "10de:2230"),
		"gpu-far":   at("n2", "02:00.0", "10de:2230"),
		"gpu-slow":  at("n3", "02:00.0", "10de:2230"),
	}
	reads := map[string]int{}
	routes := map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/mapping/pci": func(w http.ResponseWriter, _ *http.Request) {
			var rows []string
			for id, entry := range maps {
				rows = append(rows, fmt.Sprintf(`{"id":%q,"map":["%s"]}`, id, entry))
			}
			fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(rows, ","))
		},
		"GET /api2/json/nodes/n1/hardware/pci": func(w http.ResponseWriter, _ *http.Request) {
			reads["n1"]++
			fmt.Fprint(w, `{"data":[
				{"id":"0000:01:00.0","device_name":"GA102 [GeForce RTX 3090]"},{"id":"0000:01:00.1","device_name":"GA102 High Definition Audio Controller"},
				{"id":"0000:02:00.0","device_name":"GA102GL [RTX A6000]"},{"id":"0000:03:00.0","device_name":"TU102 [TITAN RTX]"},{"id":"0000:04:00.0"}]}`)
		},
		"GET /api2/json/nodes/n2/hardware/pci": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(595) },
		"GET /api2/json/nodes/n3/hardware/pci": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	}
	_, c := fakePVE(t, routes)
	s := &Service{C: c}
	short := func(cards []string) string { // "n1 0000:01:00.0 (gpu-3090)" as gpu-3090
		var out []string
		for _, c := range cards {
			_, id, _ := strings.Cut(strings.TrimSuffix(c, ")"), "(")
			out = append(out, strings.TrimPrefix(id, "gpu-"))
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	for _, tt := range []struct {
		mappings, node                       string
		unsupported, geForce, other, silents string
		unknown                              string
	}{
		{mappings: "gpu-3090", geForce: "3090"},
		{mappings: "gpu-a6000", other: "a6000"},
		{mappings: "gpu-titan gpu-bare gpu-gone", geForce: "bare gone titan"},
		{mappings: "gpu-p40 gpu-v100 gpu-amd", unsupported: "amd p40 v100"},
		{mappings: "gpu-3090 gpu-a6000", geForce: "3090", other: "a6000"},
		{mappings: "gpu-pair", other: "pair", silents: "n2"}, // the other card of the model decides
		{mappings: "gpu-far", silents: "n2"},
		{mappings: "gpu-slow", silents: "n3"},
		{mappings: "gpu-pair", node: "n1", other: "pair"},
		{mappings: "gpu-pair", node: "n2", silents: "n2"},
		{mappings: "gpu-none", unknown: "gpu-none"},
		{mappings: "gpu-a6000 gpu-far gpu-none", node: "n1", other: "a6000", unknown: "gpu-far gpu-none"}, // gpu-far is on n2 only
	} {
		clear(reads)
		got, err := s.DriverCards(context.Background(), strings.Fields(tt.mappings), tt.node, true)
		if err != nil || short(got.Unsupported) != tt.unsupported || short(got.GeForce) != tt.geForce || short(got.Other) != tt.other || strings.Join(got.Silent, " ") != tt.silents || strings.Join(got.Unknown, " ") != tt.unknown {
			t.Errorf("%s on %q: %+v, %v", tt.mappings, tt.node, got, err)
		}
		if reads["n1"] > 1 {
			t.Errorf("%s: n1 was read %d times", tt.mappings, reads["n1"])
		}
	}
	// GeForce cards are welcome: only their age is looked at, and no node is asked.
	clear(reads)
	if got, err := s.DriverCards(context.Background(), []string{"gpu-3090", "gpu-p40", "gpu-far"}, "n1", false); err != nil || len(reads) != 0 ||
		short(got.Unsupported) != "p40" || got.GeForce != nil || got.Silent != nil || !slices.Equal(got.Unknown, []string{"gpu-far"}) {
		t.Errorf("without names: %+v, %v, %v", got, err, reads)
	}
	// An answer that is an error is no silence.
	routes["GET /api2/json/nodes/n1/hardware/pci"] = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }
	if got, err := s.DriverCards(context.Background(), []string{"gpu-a6000"}, "", true); err == nil {
		t.Errorf("a node that refuses the read: %+v", got)
	}
}
