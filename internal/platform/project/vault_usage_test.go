package project

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

func TestVaultMeterLargeHealthyInstallation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		groups := make([][]vaultBindingRecord, 5)
		for i := range groups {
			groups[i] = []vaultBindingRecord{{Owner: vaultOwner{Installation: strconv.Itoa(i)}}}
		}
		groups[0] = slices.Repeat(groups[0], 8)
		start := time.Now()
		var sampled int
		var lastAt time.Time
		sampleVaultInstallations(ctx, groups, func(ctx context.Context, row vaultBindingRecord) (bool, error) {
			if row.Owner.Installation == "0" {
				select {
				case <-ctx.Done():
					return false, ctx.Err()
				case <-time.After(350 * time.Millisecond):
					sampled++
				}
			}
			if row.Owner.Installation == "4" {
				lastAt = time.Now()
			}
			return false, nil
		})
		if sampled != len(groups[0]) {
			t.Errorf("sampled %d of %d projects at the large installation", sampled, len(groups[0]))
		}
		if !lastAt.Equal(start) {
			t.Errorf("last installation did not start as soon as a slot opened: %v", lastAt)
		}
	})
}

func TestVaultMeterTimeoutReleasesSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		stall := vaultBindingRecord{ID: "stall"}
		groups := [][]vaultBindingRecord{{stall, stall}, {stall, stall}, {stall, stall}, {stall, stall}, {{ID: "healthy"}}}
		start := time.Now()
		var sampledAt time.Duration
		sampleVaultInstallations(ctx, groups, func(ctx context.Context, row vaultBindingRecord) (bool, error) {
			if row.ID == "stall" {
				visit, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				<-visit.Done()
				return true, visit.Err()
			}
			sampledAt = time.Since(start)
			return false, nil
		})
		if sampledAt != 30*time.Second {
			t.Fatalf("queued installation sampled at %s, want 30s after a slot opens", sampledAt)
		}
	})
}
