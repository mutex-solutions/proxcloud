package externalservice

import "testing"

func TestMediaProfileOperatorOptIn(t *testing.T) {
	m := map[string]any{}
	es := &ExternalService{Config: map[string]any{"media": m}}
	if p := es.PVEMediaSettings().Profiles; !p.BIOS || p.UEFI || p.Windows {
		t.Fatal(p)
	}
	m["profiles"] = []any{"windows11", "uefi"}
	if p := es.PVEMediaSettings().Profiles; p.BIOS || !p.UEFI || p.Windows {
		t.Fatal(p)
	}
	m["windows11"] = true
	if p := es.PVEMediaSettings().Profiles; !p.Windows {
		t.Fatal(p)
	}
	m["profiles"] = []string{"bios"}
	if p := es.PVEMediaSettings().Profiles; p.Windows || !p.BIOS {
		t.Fatal(p)
	}
}
