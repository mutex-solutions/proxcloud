package metal

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
)

var FinishRentalReturnForTest = (*Store).finishRentalReturn

func TestDurableJobPayloads(t *testing.T) {
	raw, err := os.ReadFile("../../durablejobs/testdata/payloads.json")
	if err != nil {
		t.Fatal(err)
	}
	var samples map[string]struct{ Payload json.RawMessage }
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatal(err)
	}
	var p machinePayload
	if err := durablejobs.DecodePayload(samples[durablejobs.MetalMachine].Payload, &p, 0); err != nil || p.MachineID == "" || p.Generation == 0 {
		t.Fatal(p, err)
	}
}
