package project

import (
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func TestTailscaleRouteApproval(t *testing.T) {
	a := &appRow{VPN: &vpnRow{AppliedCIDRs: []string{"192.0.2.0/25", "198.51.100.0/24"}}}
	v := pve.VPNStatus{State: pve.VPNJoined, NodeID: "nOLD", Address: "100.64.0.7",
		AllowedIPs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24")}}
	out := projectTailscaleStatus(a, v, false)
	if len(out.Routes) != 2 || out.Routes[0].State != "pending" || out.Routes[1].State != "approved" ||
		out.NodeID != "" || out.CanSignIn || out.MachinesURL != tailscaleMachines+"/100.64.0.7" {
		t.Fatalf("reader status: %+v", out)
	}
	v.Address, v.AllowedIPs = "", nil
	out = projectTailscaleStatus(a, v, true)
	if out.Routes[0].State != "unknown" || out.Routes[1].State != "unknown" || out.NodeID != "nOLD" || !out.CanSignIn || out.MachinesURL != tailscaleMachines {
		t.Fatalf("manager status: %+v", out)
	}
}

func TestTailscaleSignInTransport(t *testing.T) {
	r := httptest.NewRequest("POST", "https://example.org/", nil)
	if !vpnRequestHTTPS(r) {
		t.Fatal("direct TLS refused")
	}
	r.TLS = nil
	r.Header.Set("X-Forwarded-Proto", "https")
	if vpnRequestHTTPS(r) {
		t.Fatal("public peer spoofed the forwarded scheme")
	}
	r.RemoteAddr = "127.0.0.1:1"
	if !vpnRequestHTTPS(r) {
		t.Fatal("TLS at the ingress refused")
	}
	r.Header.Add("X-Forwarded-Proto", "http")
	if vpnRequestHTTPS(r) {
		t.Fatal("accepted ambiguous forwarded scheme")
	}
}
