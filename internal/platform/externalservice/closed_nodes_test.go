package externalservice

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestClosedNodesFollowProviderCredentials(t *testing.T) {
	s := NewService(nil, textcrypt.New("fixture-key"))
	es := &ExternalService{ID: "compute", Config: map[string]any{"provider": "proxmox"}}
	plain := s.Decrypt(es).PVEConfig()
	if plain.ClosedNodes != nil {
		t.Fatal("gate configured without a reader")
	}
	serialized := func() []byte {
		b, err := json.Marshal([]any{es, es.PVEConfig()})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before := serialized()
	s.ClosedNodes = func(_ context.Context, id string) ([]string, error) { return []string{id}, nil }
	s.Decrypt(es)
	if !bytes.Equal(before, serialized()) {
		t.Fatal("callback changed provider JSON")
	}
	gateway, _ := es.PVECSIGatewayConfig()
	for _, cfg := range []pve.Config{es.PVEConfig(), gateway, es.PVEMediaFenceConfig()} {
		if cfg.ClosedNodes == nil {
			t.Fatal("provider credential lost the gate")
		}
		if nodes, err := cfg.ClosedNodes(t.Context()); err != nil || !slices.Equal(nodes, []string{"compute"}) {
			t.Fatalf("wrong provider: %v, %v", nodes, err)
		}
	}
	if s.Decrypt(&ExternalService{Config: map[string]any{"provider": "kamaji"}}).PVEConfig().ClosedNodes != nil {
		t.Fatal("gate on a non-Proxmox provider")
	}
}
