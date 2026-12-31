//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// fwPVE fakes the cluster firewall's groups the way PVE keeps them: each with its comment and its rule list, a new
// rule at position 0. It counts the writes and each group's rule list reads, can fail the group list or one group's
// rule list, can answer the group list late, and can refuse writes for Proxmox's own lock.
type fwPVE struct {
	mu           sync.Mutex
	order        []string            // group ids, as created
	comment      map[string]string   // group id -> comment
	rules        map[string][]string // group id -> the comment of each rule, position = index
	groupCreates int
	ruleAdds     int
	failGroups   bool
	failRulesOf  string
	listDelay    time.Duration  // the group list answers this late: a count that takes its time
	reads        map[string]int // group id -> rule list reads
	lockTimeouts int            // the next this many group creates and rule adds answer Proxmox's lock timeout
}

// lockTimedOut answers, while lockTimeouts lasts, what Proxmox answers when cluster.fw's lock could not be had: a 500
// whose reason phrase says so. Nothing is written. Called with f.mu held.
func (f *fwPVE) lockTimedOut(w http.ResponseWriter) bool {
	if f.lockTimeouts == 0 {
		return false
	}
	f.lockTimeouts--
	conn, buf, _ := w.(http.Hijacker).Hijack()
	_, _ = buf.WriteString("HTTP/1.1 500 cfs-lock 'firewall-cluster' error: got lock request timeout\r\n" +
		"Content-Length: 13\r\nConnection: close\r\n\r\n{\"data\":null}")
	_ = buf.Flush()
	_ = conn.Close()
	return true
}

func (f *fwPVE) ruleReads(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[id]
}

// seed puts a group with n rules in place, as if it had been there before the test.
func (f *fwPVE) seed(id, comment string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.comment == nil {
		f.comment, f.rules = map[string]string{}, map[string][]string{}
	}
	f.order = append(f.order, id)
	f.comment[id] = comment
	for i := range n {
		f.rules[id] = append(f.rules[id], "seed "+strconv.Itoa(i))
	}
}

// tenant is the number of groups project p1's tenant made (every group of p1 but the rig's two platform-made ones),
// and the rules in them.
func (f *fwPVE) tenant() (groups, rules int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range f.order {
		if c := f.comment[id]; strings.HasPrefix(c, "st:p1:") && c != "st:p1:default" && c != "st:p1:k8s-c1" {
			groups++
			rules += len(f.rules[id])
		}
	}
	return groups, rules
}

func (f *fwPVE) writes() (groupCreates, ruleAdds int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.groupCreates, f.ruleAdds
}

