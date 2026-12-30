package cloud

import (
	"strings"
	"testing"
	"time"
)

func TestVaultUsageHourProof(t *testing.T) {
	from := time.Date(2026, time.December, 31, 23, 0, 0, 0, time.UTC)
	scope := VaultUsageScope{"project", "service", "region", "payer", "org", "install", "generation", "cluster", "seal", strings.Repeat("b", 64)}
	before := VaultUsageObservation{Scope: scope, Observed: from.Add(-10 * time.Minute), Revision: "revision", Tariff: strings.Repeat("a", 64), Secrets: 10, Keys: 2}
	end := before
	end.Observed = from.Add(time.Hour + 5*time.Minute)
	first := qualifyVaultHour(before, end)
	if first == nil || !first.Valid() || !first.From.Equal(from) || first.Secrets != 10 || first.Keys != 2 {
		t.Fatalf("valid closing hour: %+v", first)
	}
	if retry := qualifyVaultHour(before, end); retry == nil || retry.ID != first.ID {
		t.Fatalf("retry changed invoice key: %+v", retry)
	}
	for _, tt := range []struct {
		name string
		edit func(*VaultUsageObservation)
	}{
		{"payer move", func(a *VaultUsageObservation) { a.Scope.Payer = "other" }},
		{"generation replacement", func(a *VaultUsageObservation) { a.Scope.Generation = "replacement" }},
		{"service mismatch", func(a *VaultUsageObservation) { a.Scope.Service = "other" }},
		{"restore fence changed", func(a *VaultUsageObservation) { a.Scope.Continuity = strings.Repeat("c", 64) }},
		{"tariff disabled", func(a *VaultUsageObservation) { a.Tariff = "" }},
		{"ledger mutation", func(a *VaultUsageObservation) { a.Revision = "new" }},
		{"counts drift", func(a *VaultUsageObservation) { a.Keys++ }},
		{"stop then resume", func(a *VaultUsageObservation) { a.StoppedAt = from.Add(time.Minute) }},
		{"late beyond bracket", func(a *VaultUsageObservation) { a.Observed = from.Add(2 * time.Hour) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			after := end
			tt.edit(&after)
			if h := qualifyVaultHour(before, after); h != nil {
				t.Fatalf("uncertain hour qualified: %+v", h)
			}
		})
	}
	before.Scope.Payer, end.Scope.Payer = "other", "other"
	if second := qualifyVaultHour(before, end); second == nil || second.ID != first.ID {
		t.Fatal("payer change may not allocate another receipt key")
	}
}
