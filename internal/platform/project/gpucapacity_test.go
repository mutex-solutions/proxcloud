package project

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestGPUCapacityEntryShape(t *testing.T) {
	e := gpuCapacityEntry{Model: "nvidia-4090", Available: 1, Total: 2}
	if e.Available > e.Total {
		t.Fatal("impossible capacity")
	}
}

// Servers and Kubernetes nodes get different cards, so a model has two sets of numbers, and one without cards for nodes only
// the first.
func TestGPUCapacityOfServersAndNodes(t *testing.T) {
	card := func(node, addr, id, group string) string {
		return fmt.Sprintf("node=%s,path=%s,id=10de:%s,iommugroup=%s,description=proxcloud socket=0 at=pci0000:15/%[2]s peers=none", node, addr, id, group)
	}
	mappings, _ := json.Marshal(map[string]any{"data": []any{
		map[string]any{"id": "gpu1", "map": []string{card("n1", "0000:16:00.0", "2204", "1")}},
		map[string]any{"id": "gpu2", "map": []string{card("n1", "0000:26:00.0", "2230", "9")}},
		map[string]any{"id": "k8s-3090", "map": []string{card("n1", "0000:17:00.0", "2204", "2"), card("n1", "0000:18:00.0", "2204", "3"),
			card("n2", "0000:16:00.0", "2204", "1"), card("n2", "0000:17:00.0", "2204", "2")}},
		map[string]any{"id": "k8s-4090", "map": []string{card("n2", "0000:20:00.0", "2684", "5")}},
	}})
	lists, most := 0, 100 // how often the mappings are asked for, and how often Proxmox answers
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api2/json/cluster/mapping/pci":
			if lists++; lists > most {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write(mappings)
		case "/api2/json/cluster/resources":
			_, _ = w.Write([]byte(`{"data":[{"type":"qemu","vmid":101,"node":"n1","name":"worker"}]}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"hostpci0":"mapping=k8s-3090,pcie=1"}}`))
		}
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{pveFor: func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }}
	capacity := func(site string, gpus map[string]any) string {
		caps, err := h.gpuCapacityForService(context.Background(), &externalservice.ExternalService{ID: t.Name() + site, Config: map[string]any{"gpus": gpus}})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(caps)
		return string(raw)
	}
	gpus := map[string]any{"gpu1": map[string]any{"alias": "nvidia-3090"}, "gpu2": map[string]any{"alias": "nvidia-a6000"},
		"k8s-3090": map[string]any{"alias": "nvidia-3090", "kubernetes": true}, "k8s-4090": map[string]any{"alias": "nvidia-4090", "kubernetes": true}}
	const a6000 = `{"model":"nvidia-a6000","available":1,"total":1,"maxPerServer":1,"maxOnOneSocket":1}]`
	if got, want := capacity("both", gpus), `[{"model":"nvidia-3090","available":1,"total":1,"maxPerServer":1,"maxOnOneSocket":1,"kubernetes":{"available":3,"total":4,"maxPerServer":2}},`+
		`{"model":"nvidia-4090","available":0,"total":0,"maxPerServer":0,"maxOnOneSocket":0,"kubernetes":{"available":1,"total":1,"maxPerServer":1}},`+a6000; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	// A site that sets no card apart depends on one read of the mappings, as before there was such a thing.
	delete(gpus, "k8s-3090")
	delete(gpus, "k8s-4090")
	lists, most = 0, 1
	if got, want := capacity("servers", gpus), `[{"model":"nvidia-3090","available":1,"total":1,"maxPerServer":1,"maxOnOneSocket":1},`+a6000; got != want || lists != 1 {
		t.Errorf("%d reads, %s\nwant %s", lists, got, want)
	}
}
