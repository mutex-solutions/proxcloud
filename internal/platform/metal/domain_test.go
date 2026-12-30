package metal

import (
	"errors"
	"slices"
	"testing"
)

func TestCanonicalIdentity(t *testing.T) {
	in := Identity{Site: "site", Serial: "serial", SystemID: "system", DataMAC: "02-AA-BB-CC-00-01", DiskSerials: []string{"disk2", "disk1"}, Switch: "sw", SwitchPort: "p1", WireVLAN: 2001, ProxmoxNode: "node"}
	i, err := in.canonical()
	if err != nil || i.DataMAC != "02:aa:bb:cc:00:01" || !slices.Equal(i.DiskSerials, []string{"disk1", "disk2"}) || in.DiskSerials[0] != "disk2" {
		t.Fatalf("canonical identity = %+v, %v", i, err)
	}
	for _, change := range []func(*Identity){
		func(i *Identity) { i.DataMAC = "01:00:00:00:00:01" },
		func(i *Identity) { i.DataMAC = "00:00:00:00:00:00" },
		func(i *Identity) { i.WireVLAN = 4095 },
		func(i *Identity) { i.Switch = "https://bad.invalid" },
		func(i *Identity) { i.DiskSerials = []string{"disk", "disk"} },
	} {
		bad := in
		change(&bad)
		if _, err := bad.canonical(); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted bad identity %+v", bad)
		}
	}
}

func TestOfflineEvidenceAndTransitionMatrix(t *testing.T) {
	i := Identity{DiskSerials: []string{"disk1", "disk2"}}
	o := Observation{Identity: i, PoweredOff: true, ForwardingClosed: true, PreviousPathGone: true}
	full := o
	full.SanitizationRefs = map[string]string{"disk1": "report-1", "disk2": "report-2"}
	for _, tt := range []struct {
		from State
		act  Action
		obs  *Observation
		want State
	}{
		{Reserved, VerifyHandover, &o, HandoverVerified},
		{Reserved, VerifyHandover, nil, ""},
		{Reserved, VerifyHandover, &Observation{Identity: i, PoweredOff: true, ForwardingClosed: true}, ""},
		{Reserved, VerifyHandover, &Observation{PoweredOff: true, ForwardingClosed: true, PreviousPathGone: true}, ""},
		{Reserved, BeginReturn, nil, Returning},
		{HandoverVerified, BeginReturn, nil, Returning},
		{HandoverVerified, Quarantine, nil, Quarantined},
		{Returning, Quarantine, nil, Quarantined},
		{Quarantined, BeginReturn, nil, Returning},
		{Quarantined, VerifyHandover, &o, ""},
		{Quarantined, Retire, &full, ""},
		{Returning, Retire, &o, ""},
		{Returning, Retire, &full, Retired},
		{Retired, BeginReturn, nil, ""},
		{Retired, VerifyHandover, &o, ""},
	} {
		got, err := decide(tt.from, Transition{Action: tt.act, Observation: tt.obs}, i)
		if got != tt.want || tt.want == "" && !errors.Is(err, ErrConflict) || tt.want != "" && err != nil {
			t.Errorf("%s + %s = %q %v, want %q", tt.from, tt.act, got, err, tt.want)
		}
	}
}
