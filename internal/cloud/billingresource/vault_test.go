package billingresource

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func TestVaultHourProjectionScopeAndLateProof(t *testing.T) {
	start := time.Date(2026, time.December, 31, 23, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	tariff := strings.Repeat("a", 64)
	h := cloud.VaultUsageHour{ID: fmt.Sprintf("vault-hour:project:service:%d", start.Unix()), From: start, Until: end, ObservedAt: end.Add(5 * time.Minute),
		Scope:   cloud.VaultUsageScope{Project: "project", Service: "service", Region: "region", Payer: "payer", Organization: "owner-org", Installation: "install", Generation: "opaque-generation", Cluster: "cluster", Seal: "seal", Continuity: strings.Repeat("b", 64)},
		Secrets: 10, Keys: 2, Tariff: tariff}
	for _, inputs := range []struct {
		payer, service, region, install, tariff string
		at                                      time.Time
	}{
		{"payer", "service", "region", "install", tariff, end},
		{"foreign", "service", "region", "install", tariff, h.ObservedAt},
		{"payer", "foreign", "region", "install", tariff, h.ObservedAt},
		{"payer", "service", "foreign", "install", tariff, h.ObservedAt},
		{"payer", "service", "region", "foreign", tariff, h.ObservedAt},
		{"payer", "service", "region", "install", "different", h.ObservedAt},
	} {
		if b := VaultHour(h, inputs.payer, inputs.service, inputs.region, inputs.install, inputs.tariff, inputs.at); b != nil {
			t.Fatal("unobserved or mismatched receipt projected")
		}
	}
	b := VaultHour(h, "payer", "service", "region", "install", tariff, h.ObservedAt)
	if b == nil || !b.DeletedAt.Equal(end) || b.Values["secret_count"] != 10 || b.Values["key_count"] != 2 {
		t.Fatalf("wrong late proof projection: %+v", b)
	}
	data, err := json.Marshal(b.Values)
	if err != nil || strings.Contains(string(data), "opaque-generation") || strings.Contains(string(data), "owner-org") {
		t.Fatal("private owner or generation escaped to billing metadata")
	}
	h.Secrets, h.Keys = 0, 0
	if b := VaultHour(h, "payer", "service", "region", "install", tariff, h.ObservedAt); b != nil {
		t.Fatal("zero usage became a charge")
	}
}
