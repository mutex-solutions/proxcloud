package cloud

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestVaultUsageHourProof(t *testing.T) {
	from := time.Date(2026, time.December, 31, 23, 0, 0, 0, time.UTC)
	scope := VaultUsageScope{Project: "project", Service: "service", Region: "region", Payer: "payer", Organization: "org", Installation: "install", Generation: "generation", Cluster: "cluster", Seal: "seal", Continuity: strings.Repeat("b", 64)}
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
		{"project returns to same payer after move", func(a *VaultUsageObservation) { a.Scope.ProjectMove = "changed" }},
		{"organization returns to same payer after move", func(a *VaultUsageObservation) { a.Scope.OrgMove = "changed" }},
		{"project transferred back", func(a *VaultUsageObservation) { a.Scope.Transfer = "changed" }},
		{"generation replacement", func(a *VaultUsageObservation) { a.Scope.Generation = "replacement" }},
		{"service mismatch", func(a *VaultUsageObservation) { a.Scope.Service = "other" }},
		{"restore fence changed", func(a *VaultUsageObservation) { a.Scope.Continuity = strings.Repeat("c", 64) }},
		{"tariff disabled", func(a *VaultUsageObservation) { a.Tariff = "" }},
		{"impossible count", func(a *VaultUsageObservation) { a.Keys = 11 }},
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
	for _, tt := range []struct {
		name                                 string
		secrets, keys, wantSecrets, wantKeys int
	}{
		{"rotation or reservation only", 10, 2, 10, 2},
		{"more at the end", 12, 3, 10, 2},
		{"fewer at the end", 7, 0, 7, 0},
		{"one up and one down", 12, 1, 10, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			after := end
			after.Revision, after.Secrets, after.Keys = "new", tt.secrets, tt.keys
			h := qualifyVaultHour(before, after)
			if h == nil || h.ID != first.ID || h.Secrets != tt.wantSecrets || h.Keys != tt.wantKeys {
				t.Fatalf("hour %+v; want %d secrets and %d keys", h, tt.wantSecrets, tt.wantKeys)
			}
		})
	}
	before.Scope.Payer, end.Scope.Payer = "other", "other"
	if second := qualifyVaultHour(before, end); second == nil || second.ID != first.ID {
		t.Fatal("payer change may not allocate another receipt key")
	}
}

func TestVaultMeterOrderedCadence(t *testing.T) {
	base := time.Date(2026, time.December, 31, 21, 0, 0, 0, time.UTC)
	scope := VaultUsageScope{Project: "project", Service: "service", Region: "region", Payer: "payer", Organization: "org", Installation: "install", Generation: "generation", Cluster: "cluster", Seal: "seal", Continuity: strings.Repeat("b", 64)}
	baseSample := VaultUsageObservation{Scope: scope, Revision: "ledger", Tariff: strings.Repeat("a", 64), Secrets: 1}
	// 21:50, 22:05, 22:50, 23:05, 23:50, 00:05, 00:50, 01:05 UTC.
	minutes := []int{50, 65, 110, 125, 170, 185, 230, 245}
	for _, tt := range []struct {
		name              string
		skip, fail, crash int
		want              []int
	}{
		{"all observations", -1, -1, -1, []int{60, 120, 180}},
		{"missing 22:50", 110, -1, -1, []int{180}},
		{"missing 23:05", 125, -1, -1, []int{180}},
		{"failed 23:50", -1, 170, -1, []int{60}},
		{"failed 00:05", -1, 185, -1, []int{60}},
		{"crashed at 23:50", -1, -1, 170, []int{60}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var s vaultMeterCheckpoint
			var got []int
			keys := map[string]bool{}
			for _, minute := range minutes {
				if minute == tt.skip {
					continue
				}
				at := base.Add(time.Duration(minute) * time.Minute)
				if !s.begin(at) {
					t.Fatal("fresh attempt rejected")
				}
				if minute == tt.crash {
					continue
				}
				a := baseSample
				a.Observed = at.Add(time.Second)
				var proof *VaultUsageObservation = &a
				if minute == tt.fail {
					proof = nil
				}
				if h := s.finish(at, proof); h != nil {
					if keys[h.ID] {
						t.Fatal("duplicate qualified hour")
					}
					keys[h.ID] = true
					got = append(got, int(h.From.Sub(base)/time.Minute))
				}
				if s.begin(at.Add(-time.Minute)) || s.finish(at, proof) != nil || len(s.Windows) > 2 {
					t.Fatal("stale attempt, duplicate completion, or unbounded window")
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("qualified %v; want %v", got, tt.want)
			}
		})
	}
}