func (f *fwPVE) service(t *testing.T) *pve.Service {
	t.Helper()
	write := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api2/json/cluster/firewall/groups", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		delay := f.listDelay
		f.mu.Unlock()
		time.Sleep(delay) // outside the mutex: the fake answers lists at once, as Proxmox does
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failGroups {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		out := []any{}
		for _, id := range f.order {
			out = append(out, map[string]any{"group": id, "comment": f.comment[id]})
		}
		write(w, out)
	})
	mux.HandleFunc("POST /api2/json/cluster/firewall/groups", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		timedOut := f.lockTimedOut(w)
		f.mu.Unlock()
		if timedOut {
			return
		}
		if id := r.PostForm.Get("rename"); id != "" { // a new comment for a group that is there
			f.mu.Lock()
			f.comment[id] = r.PostForm.Get("comment")
			f.mu.Unlock()
			write(w, nil)
			return
		}
		f.seed(r.PostForm.Get("group"), r.PostForm.Get("comment"), 0)
		f.mu.Lock()
		f.groupCreates++
		f.mu.Unlock()
		write(w, nil)
	})
	mux.HandleFunc("GET /api2/json/cluster/firewall/groups/{group}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		id := r.PathValue("group")
		if f.reads == nil {
			f.reads = map[string]int{}
		}
		f.reads[id]++
		if f.failRulesOf == id {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		out := []any{}
		for i, c := range f.rules[id] {
			out = append(out, map[string]any{"pos": i, "type": "in", "action": "ACCEPT", "enable": 1, "comment": c, "digest": fmt.Sprint(len(f.rules[id]))})
		}
		write(w, out)
	})
	mux.HandleFunc("POST /api2/json/cluster/firewall/groups/{group}", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.lockTimedOut(w) {
			return
		}
		id := r.PathValue("group")
		f.rules[id] = append([]string{r.PostForm.Get("comment")}, f.rules[id]...)
		f.ruleAdds++
		write(w, nil)
	})
	mux.HandleFunc("DELETE /api2/json/cluster/firewall/groups/{group}/{pos}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		id := r.PathValue("group")
		pos, _ := strconv.Atoi(r.PathValue("pos"))
		f.rules[id] = append(f.rules[id][:pos], f.rules[id][pos+1:]...)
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

// limitRig is project p1 on the fake firewall, with the group gaaa ("web") the rig's cache row stands for, and the
// groups the platform made for it: its default group (4 rules) and a cluster's (9 rules).
type limitRig struct {
	*sgRig
	fw *fwPVE
	ps *pve.Service
	db *pgdoc.DB
}

func newLimitRig(t *testing.T) *limitRig {
	t.Helper()
	fw := &fwPVE{}
	fw.seed("gdef", "st:p1:default", 4)
	fw.seed("gk8s", "st:p1:k8s-c1", 9)
	fw.seed("gaaa", "st:p1:web", 0)
	fw.seed("gzzz", "st:p2:other", 500) // another project's: never counted
	ps := fw.service(t)
	g, db := newSGRigOn(t, ps)
	return &limitRig{sgRig: g, fw: fw, ps: ps, db: db}
}

// tenantGroups brings the tenant's own groups to n (gaaa is the first).
func (l *limitRig) tenantGroups(n int) {
	for i := 1; i < n; i++ {
		l.fw.seed(fmt.Sprintf("gt%02d", i), fmt.Sprintf("st:p1:t%02d", i), 0)
	}
}

func (l *limitRig) createGroup(name string) (int, string) {
	l.t.Helper()
	return l.createGroupWith(map[string]any{"name": name})
}

// createGroupWith posts a group create with the given data.
func (l *limitRig) createGroupWith(data map[string]any) (int, string) {
	l.t.Helper()
	body, _ := json.Marshal(map[string]any{"type": "SECURITY_GROUP", "data": data})
	req := httptest.NewRequest(http.MethodPost, "/project/p1/cloud", strings.NewReader(string(body)))
	req.Header.Set("x-service-id", "pve")
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner-sub"}))
	w := httptest.NewRecorder()
	l.router.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// set stores top-level fields of a document: a project's "quota", a provider's "config".
func (l *limitRig) set(coll, id string, fields pgdoc.M) {
	l.t.Helper()
	if ok, err := l.db.C(coll).SetByID(context.Background(), id, fields, nil); err != nil || !ok {
		l.t.Fatalf("set %v of %s %s: %v %v", fields, coll, id, ok, err)
	}
}

func wantRefusal(t *testing.T, what string, code int, body string, status int, text string) {
	t.Helper()
	if code != status || !strings.Contains(body, text) {
		t.Fatalf("%s: %d %s, want %d with %q", what, code, body, status, text)
	}
}

// Rule A7, groups: the tenant's eleventh group is refused before any Proxmox write, and what the platform made (the
// default group, a cluster's group) is not counted: with both in place the tenth is still made.
func TestSecurityGroupLimitRefusesTheEleventhGroup(t *testing.T) {
	l := newLimitRig(t)
	l.tenantGroups(8)
	// A second group named "default" is the tenant's own, and counted: the name is no way round the limit.
	for _, name := range []string{"default", "tenth"} {
		if code, body := l.createGroup(name); code != http.StatusOK {
			t.Fatalf("group %q, with a default and a cluster group beside the tenant's: %d %s", name, code, body)
		}
	}
	code, body := l.createGroup("eleventh")
	wantRefusal(t, "the eleventh group", code, body, http.StatusConflict, "Quota exceeded for securityGroups: 10 in use, 1 requested, limit 10")
	if creates, _ := l.fw.writes(); creates != 2 {
		t.Fatalf("Proxmox got %d group creates, want 2: a refused create must not reach it", creates)
	}
}

// Rule A7, the lock: fifty creates at once at nine groups leave ten. Counted without the lock, each sees nine. The
// fake answers the group list 20 ms late, so the counts of creates that are not held apart overlap in every run: with
// a list answered at once, the test passed without the lock in 1 run of 10.
func TestSecurityGroupLimitHoldsUnderParallelCreates(t *testing.T) {
	l := newLimitRig(t)
	l.tenantGroups(9)
	l.fw.mu.Lock()
	l.fw.listDelay = 20 * time.Millisecond
	l.fw.mu.Unlock()
	var wg sync.WaitGroup
	codes := make([]int, 50)
	for i := range codes {
		wg.Go(func() { codes[i], _ = l.createGroup(fmt.Sprintf("p%02d", i)) })
	}
	wg.Wait()
	ok, refused := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			refused++
		}
	}
	groups, _ := l.fw.tenant()
	creates, _ := l.fw.writes()
	if ok != 1 || refused != 49 || groups != 10 || creates != 1 {
		t.Fatalf("%d created, %d refused, %d groups in Proxmox, %d creates sent: want 1, 49, 10 and 1 (codes %v)", ok, refused, groups, creates, codes)
	}
}

