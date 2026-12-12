package billing

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseSuspensionOverride(t *testing.T) {
	for _, tc := range []struct{ name, raw, wantError string }{
		{"missing policy", `null`, "enabled"},
		{"missing flag", `{}`, "enabled"},
		{"exempt", `{"enabled":false}`, ""},
		{"unknown mode", `{"enabled":true,"type":"WEEKLY"}`, "BALANCE or DUE_DATE"},
		{"missing cutoff", `{"enabled":true,"type":"BALANCE"}`, "Suspend at"},
		{"null balance", `{"enabled":true,"type":"BALANCE","suspendedAt":{"balance":null}}`, "Suspend at"},
		{"blank balance", `{"enabled":true,"type":"BALANCE","suspendedAt":{"balance":" "}}`, "Suspend at"},
		{"zero balance", `{"enabled":true,"type":"BALANCE","suspendedAt":{"balance":"0.00"}}`, "below zero"},
		{"positive balance", `{"enabled":true,"type":"BALANCE","suspendedAt":{"balance":1}}`, "below zero"},
		{"negative amount", `{"enabled":true,"type":"BALANCE","suspendedAt":{"balance":"-0.01","days":0},"notifications":[{"balance":0}]}`, ""},
		{"invalid warning", `{"enabled":true,"type":"BALANCE","suspendedAt":{"balance":-5},"notifications":[{"balance":0},null]}`, "Warning threshold 2"},
		{"missing days", `{"enabled":true,"type":"DUE_DATE","suspendedAt":{"balance":-5}}`, "Suspend at"},
		{"zero days", `{"enabled":true,"type":"DUE_DATE","suspendedAt":{"days":0}}`, "positive whole"},
		{"fractional days", `{"enabled":true,"type":"DUE_DATE","suspendedAt":{"days":1.5}}`, "positive whole"},
		{"negative days", `{"enabled":true,"type":"DUE_DATE","suspendedAt":{"days":-1}}`, "positive whole"},
		{"no warning days", `{"enabled":true,"type":"DUE_DATE","suspendedAt":{"days":7},"notifications":[{}]}`, "Warning threshold 1"},
		{"negative warning", `{"enabled":true,"type":"DUE_DATE","suspendedAt":{"days":7},"notifications":[{"days":-1}]}`, "Warning threshold 1"},
		{"zero warning days", `{"enabled":true,"type":"DUE_DATE","suspendedAt":{"days":7},"notifications":[{"days":0}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseSuspensionOverride(json.RawMessage(tc.raw))
			if tc.wantError == "" {
				if err != nil || cfg == nil || cfg.Enabled && cfg.SuspendedAt == nil {
					t.Fatalf("unexpected policy: %+v, %v", cfg, err)
				}
			} else if cfg != nil || err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got %+v, %v; want refusal containing %q", cfg, err, tc.wantError)
			}
		})
	}
}
