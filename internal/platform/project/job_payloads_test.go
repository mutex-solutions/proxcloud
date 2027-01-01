package project

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
)

func TestDurableJobPayloads(t *testing.T) {
	raw, err := os.ReadFile("../../durablejobs/testdata/payloads.json")
	if err != nil {
		t.Fatal(err)
	}
	var samples map[string]struct{ Payload json.RawMessage }
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatal(err)
	}
	for kind, dst := range map[string]any{
		durablejobs.KamajiRelease: &kamajiReleasePayload{},
		durablejobs.ServerPower:   &serverPowerPayload{},
		durablejobs.ServerCreate:  &serverJobPayload{},
		durablejobs.ImageCreate:   &serverJobPayload{},
		durablejobs.ServerRebuild: &serverRebuildPayload{},
		durablejobs.Migration:     &struct{}{},
		durablejobs.ServerImport:  &fileLinks{},
		durablejobs.CodingTurn:    &codingTurnPayload{},
	} {
		t.Run(kind, func(t *testing.T) {
			if err := durablejobs.DecodePayload(samples[kind].Payload, dst, 0); err != nil {
				t.Fatal(err)
			}
		})
	}
}