// Only the opening and the closing sample of an hour set its counts. The two
// inside it must succeed, but a short dip in them does not lower the charge.
func TestVaultMeterChargesLowerOfBracketingSamples(t *testing.T) {
	base := time.Date(2026, time.December, 31, 21, 0, 0, 0, time.UTC)
	a := VaultUsageObservation{Scope: VaultUsageScope{Project: "p", Service: "s", Payer: "payer", Organization: "org", Region: "region",
		Installation: "site", Generation: "gen", Cluster: "cluster", Seal: "seal", Continuity: strings.Repeat("b", 64)}, Tariff: strings.Repeat("a", 64)}
	var s vaultMeterCheckpoint
	var got [][2]int
	// The revision changes at every sample, as with a key that is rotated each hour.
	for i, sample := range []struct{ minute, secrets, keys int }{
		{50, 8, 2}, {65, 0, 0}, {110, 9, 3}, {125, 9, 3}, {170, 4, 3}, {185, 9, 1}, {230, 9, 3}, {245, 9, 3},
	} {
		at := base.Add(time.Duration(sample.minute) * time.Minute)
		if !s.begin(at) {
			t.Fatal("fresh attempt rejected")
		}
		a.Observed, a.Revision, a.Secrets, a.Keys = at.Add(time.Second), string(rune('a'+i)), sample.secrets, sample.keys
		if h := s.finish(at, &a); h != nil {
			got = append(got, [2]int{h.Secrets, h.Keys})
		}
	}
	// 22:00 has 8/2 at 21:50 and 9/3 at 23:05; 23:00 has 9/3 and 9/1; 00:00 has 4/3 and 9/3.
	if want := [][2]int{{8, 2}, {9, 1}, {4, 3}}; !slices.Equal(got, want) {
		t.Fatalf("charged %v; want %v", got, want)
	}
}

func TestVaultMeterWalkCrossesCutoff(t *testing.T) {
	midnight := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	sample := VaultUsageObservation{
		Scope: VaultUsageScope{Project: "p", Service: "s", Payer: "payer", Organization: "org", Region: "region",
			Installation: "site", Generation: "gen", Cluster: "cluster", Seal: "seal", Continuity: strings.Repeat("b", 64)},
		Revision: "ledger", Tariff: strings.Repeat("a", 64), Secrets: 1,
	}
	for _, tc := range []struct {
		name          string
		start, finish time.Duration
		wantHour      bool
	}{
		{"late opening completes before midnight", -2 * time.Second, -time.Second, true},
		{"opening finishes at midnight", -time.Second, 0, false},
		{"opening finishes after midnight", -time.Second, time.Second, false},
		{"walk started before opening window", -20*time.Minute - time.Second, -20 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var meter vaultMeterCheckpoint
			walk := func(start, finish time.Duration) *VaultUsageHour {
				t.Helper()
				at := midnight.Add(start)
				if !meter.begin(at) {
					t.Fatal("new sample rejected")
				}
				a := sample
				a.Observed = midnight.Add(finish)
				return meter.finish(at, &a)
			}
			walk(-70*time.Minute, -70*time.Minute+time.Second) // 22:50 opens the last hour of December
			walk(-55*time.Minute, -55*time.Minute+time.Second) // 23:05
			if h := walk(tc.start, tc.finish); h != nil {
				t.Fatalf("late walk substituted for the closing sample: %+v", h)
			}
			for _, minute := range []int{5, 50, 65, 110, 125} {
				at := time.Duration(minute) * time.Minute
				h := walk(at, at+time.Second)
				// A missed 23:50 invalidates both adjacent hours. A fresh
				// 00:50 opening must still qualify 01:00–02:00 normally.
				want := minute == 125 || (tc.wantHour && (minute == 5 || minute == 65))
				if (h != nil) != want || h != nil && !h.Until.Equal(midnight.Add(at-5*time.Minute)) {
					t.Fatalf("minute %d: receipt %+v, want qualified=%t", minute, h, want)
				}
			}
		})
	}
}
