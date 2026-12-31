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
		{"failed releases completed attempt", Row{State: Failed, Attempts: []Attempt{{Settled: true, Size: 4096}}}, 0},
		{"unsettled attempt survives cleared row size", Row{State: Failed, Attempts: []Attempt{{Size: 4096}}}, 4096},
		{"provider file survives cleared row size", Row{State: Failed, Volume: "media:iso/pc-1-1.iso", Attempts: []Attempt{{Storage: "media", Name: "pc-1-1.iso", Size: 4096, Settled: true}}}, 4096},
		{"one copy is not counted twice", Row{State: Checking, Size: 2048, StagingBytes: 4096, Attempts: []Attempt{{Size: 2048}}}, 4096},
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

// A sweep can free the build of a job that is still alive: its next attempt
// claims the disc again, unless the project is deleting it.
func TestBindBuildClaimsAgainAfterASweep(t *testing.T) {
	claim := BuildClaim{ProjectID: "project", ServerID: "server", Name: "second"}
	row := Row{ProjectID: "project", State: Ready}
	if err := row.BindBuild(claim); err != nil || len(row.UsedBy) != 1 || len(row.BuildClaims) != 1 || row.BuildClaims[0] != claim {
		t.Fatalf("%v: %+v", err, row)
	}
	row = Row{ProjectID: "project", State: Deleting}
	if err := row.BindBuild(claim); err != ErrState || row.HasClaims() || len(row.BuildClaims) != 0 {
		t.Fatalf("%v: %+v", err, row)
	}
}

func TestAttachIntentClaimsOnceAndRetainsUncertainWrites(t *testing.T) {
	row := Row{ProjectID: "project", State: Ready, UsedBy: []string{"other"}}
	if err := row.AttachIntent("server", "first", true); err != nil {
		t.Fatal(err)
	}
	if row.AttachIntent("server", "second", true) == nil || row.AttachIntent("server", "second", false) == nil ||
		row.PendingAttach["server"] != "first" || len(row.UsedBy) != 2 || row.BeginDelete() != ErrInUse {
		t.Fatal("an unconfirmed attach must retain its original intent and both claims")
	}
	if row.AttachIntent("server", "first", false) != nil || len(row.PendingAttach) != 0 || len(row.UsedBy) != 2 {
		t.Fatal("acknowledgement should clear only the matching intent")
	}
}
