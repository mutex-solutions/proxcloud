package pve

import (
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbguesttest"
)

func TestVRRPDrainLiveMembers(t *testing.T) {
	for _, shell := range lbguesttest.Shells() {
		t.Run(shell, func(t *testing.T) {
			ps, g, agent := scriptGuest(t, shell)
			holder(g)
			g.Write(haproxyConfig, scriptHAProxy+"backend p-web\n  server n10.77.0.11p5000 10.77.0.11:5000 check\n")
			const header = "1\n# be_id be_name srv_id srv_name srv_addr srv_op_state srv_port srvrecord\n"
			const current = header + "5 p-web 1 n10.77.0.11p5000 10.77.0.11 2 5000 -\n"
			read := func(want bool) {
				t.Helper()
				before := agent.Execs()
				st, err := ps.ReadVRRPDrainState(t.Context(), "n1", 100, "203.0.113.10")
				if err != nil || !st.Serving || !st.HoldsVIP || st.DrainCurrent != want || agent.Execs() != before+1 {
					t.Fatalf("drain current want %v, got %+v, err %v, commands %d", want, st, err, agent.Execs()-before)
				}
			}
			for _, bad := range []string{"", header, strings.Replace(current, " 5000 ", " 5001 ", 1), strings.Replace(current, " 10.77.0.11 ", " 10.77.0.10 ", 1)} {
				g.Stub("servers", bad)
				read(false)
			}
			g.Stub("servers", current)
			read(true)
			const vs = "UDP  CB00710A:0035 wrr\n"
			g.Write("/proc/net/ip_vs", vs) // a leftover table after the last UDP listener went
			read(false)
			udp(g, "203.0.113.10 53")
			read(true)
			g.Write("/proc/net/ip_vs", vs)
			read(false)
			g.Write("/proc/net/ip_vs", vs+"  -> 0A4D000B:1388 Masq 0 0 0\n")
			read(false)
			udp(g, "203.0.113.10 53")
			read(true)
		})
	}
}
