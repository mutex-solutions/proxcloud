//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
)

// The validator's table. A rule takes the protocols and the ICMP types the lab wrote into a group and read back as
// rendered rules (PVE 9.2, 2026-11-30), by name or by number, and Proxmox is sent one spelling of each: the name.
// Proxmox takes an ICMP type by name only, so the numbers are mapped, and a type or code without a name of its own
// is refused: the nearest name would admit more than was asked. Nothing that is refused reaches Proxmox.
func TestSecurityGroupRuleProtocolsAndICMPTypes(t *testing.T) {
	g := newSGRig(t)
	for _, tt := range []struct{ data, proto, icmpType, dport string }{
		{`{"protocol":"icmp","icmpType":8}`, "icmp", "echo-request", ""},
		{`{"protocol":"ICMP","icmpType":0}`, "icmp", "echo-reply", ""},
		{`{"protocol":"1","icmpType":3}`, "icmp", "destination-unreachable", ""},
		{`{"protocol":"icmp","icmpType":3,"icmpCode":4}`, "icmp", "fragmentation-needed", ""},
		{`{"protocol":"icmp","icmpType":11}`, "icmp", "time-exceeded", ""},
		{`{"protocol":"icmp","icmpType":13}`, "icmp", "timestamp-request", ""},
		{`{"protocol":"icmp"}`, "icmp", "", ""},
		{`{"protocol":"gre"}`, "gre", "", ""},
		{`{"protocol":"47"}`, "gre", "", ""},
		{`{"protocol":"50"}`, "esp", "", ""},
		{`{"protocol":"51"}`, "ah", "", ""},
		{`{"protocol":"ipencap"}`, "ipencap", "", ""},
		{`{"protocol":"4"}`, "ipencap", "", ""},
		{`{"protocol":"ospf"}`, "ospf", "", ""},
		{`{"protocol":"89"}`, "ospf", "", ""},
		{`{"protocol":"udplite"}`, "udplite", "", ""},
		{`{"protocol":"136"}`, "udplite", "", ""},
		{`{"protocol":"132","portRangeMin":5000}`, "sctp", "", "5000"},
		{`{"protocol":"6","portRangeMin":22}`, "tcp", "", "22"},
		{`{"protocol":"17","portRangeMin":53}`, "udp", "", "53"},
	} {
		n := len(g.fake.added)
		if code, body := g.act("ADD_RULE", tt.data); code != http.StatusOK || len(g.fake.added) != n+1 {
			t.Errorf("%s: %d %s, %d rules written, want 200 and one", tt.data, code, body, len(g.fake.added)-n)
			continue
		}
		sent := g.fake.added[n]
		if sent.Get("proto") != tt.proto || sent.Get("icmp-type") != tt.icmpType || sent.Get("dport") != tt.dport {
			t.Errorf("%s: Proxmox was sent proto=%q icmp-type=%q dport=%q, want %q %q %q", tt.data,
				sent.Get("proto"), sent.Get("icmp-type"), sent.Get("dport"), tt.proto, tt.icmpType, tt.dport)
		}
	}

	written := len(g.fake.added)
	const noType, noProto = "That ICMP type cannot be written", "protocol must be one of tcp, udp, sctp, icmp, gre, esp, ah, ipencap, ospf, udplite"
	for _, tt := range []struct{ data, want string }{
		{`{"protocol":"tcp","icmpType":8}`, "icmpType and icmpCode need protocol icmp"},
		{`{"icmpType":8}`, "icmpType and icmpCode need protocol icmp"},
		{`{"protocol":"gre","icmpCode":0}`, "icmpType and icmpCode need protocol icmp"},
		{`{"protocol":"icmp","icmpCode":4}`, "icmpCode needs icmpType"},
		{`{"protocol":"icmp","icmpType":8,"icmpCode":0}`, noType},  // echo-request stands for every code: 8/0 has no name
		{`{"protocol":"icmp","icmpType":3,"icmpCode":1}`, noType},  // not written as destination-unreachable
		{`{"protocol":"icmp","icmpType":3,"icmpCode":40}`, noType}, // nor as fragmentation-needed
		{`{"protocol":"icmp","icmpType":5}`, noType},               // a name Proxmox has and the lab did not render
		{`{"protocol":"icmp","icmpType":255}`, noType},
		{`{"protocol":"icmp","icmpType":"8"}`, "icmpType must be a whole number from 0 to 255"},
		{`{"protocol":"icmp","icmpType":"echo-request"}`, "icmpType must be a whole number from 0 to 255"},
		{`{"protocol":"icmp","icmpType":256}`, "icmpType must be a whole number from 0 to 255"},
		{`{"protocol":"icmp","icmpType":-1}`, "icmpType must be a whole number from 0 to 255"},
		{`{"protocol":"icmp","icmpType":8.5}`, "icmpType must be a whole number from 0 to 255"},
		{`{"protocol":"icmp","icmpType":3,"icmpCode":256}`, "icmpCode must be a whole number from 0 to 255"},
		{`{"protocol":"icmp","icmpType":3,"icmpCode":"4"}`, "icmpCode must be a whole number from 0 to 255"},
		{`{"protocol":"icmp","icmpType":8,"portRangeMin":22}`, "A port range needs protocol tcp, udp or sctp"},
		{`{"protocol":"47","portRangeMin":80}`, "A port range needs protocol tcp, udp or sctp"},
		{`{"protocol":"vrrp"}`, "protocol vrrp (112) is not available"},
		{`{"protocol":"112"}`, "protocol vrrp (112) is not available"},
		{`{"protocol":"icmpv6","icmpType":8}`, "protocol icmpv6 (58) is not available"},
		{`{"protocol":"ipv6-icmp"}`, "protocol icmpv6 (58) is not available"},
		{`{"protocol":"58"}`, "protocol icmpv6 (58) is not available"},
		{`{"protocol":"ipip"}`, "protocol ipip is not taken"},
		{`{"protocol":"94"}`, noProto}, // what Proxmox means by ipip: not rendered by number in the lab
		{`{"protocol":"2"}`, noProto},
		{`{"protocol":"0"}`, noProto},
		{`{"protocol":"255"}`, noProto},
		{`{"protocol":"300"}`, noProto},
		{`{"protocol":"06"}`, noProto},
		{`{"protocol":"+6"}`, noProto},
		{`{"protocol":"6,17"}`, noProto},
		{`{"protocol":"!tcp"}`, noProto},
		{`{"protocol":"bogus"}`, noProto},
	} {
		if code, body := g.act("ADD_RULE", tt.data); code != http.StatusBadRequest || !strings.Contains(body, tt.want) {
			t.Errorf("%s: %d %s, want 400 with %q", tt.data, code, body, tt.want)
		}
	}
	if len(g.fake.added) != written {
		t.Fatalf("refused rules reached Proxmox: %v", g.fake.added[written:])
	}
}

