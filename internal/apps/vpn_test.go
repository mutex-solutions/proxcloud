package apps

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const vpnApp = `schema: 1
name: vpn-tailscale
version: 1.0.0
title: VPN
summary: A router into your networks.
stability: preview
needs: [vpn-networks]
form:
  - {key: networks, type: networks, label: Networks, required: true}
  - {key: prepared, type: boolean, label: Account rule, default: true}
  - {key: note, type: text, label: Label}
roles:
  - name: router
    image: debian-13
    size: {vcpu: 1, memoryMiB: 1024, diskGiB: 10}
    timeoutMinutes: 10
`

func TestVPNManifest(t *testing.T) {
	for _, name := range []string{"vpn-tailscale", "vpn-headscale"} {
		if _, err := parse([]byte(strings.Replace(vpnApp, "vpn-tailscale", name, 1))); err != nil || !VPN(name) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if VPN("vpn-router") || VPN("mail") || VPN("") {
		t.Fatal("only the two VPN apps are one")
	}
	for _, tc := range []struct{ old, next, want string }{
		{"name: vpn-tailscale", "name: vpn-other", "not granted"},
		{"needs: [vpn-networks]", "needs: [mail]", "not granted"},
		{"needs: [vpn-networks]\n", "", "requires the vpn-networks capability"},
		{"type: networks", "type: text", "and a networks field"},
		{"key: networks", "key: targets", "the networks field"},
		{"label: Networks, required: true", "label: Networks", "the networks field"},
		{"label: Networks,", "label: Networks, default: net1,", "the networks field"},
		{"label: Networks,", "label: Networks, for: [router],", "the networks field"},
		{"type: text, label: Label", "type: networks, label: Label, required: true", "the networks field"},
		{"label: Label", `label: Label, default: "${form.networks}"`, "default must be"},
		{"label: Label", "label: Label, showIf: {key: networks, equals: a}", "showIf needs"},
		{"type: boolean, label: Account rule, default: true", "type: text, label: Account rule", "form prepared"},
	} {
		changed := strings.Replace(vpnApp, tc.old, tc.next, 1)
		if _, err := parse([]byte(changed)); changed == vpnApp || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("changing %q to %q: want %q, got %v", tc.old, tc.next, tc.want, err)
		}
	}
	ordinary := strings.NewReplacer("vpn-tailscale", "router", "needs: [vpn-networks]\n", "").Replace(vpnApp)
	if _, err := parse([]byte(ordinary)); err == nil || !strings.Contains(err.Error(), "requires the vpn-networks capability") {
		t.Errorf("an ordinary app with a networks field: %v", err)
	}
}

func TestVPNForm(t *testing.T) {
	m, err := parse([]byte(vpnApp))
	if err != nil {
		t.Fatal(err)
	}
	many := make([]any, 17)
	for i := range many {
		many[i] = fmt.Sprintf("net%d", i)
	}
	for _, v := range []any{nil, "", "net1", []any{}, many, []any{"a", "a"}, []any{"10.0.0.0/24"}, []any{"a b"}, []any{1}, []any{[]any{"a"}}, map[string]any{}} {
		if values, _, p := m.CheckForm(map[string]any{"networks": v}, nil); len(p) != 1 || p[0].Field != "networks" || values["networks"] != nil {
			t.Errorf("%v: %v", v, p)
		}
	}
	want := many[:16]
	values, _, problems := m.CheckForm(map[string]any{"networks": want}, nil)
	if len(problems) != 0 || !reflect.DeepEqual(values["networks"], want) {
		t.Fatalf("16 networks: %v", problems)
	}
	raw, _ := json.Marshal(values)
	var stored map[string]any
	if err := json.Unmarshal(raw, &stored); err != nil || len(m.CheckChange(stored, values)) != 0 || !reflect.DeepEqual(stored, values) {
		t.Fatal("the stored networks differ from the checked ones")
	}
}

func TestVPNEnv(t *testing.T) {
	m, err := parse([]byte(vpnApp))
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]any{"networks": []any{"row1"}, "prepared": true, "note": "x"}
	env := func(reason string, prepared map[string]string) (string, error) {
		return m.Env("router", Facts{Reason: reason, Values: values, Prepared: prepared})
	}
	good := map[string]string{"FORM_NETWORKS": "10.1.0.0/24 10.2.0.0/16", "FORM_PREPARED": "false"}
	out, err := env("install", good)
	if err != nil || strings.Count(out, "FORM_NETWORKS=") != 1 || !strings.Contains(out, "FORM_NETWORKS='10.1.0.0/24 10.2.0.0/16'\n") ||
		strings.Count(out, "FORM_PREPARED=") != 1 || !strings.Contains(out, "FORM_PREPARED='false'\n") || !strings.Contains(out, "FORM_NOTE='x'") || strings.Contains(out, "row1") {
		t.Fatalf("%v\n%s", err, out)
	}
	// No network is left: nothing is forwarded, and the script is told so.
	if out, err := env("settings", map[string]string{"FORM_NETWORKS": "", "FORM_PREPARED": "true"}); err != nil || !strings.Contains(out, "FORM_NETWORKS=''") {
		t.Fatalf("no network: %v", err)
	}
	if out, err := env("certificate", nil); err != nil || strings.Contains(out, "FORM_NETWORKS") || strings.Contains(out, "FORM_PREPARED") {
		t.Fatalf("certificate: %v\n%s", err, out)
	}
	for _, networks := range []string{"10.1.0.1/24", "10.1.0.0", "fd00::/64", "10.1.0.0/24  10.2.0.0/16", "10.1.0.0/24;id", strings.TrimSpace(strings.Repeat("10.1.0.0/24 ", 65))} {
		if _, err := env("install", map[string]string{"FORM_NETWORKS": networks, "FORM_PREPARED": "true"}); err == nil {
			t.Errorf("accepted %q", networks)
		}
	}
	for name, bad := range map[string]map[string]string{
		"no values": nil, "no rule": {"FORM_NETWORKS": ""}, "no networks": {"FORM_PREPARED": "true"},
		"rule": {"FORM_NETWORKS": "", "FORM_PREPARED": "maybe"}, "another key": {"FORM_NETWORKS": "", "FORM_PREPARED": "true", "FORM_NOTE": "y"},
	} {
		if _, err := env("install", bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	m.Form = slices.Delete(m.Form, 1, 2)
	if _, err := env("install", map[string]string{"FORM_NETWORKS": ""}); err != nil {
		t.Errorf("a VPN that does not ask for the rule: %v", err)
	}
	router, err := parse([]byte(fixture(t, "vpn-router")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Env("router", Facts{Prepared: good}); err == nil {
		t.Error("an ordinary app took prepared values")
	}
}
