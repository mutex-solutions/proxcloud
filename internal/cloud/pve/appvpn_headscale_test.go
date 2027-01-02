package pve

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// policy puts the app's reader into the guest; it prints out. It has to run as Docker Compose needs it: beside
// compose.yaml and with VPN_DIR, neither of which the agent's shell has.
func (f *appSite) policy(out string) {
	f.Guest.Write("/etc/proxcloud-app/env", "FORM_NETWORKS='10.1.0.0/24 10.2.0.0/24'\n")
	f.Guest.Write("/answer", out)
	const path = "/opt/proxcloud-app/current/server/vpn-policy"
	f.Guest.Write("/opt/proxcloud-app/current/server/compose.yaml", "")
	f.Guest.Write(path, "#!/bin/sh\n[ \"$1 $FORM_NETWORKS\" = 'status 10.1.0.0/24 10.2.0.0/24' ] && [ -f compose.yaml ] && "+
		"[ \"$(printenv VPN_DIR)\" = '"+f.Guest.Path("/var/lib/proxcloud-vpn")+"' ] || exit 1\necho MARKER >&2\nexec cat '"+f.Guest.Path("/answer")+"'\n")
	if err := os.Chmod(f.Guest.Path(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
}

func TestAppVPNPolicy(t *testing.T) {
	f, s := newAppSite(t)
	f.policy(`[{"cidr":"10.1.0.0/24","state":"ready"},{"cidr":"10.2.0.0/24","state":"no_rule"}]`)
	got, err := s.AppVPNPolicy(context.Background(), theApp)
	if err != nil || !slices.Equal(got, []VPNRoutePolicy{{"10.1.0.0/24", "ready"}, {"10.2.0.0/24", "no_rule"}}) {
		t.Fatalf("%+v %v", got, err)
	}
	many := make([]string, 65)
	for i := range many {
		many[i] = fmt.Sprintf(`{"cidr":"10.1.%d.0/24","state":"ready"}`, i)
	}
	for name, out := range map[string]string{
		"no answer":         "",
		"not JSON":          "MARKER",
		"an unknown state":  `[{"cidr":"10.1.0.0/24","state":"MARKER"}]`,
		"no network":        `[{"cidr":"MARKER","state":"ready"}]`,
		"host bits":         `[{"cidr":"10.1.0.1/24","state":"ready"}]`,
		"IPv6":              `[{"cidr":"fd00::/8","state":"ready"}]`,
		"a network twice":   `[{"cidr":"10.1.0.0/24","state":"ready"},{"cidr":"10.1.0.0/24","state":"no_rule"}]`,
		"too many networks": "[" + strings.Join(many, ",") + "]",
		"too long":          `[{"cidr":"10.1.0.0/24","state":"ready"}]` + strings.Repeat(" ", 9<<10),
	} {
		f.policy(out)
		if got, err := s.AppVPNPolicy(context.Background(), theApp); err == nil || got != nil || strings.Contains(err.Error(), "MARKER") {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
}