// Rule A7, rules: the 101st rule of the project's own groups is refused before any Proxmox write, wherever it goes;
// the rules the platform wrote are not counted; an edit at the limit passes, and above the limit is refused.
func TestSecurityGroupLimitRefusesThe101stRule(t *testing.T) {
	l := newLimitRig(t)
	l.fw.seed("gt01", "st:p1:db", 60)
	for i := range 40 { // 60 in the other group and 40 here: 100, counted over the project's groups
		if code, body := l.act("ADD_RULE", fmt.Sprintf(`{"protocol":"tcp","portRangeMin":%d}`, 1000+i)); code != http.StatusOK {
			t.Fatalf("rule %d: %d %s", 61+i, code, body)
		}
	}
	code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":22}`)
	wantRefusal(t, "the 101st rule", code, body, http.StatusConflict, "Quota exceeded for securityGroupRules: 100 in use, 1 requested, limit 100")
	if _, adds := l.fw.writes(); adds != 40 {
		t.Fatalf("Proxmox got %d rule adds, want 40: a refused rule must not reach it", adds)
	}

	// An edit adds the new rule and then deletes the old one: at the limit it passes and leaves 100.
	rules := l.list()
	if code, body := l.act("UPDATE_RULE", `{"ruleId":"`+rules[0].ID+`","protocol":"udp","portRangeMin":53}`); code != http.StatusOK {
		t.Fatalf("UPDATE_RULE at the limit: %d %s", code, body)
	}
	if _, n := l.fw.tenant(); n != 100 {
		t.Fatalf("%d rules after the edit, want 100", n)
	}
	// Above the limit (an edit whose delete lost a race kept both rules) the next edit is refused.
	l.fw.seed("gt02", "st:p1:extra", 1)
	_, before := l.fw.writes()
	code, body = l.act("UPDATE_RULE", `{"ruleId":"`+l.list()[0].ID+`","protocol":"udp","portRangeMin":54}`)
	wantRefusal(t, "UPDATE_RULE above the limit", code, body, http.StatusConflict, "Quota exceeded for securityGroupRules: 101 in use, limit 100")
	if _, after := l.fw.writes(); after != before {
		t.Fatalf("a refused edit added %d rules", after-before)
	}
}

// A rule added to a group the platform made is the tenant's write: the group's rules are counted with the project's
// own for that add, so the default group is no place to write without a limit.
func TestSecurityGroupLimitCountsARuleAddedToAPlatformGroup(t *testing.T) {
	l := newLimitRig(t)
	l.fw.seed("gt01", "st:p1:db", 96) // 96 of the tenant's own + the 4 of the default group = 100 for an add there
	row, err := cloud.NewRepo(l.db).Insert(context.Background(), &cloud.CloudResource{ExternalID: "gdef", ServiceID: "pve", ProjectID: "p1",
		Region: "r1", Type: cloud.TypeSecurityGroup, Data: map[string]any{"securityGroup": map[string]any{"id": "gdef", "name": "default"}}})
	if err != nil {
		t.Fatal(err)
	}
	l.rowID = row.ID
	code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":22}`)
	wantRefusal(t, "a rule into the default group", code, body, http.StatusConflict, "Quota exceeded for securityGroupRules: 100 in use")
	if _, adds := l.fw.writes(); adds != 0 {
		t.Fatalf("Proxmox got %d rule adds, want none", adds)
	}
}

