//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// rgPVE fakes what a rule by group touches in Proxmox: the cluster's groups with their rules, the cluster's IP sets
// with their entries, and the servers of project p1 with their rule lists. It records every write, and can refuse
// the delete of a set's entry. It has no route for the cluster's own rule list: a tenant action that touched it
// would fail its test (rule A6).
type rgPVE struct {
	mu        sync.Mutex
	groups    map[string]string             // group id -> comment
	rules     map[string][]pve.FirewallRule // group id -> rules, position = index
	sets      map[string]string             // set name -> comment
	entries   map[string][]string           // set name -> addresses
	vms       map[int][]string              // vmid -> the groups its rule list references
	writes    []string
	failLeave bool // an entry cannot be taken out of a set
}

func (f *rgPVE) members(set string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.entries[set])
	slices.Sort(out)
	return out
}

func (f *rgPVE) written() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.writes)
}

func (f *rgPVE) service(t *testing.T) *pve.Service {
	t.Helper()
	write := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = r.ParseForm()
		p := strings.TrimPrefix(r.URL.Path, "/api2/json")
		seg := strings.Split(strings.Trim(p, "/"), "/")
		get := r.Method == http.MethodGet
		if !get {
			f.writes = append(f.writes, r.Method+" "+p)
		}
		switch {
		case p == "/cluster/resources" && get:
			out := []any{}
			for id := range f.vms {
				out = append(out, map[string]any{"type": "qemu", "vmid": id, "node": "pve1", "name": "vm" + strconv.Itoa(id), "pool": "pc-p1", "status": "running"})
			}
			write(w, out)
		case p == "/cluster/firewall/groups" && get:
			out := []any{}
			for id, c := range f.groups {
				out = append(out, map[string]any{"group": id, "comment": c})
			}
			write(w, out)
		case len(seg) == 4 && strings.HasPrefix(p, "/cluster/firewall/groups/") && get:
			out := []pve.FirewallRule{}
			for i, rule := range f.rules[seg[3]] {
				rule.Pos, rule.Digest = i, strconv.Itoa(len(f.rules[seg[3]]))
				out = append(out, rule)
			}
			write(w, out)
		case len(seg) == 4 && strings.HasPrefix(p, "/cluster/firewall/groups/") && r.Method == http.MethodPost:
			f.rules[seg[3]] = append([]pve.FirewallRule{{Type: r.Form.Get("type"), Action: r.Form.Get("action"), Proto: r.Form.Get("proto"),
				Source: r.Form.Get("source"), Dest: r.Form.Get("dest"), DPort: r.Form.Get("dport"), Comment: r.Form.Get("comment"), Enable: 1}}, f.rules[seg[3]]...)
			write(w, nil)
		case len(seg) == 5 && strings.HasPrefix(p, "/cluster/firewall/groups/") && r.Method == http.MethodDelete:
			pos, _ := strconv.Atoi(seg[4])
			f.rules[seg[3]] = slices.Delete(f.rules[seg[3]], pos, pos+1)
			write(w, nil)
		case p == "/cluster/firewall/ipset" && get:
			out := []any{}
			for name, c := range f.sets {
				out = append(out, map[string]any{"name": name, "comment": c})
			}
			write(w, out)
		case p == "/cluster/firewall/ipset":
			f.sets[r.Form.Get("name")] = r.Form.Get("comment")
			write(w, nil)
		case len(seg) == 4 && strings.HasPrefix(p, "/cluster/firewall/ipset/") && get:
			out := []any{}
			for _, e := range f.entries[seg[3]] {
				out = append(out, map[string]any{"cidr": e})
			}
			write(w, out)
		case len(seg) == 4 && strings.HasPrefix(p, "/cluster/firewall/ipset/") && r.Method == http.MethodPost:
			f.entries[seg[3]] = append(f.entries[seg[3]], r.Form.Get("cidr"))
			write(w, nil)
		case len(seg) == 5 && strings.HasPrefix(p, "/cluster/firewall/ipset/") && r.Method == http.MethodDelete:
			if f.failLeave {
				http.Error(w, `{"data":null}`, http.StatusInternalServerError)
				return
			}
			f.entries[seg[3]] = slices.DeleteFunc(f.entries[seg[3]], func(e string) bool { return e == seg[4] })
			write(w, nil)
		case len(seg) == 6 && seg[5] == "rules" && get: // /nodes/pve1/qemu/{vmid}/firewall/rules
			id, _ := strconv.Atoi(seg[3])
			out := []any{}
			for i, g := range f.vms[id] {
				out = append(out, map[string]any{"pos": i, "type": "group", "action": g, "enable": 1})
			}
			write(w, out)
		case len(seg) == 5 && seg[4] == "config" && get: // an attach reads the tags here: a gateway takes a group on its public card only
			write(w, map[string]any{"name": "vm" + seg[3]})
		case p == "/nodes/pve1/tasks" && get: // no clone runs
			write(w, []any{})
		case len(seg) == 6 && seg[4] == "status" && get:
			write(w, map[string]any{"status": "running", "name": "vm" + seg[3]})
		default:
			t.Errorf("unexpected PVE call %s %s", r.Method, p)
			http.Error(w, "unexpected", http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "pve", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

// rgRig is the group rig over rgPVE with real allocation rows: project p1 has the groups web (gaaa, the rig's row),
// db (gbbb) and the group of cluster c1 (gk8s); project p2 has gccc. Server 101 is in web and server 102 in db, both
// on a network where the platform assigned their address (a net0 row), and 101 also has a public address.
type rgRig struct {
	*sgRig
	pve    *rgPVE
	ips    *project.PublicIPRepo
	db     *pgdoc.DB
	dbRow  string // the row of group db
	p2Row  string // the row of project p2's group
	server string // the row of server 102
}

func newRGRig(t *testing.T) *rgRig {
	t.Helper()
	fake := &rgPVE{
		groups:  map[string]string{"gaaa": "st:p1:web", "gbbb": "st:p1:db", "gk8s": "st:p1:k8s-c1", "gccc": "st:p2:web"},
		rules:   map[string][]pve.FirewallRule{},
		sets:    map[string]string{},
		entries: map[string][]string{},
		vms:     map[int][]string{101: {"gaaa"}, 102: {"gbbb"}},
	}
	ps := fake.service(t)
	g, db := newSGRigOn(t, ps)
	ips := project.NewPublicIPRepo(db)
	g.handler.SetPublicIPs(ips)
	ps.MemberAddrs = project.MemberAddrs(ips, "pve")
	rig := &rgRig{sgRig: g, pve: fake, ips: ips, db: db}
	for _, row := range []pgdoc.M{
		{"_id": "pve/v1/10.0.0.11", "serviceId": "pve", "networkId": "v1", "ip": "10.0.0.11", "prefix": 24, "projectId": "p1", "serverId": "101", "nic": "net0"},
		{"_id": "pve/v1/10.0.0.12", "serviceId": "pve", "networkId": "v1", "ip": "10.0.0.12", "prefix": 24, "projectId": "p1", "serverId": "102", "nic": "net0"},
		// The same table holds public addresses: 101's is not one a set may hold.
		{"_id": "pve/pub/203.0.113.5", "serviceId": "pve", "networkId": "pub", "ip": "203.0.113.5", "prefix": 24, "projectId": "p1", "serverId": "101", "nic": "net1"},
	} {
		mustInsert(t, db, "pvePublicIp", row)
	}
	repo := cloud.NewRepo(db)
	insert := func(ext, projectID, typ, key string) string {
		row, err := repo.Insert(context.Background(), &cloud.CloudResource{ExternalID: ext, ServiceID: "pve", ProjectID: projectID,
			Region: "r1", Type: typ, Data: map[string]any{key: map[string]any{"id": ext, "name": ext}}})
		if err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	rig.dbRow = insert("gbbb", "p1", cloud.TypeSecurityGroup, "securityGroup")
	rig.p2Row = insert("gccc", "p2", cloud.TypeSecurityGroup, "securityGroup")
	rig.server = insert("102", "p1", cloud.TypeServer, "server")
	return rig
}

// on posts one action to another row of project p1 than the rig's own.
func (g *rgRig) on(rowID, action, data string) (int, string) {
	g.t.Helper()
	own := g.rowID
	g.rowID = rowID
	defer func() { g.rowID = own }()
	return g.act(action, data)
}

// Rule A1: a rule's remote can be the members of a group. remoteGroupId is the group's id or the id of its row, it
// resolves to a group of the SAME project, and the set's name is derived, never text of the request. Another
// project's group answers 404 by either id, and nothing is written for it. A remoteIpPrefix that looks like a set's
// name is a 400. Rule A3: the set holds the private address the platform assigned to each member, and a member's
// public address is not in it. The rule list gives the group back, not the set.
func TestSecurityGroupRuleByGroup(t *testing.T) {
	g := newRGRig(t)
	// "tcp 5432 on the servers of db, from the servers of web": the rig's row is web, so this goes to db's.
	code, body := g.on(g.dbRow, "ADD_RULE", `{"protocol":"tcp","portRangeMin":5432,"remoteGroupId":"`+g.rowID+`","description":"app"}`)
	if code != http.StatusOK {
		t.Fatalf("ADD_RULE by the row id of web: %d %s", code, body)
	}
	if got := g.pve.sets["gaaa-m"]; got != "st:p1:members:web" {
		t.Errorf("the set of web has the comment %q, want st:p1:members:web", got)
	}
	if got := g.pve.members("gaaa-m"); !slices.Equal(got, []string{"10.0.0.11"}) {
		t.Errorf("members of web = %v, want the private address of server 101 alone (it also has a public one)", got)
	}
	if rules := g.pve.rules["gbbb"]; len(rules) != 1 || rules[0].Source != "+dc/gaaa-m" || rules[0].Type != "in" {
		t.Fatalf("rules of db in Proxmox = %+v, want one inbound rule from +dc/gaaa-m", rules)
	}
	// Outbound, and by the group's own id.
	if code, body := g.act("ADD_RULE", `{"direction":"egress","protocol":"tcp","portRangeMin":5432,"remoteGroupId":"gbbb"}`); code != http.StatusOK {
		t.Fatalf("ADD_RULE by the group id of db: %d %s", code, body)
	}
	if rules := g.pve.rules["gaaa"]; len(rules) != 1 || rules[0].Dest != "+dc/gbbb-m" || rules[0].Source != "" {
		t.Fatalf("rules of web in Proxmox = %+v, want one outbound rule to +dc/gbbb-m", rules)
	}
	if got := g.pve.members("gbbb-m"); !slices.Equal(got, []string{"10.0.0.12"}) {
		t.Errorf("members of db = %v", got)
	}

	// The list: the group, not the set. And the id listed is taken back by an edit.
	code, body = g.act("LIST_RULES", `{}`)
	var listed struct {
		Data struct {
			Result []struct {
				ID          string `json:"id"`
				Remote      string `json:"remote_ip_prefix"`
				RemoteGroup string `json:"remote_group_id"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &listed); code != http.StatusOK || err != nil || len(listed.Data.Result) != 1 {
		t.Fatalf("LIST_RULES: %d %s %v", code, body, err)
	}
	if r := listed.Data.Result[0]; r.RemoteGroup != "gbbb" || r.Remote != "" || strings.Contains(body, "gbbb-m") || strings.Contains(body, "+dc/") {
		t.Errorf("the listed rule: %s, want remote_group_id gbbb and no set name", body)
	}
	edit := `{"ruleId":"` + listed.Data.Result[0].ID + `","direction":"egress","protocol":"tcp","portRangeMin":5433,"remoteGroupId":"gbbb"}`
	if code, body := g.act("UPDATE_RULE", edit); code != http.StatusOK || len(g.pve.rules["gaaa"]) != 1 || g.pve.rules["gaaa"][0].DPort != "5433" || g.pve.rules["gaaa"][0].Dest != "+dc/gbbb-m" {
		t.Fatalf("UPDATE_RULE keeping the group: %d %s, rules %+v", code, body, g.pve.rules["gaaa"])
	}

	// A cluster's group: its members are the worker addresses reserved for the cluster, the highest sixteen of the
	// twenty-four it holds.
	for i := 1; i <= 24; i++ {
		ip := "10.0.0." + strconv.Itoa(200+i)
		mustInsert(t, g.db, "pvePublicIp", pgdoc.M{"_id": "pve/v1/" + ip, "serviceId": "pve", "networkId": "v1", "ip": ip, "prefix": 24,
			"projectId": "p1", "serverId": "k8s:c1", "nic": "reserved"})
	}
	if code, body := g.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":443,"remoteGroupId":"gk8s"}`); code != http.StatusOK {
		t.Fatalf("ADD_RULE from a cluster's group: %d %s", code, body)
	}
	if got := g.pve.members("gk8s-m"); len(got) != 16 || !slices.Contains(got, "10.0.0.224") || !slices.Contains(got, "10.0.0.209") || slices.Contains(got, "10.0.0.208") {
		t.Errorf("members of the cluster's group = %v, want 10.0.0.209 to 10.0.0.224", got)
	}

	// Refusals write nothing.
	before := g.pve.written()
	for _, tt := range []struct {
		name, data, want string
		code             int
	}{
		{"another project's group, by its id", `{"protocol":"tcp","portRangeMin":22,"remoteGroupId":"gccc"}`, "Security group not found", http.StatusNotFound},
		{"another project's group, by its row", `{"protocol":"tcp","portRangeMin":22,"remoteGroupId":"` + g.p2Row + `"}`, "Security group not found", http.StatusNotFound},
		{"a group that is not there", `{"protocol":"tcp","portRangeMin":22,"remoteGroupId":"gzzz"}`, "Security group not found", http.StatusNotFound},
		{"a set's name as the CIDR", `{"protocol":"tcp","portRangeMin":22,"remoteIpPrefix":"+dc/gbbb-m"}`, "remoteIpPrefix must be a CIDR", http.StatusBadRequest},
		{"a set's name as the group", `{"protocol":"tcp","portRangeMin":22,"remoteGroupId":"+dc/gbbb-m"}`, "remoteGroupId must be the id of a security group", http.StatusBadRequest},
		{"a group and a CIDR", `{"protocol":"tcp","portRangeMin":22,"remoteGroupId":"gbbb","remoteIpPrefix":"10.0.0.0/24"}`, "not both", http.StatusBadRequest},
	} {
		if code, body := g.act("ADD_RULE", tt.data); code != tt.code || !strings.Contains(body, tt.want) {
			t.Errorf("%s: %d %s, want %d %q", tt.name, code, body, tt.code, tt.want)
		}
	}
	if after := g.pve.written(); !slices.Equal(after, before) {
		t.Errorf("a refused rule wrote to Proxmox: %v", after[len(before):])
	}

	// A group is not deleted while a rule of another group names it: 409 that names the rule, through the handler.
	req := httptest.NewRequest(http.MethodDelete, "/project/p1/cloud/"+g.dbRow, nil)
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner-sub"}))
	w := httptest.NewRecorder()
	g.pve.mu.Lock()
	g.pve.vms[102] = nil // no server uses db any more
	g.pve.mu.Unlock()
	g.router.ServeHTTP(w, req)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "of security group web allows the members of this group") {
		t.Errorf("delete of a group a rule names: %d %s", w.Code, w.Body.String())
	}
	if _, there := g.pve.groups["gbbb"]; !there || !slices.Equal(g.pve.written(), before) {
		t.Errorf("the refused delete wrote to Proxmox: %v", g.pve.written()[len(before):])
	}
}

// Rules A3 and A17 through the handler: on a network with DHCP the portal assigns no address (no net0 row), a
// neighbour can send from a member's address there, and so the rule is refused with a 409 that says why, and so is
// the attach of such a server to a group a rule names. Nothing is written for either.
func TestSecurityGroupRuleByGroupIsRefusedOnADHCPNetwork(t *testing.T) {
	g := newRGRig(t)
	ctx := context.Background()
	// Server 102 (in db) is on a network with DHCP: it has no row.
	if _, err := g.db.C("pvePublicIp").DeleteMany(ctx, pgdoc.M{"serverId": "102"}); err != nil {
		t.Fatal(err)
	}
	code, body := g.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":5432,"remoteGroupId":"gbbb"}`)
	if code != http.StatusConflict || !strings.Contains(body, "is on a network with DHCP") || !strings.Contains(body, "networks without DHCP") {
		t.Fatalf("a rule from a group with a member on DHCP: %d %s", code, body)
	}
	// web has only server 101, which has its address: that rule is taken, and then 102 may not join web.
	if code, body := g.on(g.dbRow, "ADD_RULE", `{"protocol":"tcp","portRangeMin":5432,"remoteGroupId":"gaaa"}`); code != http.StatusOK {
		t.Fatalf("a rule from a group whose members all have an address: %d %s", code, body)
	}
	before := g.pve.written()
	code, body = g.on(g.server, "ADD_SECURITY_GROUP", `{"securityGroup":"gaaa"}`)
	if code != http.StatusConflict || !strings.Contains(body, "is on a network with DHCP") {
		t.Fatalf("attach of a server on DHCP to a group a rule names: %d %s", code, body)
	}
	if after := g.pve.written(); !slices.Equal(after, before) || !slices.Equal(g.pve.members("gaaa-m"), []string{"10.0.0.11"}) {
		t.Errorf("the refused attach wrote %v, members %v", after[len(before):], g.pve.members("gaaa-m"))
	}
}

// Rule A4, the address: it leaves every member set before it goes back to the pool, on every way a row is released.
// When it cannot leave, the row stays, so the address is not handed to another server while a rule would still let
// it in as the old one.
func TestAddressLeavesMemberSetsBeforeItIsReused(t *testing.T) {
	g := newRGRig(t)
	ctx := context.Background()
	if code, body := g.on(g.dbRow, "ADD_RULE", `{"protocol":"tcp","portRangeMin":5432,"remoteGroupId":"gaaa"}`); code != http.StatusOK {
		t.Fatalf("ADD_RULE: %d %s", code, body)
	}
	held := func() []string {
		rows, err := g.ips.ForServer(ctx, "pve", "101")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, r.IP)
		}
		slices.Sort(out)
		return out
	}
	// Proxmox refuses: nothing is released.
	g.pve.failLeave = true
	if err := g.ips.ReleaseServer(ctx, "pve", "101"); err == nil {
		t.Fatal("the release went through although the address is still in a member set")
	}
	if got := held(); !slices.Equal(got, []string{"10.0.0.11", "203.0.113.5"}) || !slices.Equal(g.pve.members("gaaa-m"), []string{"10.0.0.11"}) {
		t.Fatalf("after the refused release: rows %v, members %v, want both unchanged", got, g.pve.members("gaaa-m"))
	}
	// It answers again: out of the set, then the rows go. The public address was never asked about.
	g.pve.failLeave = false
	if err := g.ips.ReleaseServer(ctx, "pve", "101"); err != nil {
		t.Fatal(err)
	}
	if got := held(); len(got) != 0 || len(g.pve.members("gaaa-m")) != 0 {
		t.Fatalf("after the release: rows %v, members %v, want none", got, g.pve.members("gaaa-m"))
	}
	for _, w := range g.pve.written() {
		if strings.Contains(w, "203.0.113.5") {
			t.Errorf("a public address was treated as a member: %s", w)
		}
	}

	// The other way a row goes: the sync's cleanup of a server that was destroyed outside the portal. Server 102 is
	// in db, which a rule of web names.
	if code, body := g.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":443,"remoteGroupId":"gbbb"}`); code != http.StatusOK {
		t.Fatalf("ADD_RULE: %d %s", code, body)
	}
	repo := cloud.NewRepo(g.db)
	gone, err := repo.FindByID(ctx, g.server)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := g.ips.ForServer(ctx, "pve", "102")
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows of server 102: %+v %v", rows, err)
	}
	if deleted, err := repo.DeleteAndArchiveIfUnchanged(ctx, gone, time.Now().UTC()); err != nil || !deleted {
		t.Fatalf("archive of server 102: %v %v", deleted, err)
	}
	g.pve.failLeave = true
	if released, err := g.ips.ReleaseIfUnchanged(ctx, rows[0], gone); err == nil || released {
		t.Fatalf("the cleanup released an address that is still in a member set: %v %v", released, err)
	}
	if left, _ := g.ips.ForServer(ctx, "pve", "102"); len(left) != 1 || !slices.Equal(g.pve.members("gbbb-m"), []string{"10.0.0.12"}) {
		t.Fatalf("after the refused cleanup: rows %+v, members %v", left, g.pve.members("gbbb-m"))
	}
	g.pve.failLeave = false
	if released, err := g.ips.ReleaseIfUnchanged(ctx, rows[0], gone); err != nil || !released || len(g.pve.members("gbbb-m")) != 0 {
		t.Fatalf("the cleanup: released %v, err %v, members %v", released, err, g.pve.members("gbbb-m"))
	}
}