type sgICMPRule struct {
	ID       string `json:"id"`
	Protocol string `json:"protocol"`
	Remote   string `json:"remote_ip_prefix"`
	Type     *int   `json:"icmp_type"`
	Code     *int   `json:"icmp_code"`
	TypeName string `json:"icmp_type_name"`
}

func (g *sgRig) listICMP() []sgICMPRule {
	g.t.Helper()
	code, body := g.act("LIST_RULES", `{}`)
	var env struct {
		Data struct {
			Result []sgICMPRule `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); code != http.StatusOK || err != nil {
		g.t.Fatalf("LIST_RULES: %d %s %v", code, body, err)
	}
	return env.Data.Result
}

// A rule with an ICMP type is listed with the numbers it was added by and can be edited, the type and everything
// else. Before, an ICMP type marked a rule as made in Proxmox, and an edit of a rule this API wrote would have been
// refused. The id of the rule fingerprints the type: an id from an older list does not delete the rule that sits at
// that position with another type.
func TestSecurityGroupICMPRuleIsListedAndEdited(t *testing.T) {
	g := newSGRig(t)
	if code, body := g.act("ADD_RULE", `{"protocol":"icmp","icmpType":8,"remoteIpPrefix":"203.0.113.0/24","description":"ping"}`); code != http.StatusOK {
		t.Fatalf("add: %d %s", code, body)
	}
	if code, body := g.act("ADD_RULE", `{"protocol":"icmp","icmpType":3,"icmpCode":4}`); code != http.StatusOK {
		t.Fatalf("add: %d %s", code, body)
	}
	rules := g.listICMP()
	if len(rules) != 2 || rules[0].Type == nil || *rules[0].Type != 3 || rules[0].Code == nil || *rules[0].Code != 4 || rules[0].TypeName != "fragmentation-needed" ||
		rules[1].Type == nil || *rules[1].Type != 8 || rules[1].Code != nil || rules[1].TypeName != "echo-request" || rules[1].Remote != "203.0.113.0/24" {
		t.Fatalf("listed %s, want 3/4 fragmentation-needed and 8 echo-request without a code", mustJSON(rules))
	}
	ping := rules[1]

	// The edit: echo request becomes echo reply, from another network.
	if code, body := g.act("UPDATE_RULE", `{"ruleId":"`+ping.ID+`","protocol":"icmp","icmpType":0,"remoteIpPrefix":"198.51.100.0/24","description":"ping"}`); code != http.StatusOK {
		t.Fatalf("edit of a rule with an ICMP type: %d %s", code, body)
	}
	if n := len(g.fake.added); n != 3 || g.fake.added[2].Get("icmp-type") != "echo-reply" || len(g.fake.deleted) != 1 || g.fake.deleted[0] != "2 icmp/" {
		t.Fatalf("the edit wrote %v and deleted %v, want echo-reply added and the rule at position 2 deleted", g.fake.added, g.fake.deleted)
	}
	rules = g.listICMP()
	if len(rules) != 2 || rules[0].Type == nil || *rules[0].Type != 0 || rules[0].Remote != "198.51.100.0/24" || *rules[1].Type != 3 {
		t.Fatalf("after the edit: %s", mustJSON(rules))
	}
	// An edit that names the same type again changes nothing and writes nothing.
	if code, body := g.act("UPDATE_RULE", `{"ruleId":"`+rules[0].ID+`","protocol":"icmp","icmpType":0,"remoteIpPrefix":"198.51.100.0/24","description":"ping"}`); code != http.StatusOK || len(g.fake.added) != 3 {
		t.Fatalf("unchanged edit: %d %s, %d rules written in all", code, body, len(g.fake.added))
	}
	// An edit that names a type the API cannot write is refused as an add is, and nothing is written.
	if code, body := g.act("UPDATE_RULE", `{"ruleId":"`+rules[0].ID+`","protocol":"icmp","icmpType":8,"icmpCode":0}`); code != http.StatusBadRequest || len(g.fake.added) != 3 {
		t.Fatalf("edit to 8/0: %d %s, %d rules written in all", code, body, len(g.fake.added))
	}

	// The rule at position 0 changes its type behind the portal's back (an operator in Proxmox): the id read before
	// names the echo-reply rule, and must not delete the echo-request rule that sits there now.
	stale := rules[0].ID
	g.fake.mu.Lock()
	g.fake.rules[0] = url.Values{"type": {"in"}, "action": {"ACCEPT"}, "proto": {"icmp"}, "source": {"198.51.100.0/24"}, "comment": {"ping"}, "icmp-type": {"echo-request"}}
	g.fake.mu.Unlock()
	if code, body := g.act("DELETE_RULE", `{"ruleId":"`+stale+`"}`); code != http.StatusConflict || len(g.fake.deleted) != 1 {
		t.Fatalf("delete by the id of the rule that was there: %d %s, deletes %v; want 409 and nothing deleted", code, body, g.fake.deleted)
	}
	if code, body := g.act("UPDATE_RULE", `{"ruleId":"`+stale+`","protocol":"icmp"}`); code != http.StatusConflict || len(g.fake.added) != 3 {
		t.Fatalf("edit by the id of the rule that was there: %d %s; want 409 and nothing written", code, body)
	}
}

// A group's description is kept on the portal's row and never sent to Proxmox, whose one comment per group holds
// the ownership alias. A read from Proxmox has no description, so every path that replaces a row with a fresh read
// carries the row's over: the sync that ends a rule action, and the periodic sync. The text is held to one line of
// 255 characters, as the texts that do reach Proxmox are.
func TestSecurityGroupDescriptionSurvivesASync(t *testing.T) {
	l := newLimitRig(t)
	ctx := context.Background()
	repo := cloud.NewRepo(l.db)

	creates0, _ := l.fw.writes()
	for _, tt := range []struct {
		name string
		desc any
		want string
	}{
		{"line break", "a\nb", "description must be one line of at most 255 characters"},
		{"control character", "a\x1bb", "description must be one line of at most 255 characters"},
		{"over-long", strings.Repeat("d", 256), "description must be one line of at most 255 characters"},
		{"not text", 7, "description must be a string"},
	} {
		code, body := l.createGroupWith(map[string]any{"name": "refused", "description": tt.desc})
		wantRefusal(t, "group description, "+tt.name, code, body, http.StatusBadRequest, tt.want)
	}
	if creates, _ := l.fw.writes(); creates != creates0 {
		t.Fatalf("a refused description reached Proxmox: %d group creates", creates-creates0)
	}

	code, body := l.createGroupWith(map[string]any{"name": "front", "description": "  the front door  "})
	var made struct {
		Data cloud.CloudResource `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &made); code != http.StatusOK || err != nil || made.Data.ExternalID == "" {
		t.Fatalf("create: %d %s %v", code, body, err)
	}
	id := made.Data.ExternalID
	row := func() (description string, rules int) {
		t.Helper()
		r, err := repo.FindByServiceIDAndExternalID(ctx, "pve", id)
		if err != nil || r == nil {
			t.Fatalf("the group's row: %v %v", r, err)
		}
		sg, _ := r.Data["securityGroup"].(map[string]any)
		rs, _ := sg["security_group_rules"].([]any)
		return fmt.Sprint(sg["description"]), len(rs)
	}
	if d, _ := row(); d != "the front door" {
		t.Fatalf("the row's description after the create is %q", d)
	}
	l.fw.mu.Lock()
	comment := l.fw.comment[id]
	l.fw.mu.Unlock()
	if comment != "st:p1:front" {
		t.Fatalf("Proxmox's comment of the group is %q, want the ownership alias alone", comment)
	}

	// The sync that ends a rule action rewrites the row from Proxmox: the new rule is there, and so is the text.
	own := *l.sgRig
	own.rowID = made.Data.ID
	if code, body := own.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":443}`); code != http.StatusOK {
		t.Fatalf("add: %d %s", code, body)
	}
	if d, n := row(); d != "the front door" || n != 1 {
		t.Fatalf("after the action's sync the row has description %q and %d rules, want the description and 1 rule", d, n)
	}

	// The periodic sync, with a rule added in Proxmox in between so that the pass does rewrite the row.
	l.fw.mu.Lock()
	l.fw.rules[id] = append(l.fw.rules[id], "made in Proxmox")
	l.fw.mu.Unlock()
	if _, err := providers.Reconcile(ctx, l.ps.SecurityGroupSyncProvider("r1", "p1"), repo, "pve", time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if d, n := row(); d != "the front door" || n != 2 {
		t.Fatalf("after the periodic sync the row has description %q and %d rules, want the description and 2 rules", d, n)
	}

	// A group made without a description has none, and a sync invents none.
	if code, body := l.createGroup("plain"); code != http.StatusOK || !strings.Contains(body, `"description":""`) {
		t.Fatalf("create without a description: %d %s", code, body)
	}
}