// Rule A7, fail closed: a count that cannot be read answers 503 and writes nothing. A lower count would let the
// add through.
func TestSecurityGroupLimitFailsClosedOnAFailedRead(t *testing.T) {
	l := newLimitRig(t)
	l.fw.seed("gt01", "st:p1:db", 100)
	l.fw.failRulesOf = "gt01" // read as "no rules", the project would have room for 100 more
	code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":22}`)
	wantRefusal(t, "ADD_RULE with a rule list unread", code, body, http.StatusServiceUnavailable, "Quota usage is temporarily unavailable")
	l.fw.failRulesOf = ""
	l.fw.failGroups = true
	code, body = l.createGroup("x")
	wantRefusal(t, "a create with the group list unread", code, body, http.StatusServiceUnavailable, "Quota usage is temporarily unavailable")
	if creates, adds := l.fw.writes(); creates != 0 || adds != 0 {
		t.Fatalf("Proxmox got %d group creates and %d rule adds, want none", creates, adds)
	}
}

// Rule A7, the platform is never refused: at the tenant's limit of groups and of rules, a project's default group and
// a cluster's group are still made, with their rules. (They go through pve.Service, where no limit lives.)
func TestSecurityGroupLimitNeverRefusesThePlatform(t *testing.T) {
	fw := &fwPVE{}
	for i := range 10 {
		fw.seed(fmt.Sprintf("gt%02d", i), fmt.Sprintf("st:p1:t%02d", i), 10) // 10 groups, 100 rules
	}
	ps := fw.service(t)
	ctx := context.Background()
	if _, err := ps.EnsureDefaultSecurityGroup(ctx, "p1", "10.0.0.0/8"); err != nil {
		t.Fatalf("the default group at the limit: %v", err)
	}
	if _, err := ps.EnsureWorkerGroup(ctx, pve.WorkerFirewall{ProjectID: "p1", ClusterID: "c9", Workers: []string{"10.0.0.5"}, CIDRPool: "10.0.0.0/8"}); err != nil {
		t.Fatalf("a cluster's group at the limit: %v", err)
	}
	if creates, adds := fw.writes(); creates != 2 || adds == 0 {
		t.Fatalf("%d group creates and %d rule adds, want 2 groups with their rules", creates, adds)
	}
	// And neither they nor their rules are the tenant's: the count is still ten and a hundred.
	groups, rules, err := ps.SecurityGroupUsage(ctx, "p1", "", true)
	if err != nil || groups != 10 || rules != 100 {
		t.Fatalf("usage %d groups, %d rules, %v: want 10 and 100", groups, rules, err)
	}
}

// A project above the limit (from before the limits) keeps every group and rule, and is refused the next add; its
// rule adds go on while it is under the rule limit.
func TestSecurityGroupLimitKeepsAProjectAboveIt(t *testing.T) {
	l := newLimitRig(t)
	l.tenantGroups(14)
	code, body := l.createGroup("one-more")
	wantRefusal(t, "a create above the limit", code, body, http.StatusConflict, "Quota exceeded for securityGroups: 14 in use")
	if groups, _ := l.fw.tenant(); groups != 14 {
		t.Fatalf("%d groups left, want all 14", groups)
	}
	if code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":22}`); code != http.StatusOK {
		t.Fatalf("a rule in a project above the group limit: %d %s", code, body)
	}
}

// The limits are configurable: the provider's default quota, then the project's own key over it. A project that
// holds only these keys keeps the provider's other defaults (unit test TestPVEQuotaLimits).
func TestSecurityGroupLimitIsConfigurable(t *testing.T) {
	l := newLimitRig(t)
	l.set("externalService", "pve", pgdoc.M{"config": pgdoc.M{"provider": "proxmox",
		"provisioning": pgdoc.M{"quota": pgdoc.M{"securityGroups": 2, "securityGroupRules": 1}}}})
	if code, body := l.createGroup("second"); code != http.StatusOK {
		t.Fatalf("the second group under a provider default of 2: %d %s", code, body)
	}
	code, body := l.createGroup("third")
	wantRefusal(t, "the third group under a provider default of 2", code, body, http.StatusConflict, "limit 2")
	if code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":22}`); code != http.StatusOK {
		t.Fatalf("the first rule under a provider default of 1: %d %s", code, body)
	}
	code, body = l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":23}`)
	wantRefusal(t, "the second rule under a provider default of 1", code, body, http.StatusConflict, "limit 1")

	l.set("project", "p1", pgdoc.M{"quota": pgdoc.M{"securityGroups": 3}})
	if code, body := l.createGroup("third"); code != http.StatusOK {
		t.Fatalf("the third group under the project's own limit of 3: %d %s", code, body)
	}
	code, body = l.createGroup("fourth")
	wantRefusal(t, "the fourth group under the project's own limit of 3", code, body, http.StatusConflict, "limit 3")
}

