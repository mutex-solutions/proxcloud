package media

import "testing"

func TestMediaQuotaRetainsUnsettledAndStagedHolds(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  Row
		want int64
	}{
		{"uploading reserves declared size", Row{State: Fetching, Size: 4096, StagingBytes: 4096}, 4096},
		{"uploading with only a staging hold", Row{State: Fetching, StagingBytes: 4096}, 4096},
		{"checking ambiguous copy retains quota", Row{State: Checking, Size: 4096, Attempts: []Attempt{{}}}, 4096},
		{"checking keeps larger staging reservation", Row{State: Checking, Size: 1024, StagingBytes: 4096}, 4096},
		{"ready counts volume", Row{State: Ready, Size: 4096, Volume: "media:iso/pc-1-1.iso"}, 4096},
		{"deleting keeps quota until removed", Row{State: Deleting, Size: 4096, Volume: "media:iso/pc-1-1.iso"}, 4096},
		{"failed releases completed attempt", Row{State: Failed, Attempts: []Attempt{{Settled: true}}}, 0},
		{"failed with leftover staging keeps bytes", Row{State: Failed, StagingBytes: 2048}, 2048},
		{"failed with unsettled attempt retains quota", Row{State: Failed, Size: 4096, Attempts: []Attempt{{}}}, 4096},
		{"failed with provider volume retains quota", Row{State: Failed, Size: 4096, Volume: "media:iso/pc-1-1.iso"}, 4096},
		{"negative staging is ignored", Row{State: Failed, StagingBytes: -1}, 0},
	} {
		if got := tc.row.QuotaBytes(); got != tc.want {
			t.Errorf("%s: QuotaBytes() = %d, want %d", tc.name, got, tc.want)
		}
	}
}
