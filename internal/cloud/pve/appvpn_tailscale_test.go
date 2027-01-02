package pve

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestAppVPNStatusProjection(t *testing.T) {
	const running = `{"state":"Running","selfValid":true`
	const date = "2027-06-01T00:00:00Z"
	for _, tt := range []struct{ raw, state, expiry string }{
		{running + `}`, VPNJoined, "disabled"},
		{running + `,"keyExpiry":"` + date + `"}`, VPNJoined, "enabled"},
		{running + `,"keyExpiry":"not a date"}`, VPNJoined, "unknown"},
		{running + `,"controlError":true}`, VPNUnreachable, "disabled"},
		{`{"state":"Running","selfValid":false}`, VPNUnknown, "unknown"},
		{`{"state":"NeedsLogin","keyExpiry":"` + date + `"}`, VPNNeedsLogin, "unknown"},
		{`{"state":"NeedsMachineAuth"}`, VPNNeedsApproval, "unknown"},
		{`{"state":"Starting","controlError":true}`, VPNUnreachable, "unknown"},
		{`{"state":"Stopped"}`, VPNStopped, "unknown"},
		{`{"state":"Other"}`, VPNUnknown, "unknown"},
		{running + `}{}`, VPNUnknown, "unknown"},
		{running + `}` + strings.Repeat(" ", 8<<10), VPNUnknown, "unknown"},
	} {
		s := parseVPNStatus(tt.raw)
		if s.State != tt.state || s.Expiry.State != tt.expiry || (s.Expiry.At != nil) != (tt.expiry == "enabled") {
			t.Errorf("wants %s/%s, got %+v", tt.state, tt.expiry, s)
		} else if s.Expiry.At != nil && s.Expiry.At.Format("2006-01-02T15:04:05Z") != date {
			t.Error("expiry date changed")
		}
	}
	good := parseVPNStatus(running + `,"account":"example.org","machine":"router-1","nodeId":"nOLD","address":"100.64.0.7","routes":["192.0.2.0/24","2001:db8::/64"]}`)
	if good.Account != "example.org" || good.Machine != "router-1" || good.NodeID != "nOLD" || good.Address != "100.64.0.7" ||
		!slices.Equal(good.AllowedIPs, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}) {
		t.Fatal("valid labels, overlay address or routes lost")
	}
	for _, address := range []string{"100.63.255.255", "100.128.0.0", "::ffff:100.64.0.1", "100.64.0.1?foo"} {
		got := parseVPNStatus(running + fmt.Sprintf(`,"address":%q,"machine":"<CANARY>","account":"https://example.org/CANARY","nodeId":"a/b","AuthURL":"https://login.tailscale.com/a/Canary0123","routes":["192.0.2.1/24"]}`, address))
		raw, _ := json.Marshal(got)
		if got.Address != "" || got.NodeID != "" || got.Account != "" || got.Machine != "" || got.AllowedIPs != nil || strings.Contains(string(raw), "Canary") {
			t.Error("unvalidated guest data escaped projection")
		}
	}
	if got := parseVPNStatus(running + `,"routes":[]}`).AllowedIPs; got == nil || len(got) != 0 {
		t.Fatal("known empty approval list became unknown")
	}
}

func TestAppVPNSignInURL(t *testing.T) {
	for _, code := range []string{"aZ091234", strings.Repeat("x", 64)} {
		if got := vpnSignInURL(vpnLoginPrefix + code + "\n"); got != vpnLoginPrefix+code {
			t.Error("valid link was not rebuilt")
		}
	}
	for _, bad := range []string{
		vpnLoginPrefix + "1234567", vpnLoginPrefix + strings.Repeat("x", 65), vpnLoginPrefix + "nonASCIIé",
		vpnLoginPrefix + "12345678?x=1", vpnLoginPrefix + "12345678#x", vpnLoginPrefix + "12345678\r\n", " " + vpnLoginPrefix + "12345678",
		vpnLoginPrefix + "12345678\n\n", "https://login.tailscale.com:443/a/12345678", "https://login.tailscale.com@else.example/a/12345678",
		"https://login.tailscale.com.example/a/12345678", "https://login.tailscale.com/a%2F12345678", "http://login.tailscale.com/a/12345678",
	} {
		if vpnSignInURL(bad) != "" {
			t.Error("accepted a noncanonical URL")
		}
	}
}

func TestAppVPNCommandsUseRecordedVM(t *testing.T) {
	ctx := t.Context()
	f, s := newAppSite(t)
	f.Guest.Write("/opt/proxcloud-app/current/router/vpn-status", `printf '%s\n' '{"state":"NeedsLogin","AuthURL":"https://login.tailscale.com/a/Canary0123"}'`)
	f.Guest.Write("/opt/proxcloud-app/current/router/sign-in", `test "$1 $2 $3" = '`+appUUID+` open ' || exit 2; printf '%s\n' 'https://login.tailscale.com/a/Canary0123'`)

	wrong := theApp
	wrong.UUID = "another"
	if _, err := s.AppVPNStatus(ctx, wrong); !errors.Is(err, ErrVPNIneligible) || f.calls != 0 {
		t.Fatal("status command did not fence by UUID")
	}
	if _, err := s.AppVPNSignIn(ctx, wrong, appUUID, "open", ""); !errors.Is(err, ErrVPNIneligible) || f.calls != 0 {
		t.Fatal("sign-in command did not fence by UUID")
	}
	if _, err := s.AppVPNSignIn(ctx, theApp, appUUID, "open", "not-used"); !errors.Is(err, ErrVPNIneligible) || f.calls != 0 {
		t.Fatal("invalid argument reached the guest")
	}
	sw, err := s.AppVPNStatus(ctx, theApp)
	if err != nil || sw.State != VPNNeedsLogin {
		t.Fatalf("status: %+v, %v", sw, err)
	}
	if link, err := s.AppVPNSignIn(ctx, theApp, appUUID, "open", ""); err != nil || link != vpnLoginPrefix+"Canary0123" {
		t.Fatal("fixed sign-in command did not return the validated link", err)
	}
	f.Guest.Write("/opt/proxcloud-app/current/router/sign-in", `printf '%s\n' 'https://login.tailscale.com/a/Canary0123' >&2; exit 4`)
	if link, err := s.AppVPNSignIn(ctx, theApp, appUUID, "without-rule", ""); link != "" || !errors.Is(err, ErrVPNNoLink) {
		t.Fatal("a failed command disclosed output or lost its typed outcome", err)
	}
}