// Rule A8: a group name and a rule description end in a comment of the firewall file every tenant shares. A line
// break, a control character or an over-long text answers 400 and never reaches Proxmox.
func TestSecurityGroupTextCannotBreakTheSharedFile(t *testing.T) {
	l := newLimitRig(t)
	if code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":22,"description":"ssh"}`); code != http.StatusOK {
		t.Fatalf("add: %d %s", code, body)
	}
	id := l.list()[0].ID
	creates0, adds0 := l.fw.writes()
	for _, tt := range []struct{ name, text string }{
		{"line break", "a\nIN ACCEPT -source 0.0.0.0/0"},
		{"carriage return", "a\rb"},
		{"control character", "a\x00b"},
		{"escape", "a\x1bb"},
		{"line separator", "a b"},
		{"paragraph separator", "a b"},
		{"over-long name", strings.Repeat("n", 65)},
		{"over-long description", strings.Repeat("d", 256)},
	} {
		text, _ := json.Marshal(tt.text)
		if tt.name != "over-long description" {
			code, body := l.createGroup(tt.text)
			wantRefusal(t, "group name with "+tt.name, code, body, http.StatusBadRequest, "name must be one line of at most 64 characters")
		}
		if tt.name != "over-long name" {
			code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":80,"description":`+string(text)+`}`)
			wantRefusal(t, "rule description with "+tt.name, code, body, http.StatusBadRequest, "description must be one line of at most 255 characters")
			code, body = l.act("UPDATE_RULE", `{"ruleId":"`+id+`","protocol":"tcp","portRangeMin":80,"description":`+string(text)+`}`)
			wantRefusal(t, "edited rule description with "+tt.name, code, body, http.StatusBadRequest, "description must be one line of at most 255 characters")
		}
	}
	if creates, adds := l.fw.writes(); creates != creates0 || adds != adds0 {
		t.Fatalf("refused text reached Proxmox: %d group creates, %d rule adds", creates-creates0, adds-adds0)
	}
	// The longest texts that pass.
	if code, body := l.createGroup(strings.Repeat("é", 64)); code != http.StatusOK {
		t.Fatalf("a name of 64 characters: %d %s", code, body)
	}
	if code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":80,"description":"`+strings.Repeat("d", 255)+`"}`); code != http.StatusOK {
		t.Fatalf("a description of 255 characters: %d %s", code, body)
	}
}

// The sync no longer stores "no rules" for a group whose rule list could not be read: the pass ends with the error
// and the cache row keeps the rules it had.
func TestSecurityGroupSyncKeepsRulesOnAFailedRead(t *testing.T) {
	l := newLimitRig(t)
	ctx := context.Background()
	repo := cloud.NewRepo(l.db)
	sync := func() error { // the sync job's pass over the project's groups
		_, err := providers.Reconcile(ctx, l.ps.SecurityGroupSyncProvider("r1", "p1"), repo, "pve", time.Now())
		return err
	}
	cached := func() int {
		t.Helper()
		row, err := repo.FindByServiceIDAndExternalID(ctx, "pve", "gdef")
		if err != nil || row == nil {
			t.Fatalf("the default group's row: %v %v", row, err)
		}
		sg, _ := row.Data["securityGroup"].(map[string]any)
		rules, _ := sg["security_group_rules"].([]any)
		return len(rules)
	}
	if err := sync(); err != nil || cached() != 4 {
		t.Fatalf("sync: %v; the default group's row lists %d rules, want its 4", err, cached())
	}
	l.fw.failRulesOf = "gdef"
	if rows, err := l.ps.SecurityGroupSyncProvider("r1", "p1").List(ctx); err == nil {
		t.Fatalf("the list answered %d rows with a rule list unread, want an error", len(rows))
	}
	if err := sync(); err == nil {
		t.Fatal("a sync pass with a rule list unread answered no error")
	}
	if n := cached(); n != 4 {
		t.Fatalf("the default group's row lists %d rules after a sync that could not read them, want the 4 it had", n)
	}
	if code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":23}`); code != http.StatusOK {
		t.Fatalf("add with the default group's rules unread (they are not part of the count): %d %s", code, body)
	}
	if n := cached(); n != 4 {
		t.Fatalf("the default group's row lists %d rules after a rule add elsewhere, want the 4 it had", n)
	}
}

