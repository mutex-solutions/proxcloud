//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// vmFW fakes server 101 of project p1 and its firewall rule list the way PVE keeps it: a new rule lands at position
// 0, every listed rule carries the list's digest, and a delete that sends a digest other than the list's is
// refused. A delete that sends none is carried out, as on PVE.
type vmFW struct {
	mu      sync.Mutex
	groups  []string // the group each rule references, position = index
	digests []string // the digest each delete carried
	listed  []any    // the firewall groups of the cluster; nil = web (gaaa) and db (gbbb)
	// onDelete runs once before a delete is checked: an attach that gets in between the portal's read and its delete.
	onDelete func()
}

func (f *vmFW) digest() string { return fmt.Sprintf("%x", strings.Join(f.groups, "|")) }

func (f *vmFW) attach(group string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groups = append([]string{group}, f.groups...)
}

func (f *vmFW) refs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.groups)
}

func (f *vmFW) service(t *testing.T) *pve.Service {
	t.Helper()
	write := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api2/json/cluster/resources", func(w http.ResponseWriter, _ *http.Request) {
		write(w, []any{map[string]any{"type": "qemu", "vmid": 101, "node": "pve1", "name": "web", "pool": "pc-p1", "status": "running"}})
	})
	mux.HandleFunc("GET /api2/json/nodes/pve1/qemu/101/status/current", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{"status": "running", "name": "web"})
	})
	mux.HandleFunc("GET /api2/json/cluster/firewall/groups", func(w http.ResponseWriter, _ *http.Request) {
		if f.listed != nil {
			write(w, f.listed)
			return
		}
		write(w, []any{map[string]any{"group": "gaaa", "comment": "st:p1:web"}, map[string]any{"group": "gbbb", "comment": "st:p1:db"}})
	})
	// No rule names the members of a group here: an attach and a detach ask, and go on as before.
	mux.HandleFunc("GET /api2/json/cluster/firewall/ipset", func(w http.ResponseWriter, _ *http.Request) { write(w, []any{}) })
	mux.HandleFunc("GET /api2/json/nodes/pve1/qemu/101/firewall/rules", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := []any{}
		for i, g := range f.groups {
			out = append(out, map[string]any{"pos": i, "type": "group", "action": g, "enable": 1, "digest": f.digest()})
		}
		write(w, out)
	})
	mux.HandleFunc("DELETE /api2/json/nodes/pve1/qemu/101/firewall/rules/{pos}", func(w http.ResponseWriter, r *http.Request) {
		if hook := f.onDelete; hook != nil {
			f.onDelete = nil
			hook()
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		pos, _ := strconv.Atoi(r.PathValue("pos"))
		sent := r.URL.Query().Get("digest")
		f.digests = append(f.digests, sent)
		if sent != "" && sent != f.digest() {
			// PVE's refusal is the reason phrase of a 500 (assert_if_modified).
			conn, buf, _ := w.(http.Hijacker).Hijack()
			_, _ = buf.WriteString("HTTP/1.1 500 detected modified configuration - file changed by other user? Try again.\r\n" +
				"Content-Length: 13\r\nConnection: close\r\n\r\n{\"data\":null}")
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		f.groups = append(f.groups[:pos], f.groups[pos+1:]...)
		write(w, nil)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern == "" {
			t.Errorf("unexpected PVE call %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusTeapot)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "pve", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

// newServerRig is the rig of the group tests with the cache row of server 101 as the row the actions go to.
func newServerRig(t *testing.T) (*sgRig, *vmFW) {
	t.Helper()
	fake := &vmFW{}
	g, db := newSGRigOn(t, fake.service(t))
	row, err := cloud.NewRepo(db).Insert(context.Background(), &cloud.CloudResource{ExternalID: "101", ServiceID: "pve", ProjectID: "p1",
		Region: "r1", Type: cloud.TypeServer, Data: map[string]any{"server": map[string]any{"id": "101", "name": "web"}}})
	if err != nil {
		t.Fatal(err)
	}
	g.groupRow, g.rowID = g.rowID, row.ID
	return g, fake
}

// A group is taken off a server by deleting the rule that references it, and Proxmox deletes a rule by position. The
// delete carries the digest of the list the position was read from. Without it, an attach that lands between the
// read and the delete (at position 0, shifting the rest) makes the delete remove the other group's reference.
func TestSecurityGroupDetachSendsTheListDigest(t *testing.T) {
	g, fake := newServerRig(t)
	fake.attach("gaaa")
	listed := fake.digest()
	if code, body := g.act("REMOVE_SECURITY_GROUP", `{"securityGroup":"gaaa"}`); code != http.StatusOK || len(fake.refs()) != 0 {
		t.Fatalf("detach: %d %s, references left %v", code, body, fake.refs())
	}
	if !slices.Equal(fake.digests, []string{listed}) {
		t.Errorf("the delete carried %q, want the digest of the list it read, %q", fake.digests, listed)
	}

	// Another writer attaches gbbb after the portal read the list: gaaa is at position 1 now, and the position the
	// portal holds names gbbb.
	fake.attach("gaaa")
	fake.onDelete = func() { fake.attach("gbbb") }
	code, body := g.act("REMOVE_SECURITY_GROUP", `{"securityGroup":"gaaa"}`)
	if code != http.StatusConflict || !strings.Contains(body, "The security groups of this server have changed") {
		t.Errorf("detach with a stale digest: %d %s, want 409 saying the groups changed", code, body)
	}
	if got := fake.refs(); !slices.Equal(got, []string{"gbbb", "gaaa"}) {
		t.Fatalf("after a refused detach the server references %v, want gbbb and gaaa, both untouched", got)
	}

	// Asked again it reads the list as it is now and removes gaaa alone.
	if code, body := g.act("REMOVE_SECURITY_GROUP", `{"securityGroup":"gaaa"}`); code != http.StatusOK || !slices.Equal(fake.refs(), []string{"gbbb"}) {
		t.Fatalf("detach again: %d %s, references %v, want gbbb alone", code, body, fake.refs())
	}

	// A group referenced twice (attached twice) goes whole: the list is read again after each delete, because a
	// delete changes the digest.
	fake.attach("gaaa")
	fake.attach("gaaa")
	if code, body := g.act("REMOVE_SECURITY_GROUP", `{"securityGroup":"gaaa"}`); code != http.StatusOK || !slices.Equal(fake.refs(), []string{"gbbb"}) {
		t.Fatalf("detach of a group referenced twice: %d %s, references %v, want gbbb alone", code, body, fake.refs())
	}
}

// A tenant names a group freely, also like the id of another one of the project. The id, or the id of the row, stays
// the id: the namesake is neither taken off nor put on, also when the group itself is gone from Proxmox.
func TestServerSecurityGroupActionsIgnoreANameThatLooksLikeTheID(t *testing.T) {
	g, fake := newServerRig(t)
	namesake := map[string]any{"group": "gccc", "comment": "st:p1:gaaa"}
	fake.listed = []any{namesake, map[string]any{"group": "gaaa", "comment": "st:p1:web"}}
	fake.attach("gccc")
	for _, ref := range []string{g.groupRow, "gaaa"} {
		fake.attach("gaaa")
		if code, body := g.act("REMOVE_SECURITY_GROUP", `{"securityGroup":"`+ref+`"}`); code != http.StatusOK || !slices.Equal(fake.refs(), []string{"gccc"}) {
			t.Fatalf("detach of %s: %d %s, references %v, want gccc alone", ref, code, body, fake.refs())
		}
	}
	fake.listed = []any{namesake}
	for _, action := range []string{"ADD_SECURITY_GROUP", "REMOVE_SECURITY_GROUP"} {
		if code, body := g.act(action, `{"securityGroup":"`+g.groupRow+`"}`); code != http.StatusBadRequest || !strings.Contains(body, "Security group not found") {
			t.Errorf("%s of a group that is gone: %d %s, want 400", action, code, body)
		}
	}
	if got := fake.refs(); !slices.Equal(got, []string{"gccc"}) {
		t.Errorf("references = %v, want gccc alone", got)
	}
}

// A rule made in Proxmox is listed as what it is. Listed as the plain allow rule the API makes, a DROP would read
// as an opening, a disabled rule as one in force, and a macro as "any protocol, any port".
func TestSecurityGroupListsARuleMadeOutsideAsItIs(t *testing.T) {
	g := newSGRig(t)
	g.fake.add(url.Values{"type": {"in"}, "action": {"DROP"}, "proto": {"tcp"}, "dport": {"23"}, "comment": {"drop"}})
	g.fake.add(url.Values{"type": {"in"}, "action": {"REJECT"}, "proto": {"tcp"}, "dport": {"25"}, "comment": {"reject"}})
	g.fake.add(url.Values{"type": {"in"}, "action": {"ACCEPT"}, "proto": {"tcp"}, "dport": {"80"}, "enable": {"0"}, "comment": {"off"}})
	g.fake.add(url.Values{"type": {"in"}, "action": {"ACCEPT"}, "macro": {"SSH"}, "comment": {"macro"}})
	g.fake.add(url.Values{"type": {"in"}, "action": {"ACCEPT"}, "proto": {"tcp"}, "dport": {"443"}, "sport": {"1024:65535"}, "dest": {"10.0.1.5"}, "comment": {"narrow"}})
	// The add ends with the handler's sync of the project's groups, which is where the list is read from Proxmox.
	if code, body := g.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":22,"description":"mine"}`); code != http.StatusOK {
		t.Fatalf("add: %d %s", code, body)
	}
	code, body := g.act("LIST_RULES", `{}`)
	var env struct {
		Data struct {
			Result []map[string]any `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); code != http.StatusOK || err != nil || len(env.Data.Result) != 6 {
		t.Fatalf("LIST_RULES: %d %s %v, want 6 rules", code, body, err)
	}
	rules := map[string]map[string]any{}
	for _, r := range env.Data.Result {
		rules[fmt.Sprint(r["description"])] = r
	}
	for _, tt := range []struct {
		rule, key string
		want      any
	}{
		{"drop", "action", "DROP"},
		{"reject", "action", "REJECT"},
		{"off", "enabled", false},
		{"macro", "macro", "SSH"},
		{"narrow", "source_port", "1024:65535"},
		{"narrow", "local_ip_prefix", "10.0.1.5"},
	} {
		if got := rules[tt.rule][tt.key]; got != tt.want {
			t.Errorf("rule %q: %s is listed as %v, want %v (%v)", tt.rule, tt.key, got, tt.want, rules[tt.rule])
		}
	}
	// The rule the API made, and every key that is not a rule's own: listed as before.
	for name, r := range rules {
		for _, k := range []string{"action", "enabled", "macro", "source_port", "local_ip_prefix"} {
			_, has := r[k]
			own := (name == "drop" || name == "reject") && k == "action" || name == "off" && k == "enabled" ||
				name == "macro" && k == "macro" || name == "narrow" && (k == "source_port" || k == "local_ip_prefix")
			if has && !own {
				t.Errorf("rule %q is listed with %s=%v, which it does not have", name, k, r[k])
			}
		}
	}
}

// An IPv6 remote is refused with a text of its own and never reaches Proxmox. Before, it was stored: networks are
// IPv4 only, so the rule looked like a filter and what it did was unknown.
func TestSecurityGroupRefusesAnIPv6Remote(t *testing.T) {
	g := newSGRig(t)
	for _, remote := range []string{"2001:db8::/32", "2001:db8::1", "::/0", "::ffff:10.0.0.1", "::ffff:10.0.0.0/120"} {
		for _, direction := range []string{"ingress", "egress"} {
			code, body := g.act("ADD_RULE", `{"direction":"`+direction+`","protocol":"tcp","portRangeMin":22,"remoteIpPrefix":"`+remote+`"}`)
			if code != http.StatusBadRequest || !strings.Contains(body, "is an IPv6 address. Networks are IPv4 only") {
				t.Errorf("%s %s: %d %s, want 400 naming IPv6", direction, remote, code, body)
			}
		}
	}
	if len(g.fake.added) != 0 {
		t.Fatalf("a refused rule reached Proxmox: %v", g.fake.added)
	}
	// The control, and an edit: IPv4 is stored, and an edit cannot turn the rule into an IPv6 one.
	if code, body := g.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":22,"remoteIpPrefix":"203.0.113.0/24"}`); code != http.StatusOK {
		t.Fatalf("an IPv4 remote: %d %s", code, body)
	}
	id := g.list()[0].ID
	code, body := g.act("UPDATE_RULE", `{"ruleId":"`+id+`","protocol":"tcp","portRangeMin":22,"remoteIpPrefix":"2001:db8::/32"}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "is an IPv6 address") {
		t.Errorf("edit to an IPv6 remote: %d %s, want 400 naming IPv6", code, body)
	}
	if len(g.fake.added) != 1 || len(g.fake.deleted) != 0 {
		t.Fatalf("a refused edit wrote to Proxmox: added %v deleted %v", g.fake.added, g.fake.deleted)
	}
}