// Spike V8, decision 5: after a rule write only the group written to is read again. Each rule list read parses the
// whole firewall file; the handler read every group of the project after each add, edit and delete. The platform's
// groups are not part of the limit's count either, so nothing reads them now; the written group's row shows the
// change.
func TestSecurityGroupRuleWriteRereadsOnlyItsGroup(t *testing.T) {
	l := newLimitRig(t)
	if code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":22,"description":"ssh"}`); code != http.StatusOK {
		t.Fatalf("add: %d %s", code, body)
	}
	rules := l.list()
	if len(rules) != 1 {
		t.Fatalf("the group's row lists %d rules after the add, want 1", len(rules))
	}
	if code, body := l.act("UPDATE_RULE", `{"ruleId":"`+rules[0].ID+`","protocol":"tcp","portRangeMin":2222}`); code != http.StatusOK {
		t.Fatalf("edit: %d %s", code, body)
	}
	rules = l.list()
	if len(rules) != 1 {
		t.Fatalf("the group's row lists %d rules after the edit, want 1", len(rules))
	}
	if code, body := l.act("DELETE_RULE", `{"ruleId":"`+rules[0].ID+`"}`); code != http.StatusOK {
		t.Fatalf("delete: %d %s", code, body)
	}
	if n := len(l.list()); n != 0 {
		t.Fatalf("the group's row lists %d rules after the delete, want 0", n)
	}
	for _, g := range []string{"gdef", "gk8s", "gzzz"} {
		if n := l.fw.ruleReads(g); n != 0 {
			t.Errorf("group %s: its rule list was read %d times by writes into gaaa, want 0", g, n)
		}
	}
}

// Spike V8: Proxmox answers a write that could not take cluster.fw's lock in time with a 500. The write did not run:
// it is sent again, and a lock that stays taken is "try again" (409 with its sentence), never the tenant's error and
// never a broken backend. A rule add with no group as its remote is one write, so that answer says when (Retry-After):
// nothing was made. So does a rule action that could not take the provider's own firewall lock, whatever the rule.
func TestSecurityGroupWriteMeetsAFirewallLockTimeout(t *testing.T) {
	l := newLimitRig(t)
	l.fw.mu.Lock()
	l.fw.lockTimeouts = 1
	l.fw.mu.Unlock()
	if code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":22}`); code != http.StatusOK {
		t.Fatalf("a rule add after one lock timeout: %d %s, want it sent again and made", code, body)
	}
	if _, adds := l.fw.writes(); adds != 1 {
		t.Fatalf("%d rule adds made, want 1", adds)
	}
	l.fw.mu.Lock()
	l.fw.lockTimeouts = 100
	l.fw.mu.Unlock()
	code, body := l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":23}`)
	wantRefusal(t, "a rule add while the lock stays taken", code, body, http.StatusConflict, "The firewall is busy with other changes. Try again in a moment")
	if l.retry != "5" {
		t.Fatalf("a rule add refused at its one write: Retry-After %q, want 5", l.retry)
	}
	code, body = l.createGroup("busy")
	wantRefusal(t, "a group create while the lock stays taken", code, body, http.StatusConflict, "The firewall is busy with other changes. Try again in a moment")
	if creates, adds := l.fw.writes(); creates != 0 || adds != 1 {
		t.Fatalf("%d group creates and %d rule adds made, want 0 and 1", creates, adds)
	}
	l.fw.mu.Lock()
	l.fw.lockTimeouts = 0
	l.fw.mu.Unlock()
	l.ps.FirewallLock = func(context.Context, string, time.Duration, time.Duration) (context.Context, func(), bool, error) {
		return nil, nil, false, nil
	}
	code, body = l.act("ADD_RULE", `{"protocol":"tcp","portRangeMin":24,"remoteGroupId":"gaaa"}`)
	wantRefusal(t, "a rule add while the provider's lock stays taken", code, body, http.StatusConflict, "Another firewall change is running. Try again in a moment")
	if _, adds := l.fw.writes(); l.retry != "5" || adds != 1 {
		t.Fatalf("a rule add that never started: Retry-After %q and %d rule adds made, want 5 and 1", l.retry, adds)
	}
	// A group delete takes the same lock first.
	req := httptest.NewRequest(http.MethodDelete, "/project/p1/cloud/"+l.rowID, nil)
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner-sub"}))
	w := httptest.NewRecorder()
	l.router.ServeHTTP(w, req)
	wantRefusal(t, "a group delete while the provider's lock stays taken", w.Code, w.Body.String(), http.StatusConflict, "Another firewall change is running. Try again in a moment")
	if got := w.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("a group delete that never started: Retry-After %q, want 5", got)
	}
}
