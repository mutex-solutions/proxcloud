//go:build integration

package project

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// GetClusterScoped is the read of the site-wide internet allow, counted as "GetSiteWide".
func (c *fnCluster) GetClusterScoped(ctx context.Context, group, _, plural, name string) (map[string]any, error) {
	c.mu.Lock()
	read := c.siteWide
	c.calls["GetSiteWide"]++
	c.mu.Unlock()
	if group != sandbox.CNPGroup || plural != "ciliumclusterwidenetworkpolicies" || name != function.SiteWideEgress {
		return nil, errors.New("an unexpected read at the cluster scope")
	}
	if read == nil {
		return map[string]any{"kind": "CiliumClusterwideNetworkPolicy", "metadata": map[string]any{"name": name, "resourceVersion": "1"}}, nil
	}
	return read(ctx)
}

// setSiteWide sets what the read of the site-wide allow answers.
func (c *fnCluster) setSiteWide(read func(context.Context) (map[string]any, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.siteWide = read
}

// policy is the function's egress policy as last written (nil: none), and policyWrites how often one was asked for.
func (c *fnCluster) policy(id string) map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return cloneObj(c.policies["fn-p/"+id+"-egress"])
}

func (c *fnCluster) policyWrites() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls["ApplyPolicy"]
}

// A function's own egress policy (B15). The fake cluster starts with the function role of chart 0.2.x, which has no
// verb on policies: a function is created and updated as in v0.13.0, with no policy and no egressPolicyAt, and after
// the 403 the cluster is not asked again for a minute. Once the role grants the verb, the deploy sync writes the
// policy of the functions made before and records it, and a new function has its policy, owned by its Deployment,
// before that Deployment. A policy write the cluster refuses otherwise fails the create (no Deployment, no record)
// and the update (the function keeps what it ran).
func TestFunctionEgressPolicy(t *testing.T) {
	e := newFnEnv(t)
	e.set(map[string]any{"maxFunctions": 10})
	clock := time.Now().UTC()
	e.h.fnClock = func() time.Time { return clock }
	path := "/project/p/functions"

	// The 0.2.x role: one refused write, then a minute without asking.
	a := e.ready(`{"name":"a","image":"nginx:1"}`)
	if code, _ := e.call("owner-p", "PATCH", path+"/"+a, `{"image":"nginx:2"}`); code != 200 || !e.settle(a, false) || depImage(e.cluster.get("fn-p", a)) != "nginx:2" {
		t.Fatalf("an update without the verb: %d, image %s", code, depImage(e.cluster.get("fn-p", a)))
	}
	b := e.ready(`{"name":"b","image":"nginx:1"}`)
	e.sync()
	if n := e.cluster.policyWrites(); n != 1 || e.cluster.policy(a) != nil || e.fn(a).EgressPolicyAt != nil || e.fn(b).EgressPolicyAt != nil {
		t.Fatalf("without the verb: %d policy writes asked, policy %v, egressPolicyAt %v %v", n, e.cluster.policy(a), e.fn(a).EgressPolicyAt, e.fn(b).EgressPolicyAt)
	}
	clock = clock.Add(functionEgressRecheck - time.Second)
	e.sync()
	if n := e.cluster.policyWrites(); n != 1 {
		t.Fatalf("the cluster was asked again within the minute: %d writes", n)
	}
	clock = clock.Add(time.Second)
	e.sync()
	if n := e.cluster.policyWrites(); n != 2 || e.fn(a).EgressPolicyAt != nil {
		t.Fatalf("a minute later: %d writes (want one more, refused again), egressPolicyAt %v", n, e.fn(a).EgressPolicyAt)
	}

	// Chart 0.3.0: the sync writes the policies of the functions there are, owned by their Deployments, and records
	// them once.
	e.cluster.policyVerb = true
	clock = clock.Add(functionEgressRecheck)
	e.sync()
	for _, id := range []string{a, b} {
		pol, uid := e.cluster.policy(id), mapAt(e.cluster.get("fn-p", id), "metadata")["uid"]
		owners, _ := mapAt(pol, "metadata")["ownerReferences"].([]any)
		if len(owners) != 1 || owners[0].(map[string]any)["uid"] != uid || mapAt(pol, "spec", "endpointSelector", "matchLabels")[function.LabelID] != id {
			t.Fatalf("the policy of %s: %v", id, pol)
		}
		if at := e.fn(id).EgressPolicyAt; at == nil || !at.Equal(clock) {
			t.Fatalf("egressPolicyAt of %s: %v", id, at)
		}
	}
	writes := e.cluster.policyWrites()
	e.sync()
	if n := e.cluster.policyWrites(); n != writes {
		t.Fatalf("recorded policies were written again by the sync: %d writes, were %d", n, writes)
	}

	// A new function: its policy before its Deployment, owned by it after, recorded.
	c := e.ready(`{"name":"c","image":"nginx:1"}`)
	owners, _ := mapAt(e.cluster.policy(c), "metadata")["ownerReferences"].([]any)
	if len(owners) != 1 || owners[0].(map[string]any)["uid"] != mapAt(e.cluster.get("fn-p", c), "metadata")["uid"] || e.fn(c).EgressPolicyAt == nil {
		t.Fatalf("a new function's policy %v, egressPolicyAt %v", e.cluster.policy(c), e.fn(c).EgressPolicyAt)
	}

	// Refused otherwise: the create fails with nothing left, the update keeps what ran.
	e.cluster.mu.Lock()
	e.cluster.fail = map[string]error{"ApplyPolicy": &kamajik8s.APIError{Status: http.StatusInternalServerError, Message: "etcd is down"}}
	e.cluster.mu.Unlock()
	if code, body := e.raw("owner-p", "POST", path, `{"name":"d","image":"nginx:1"}`); code != 503 {
		t.Fatalf("a create whose policy is refused: %d %s", code, body)
	}
	if fns := e.records(); len(fns) != 3 || len(e.cluster.deps) != 3 {
		t.Fatalf("after the refused create: %d records, %d Deployments", len(fns), len(e.cluster.deps))
	}
	if code, _ := e.call("owner-p", "PATCH", path+"/"+c, `{"image":"nginx:2"}`); code != 503 || depImage(e.cluster.get("fn-p", c)) != "nginx:1" {
		t.Fatalf("an update whose policy is refused: %d, image %s", code, depImage(e.cluster.get("fn-p", c)))
	}
	// The way back to what ran writes the policy too, so the claim waits for the sync, as after any cluster error.
	e.cluster.mu.Lock()
	e.cluster.fail = nil
	e.cluster.mu.Unlock()
	clock = time.Now().UTC().Add(functionStuckAfter + time.Minute)
	e.sync()
	if fn := e.fn(c); fn.DeployingID != "" || fn.Image != "nginx:1" || fn.LastError == "" || depImage(e.cluster.get("fn-p", c)) != "nginx:1" {
		t.Fatalf("after the refused update: claim %q, image %s, lastError %q", fn.DeployingID, fn.Image, fn.LastError)
	}

	// A delete takes the policy with it.
	if code, _ := e.call("owner-p", "DELETE", path+"/"+c, ""); code != 202 || e.cluster.policy(c) != nil {
		t.Fatalf("delete: %d, policy %v", code, e.cluster.policy(c))
	}
}

// Outbound rules per function (B16, B17). Rules that keep anything out are taken only where the location can enforce
// them: refused while the cluster refused a policy within the minute, and refused again when the policy write itself
// is refused; then nothing of the function is written. An allow list also needs the read of the site-wide allow to
// answer 404 (present, 403, a timeout or another answer: refused with the reason); denies alone do not, for a deny
// holds over that allow. Taken, the policy holds exactly the rules. Rules that keep nothing out need no check, and the
// same rules in another form are no change. The rules are part of the deployment: a rollback brings them back, and
// one that widens them says so in its answer and in its SET_NETWORK audit row.
func TestFunctionNetworkRules(t *testing.T) {
	e := newFnEnv(t)
	e.set(map[string]any{"maxFunctions": 10})
	clock := time.Now().UTC()
	e.h.fnClock = func() time.Time { return clock }
	oldRead := functionNetworkRead
	functionNetworkRead = 200 * time.Millisecond
	t.Cleanup(func() { functionNetworkRead = oldRead })
	path := "/project/p/functions"
	const closed = `{"allowInternet":false,"allowOut":["203.0.113.0/24"]}`
	gone := func(context.Context) (map[string]any, error) { return nil, nil }
	reads := func() int {
		e.cluster.mu.Lock()
		defer e.cluster.mu.Unlock()
		return e.cluster.calls["GetSiteWide"]
	}
	refused := func(stage string, code int, want string) {
		t.Helper()
		records, deps := len(e.records()), len(e.cluster.deps)
		got, body := e.raw("owner-p", "POST", path, `{"name":"r","image":"nginx:1","network":`+closed+`}`)
		if got != code || !strings.Contains(body, want) || len(e.records()) != records || len(e.cluster.deps) != deps || e.cluster.policy("r") != nil {
			t.Fatalf("%s: %d %s (records %d, Deployments %d)", stage, got, body, len(e.records()), len(e.cluster.deps))
		}
	}

	// Chart 0.2.x: the first policy write is refused, and for a minute nothing restrictive is taken, without a read.
	a := e.ready(`{"name":"a","image":"nginx:1"}`)
	refused("no verb", 400, "its cluster does not let the portal write them")
	if n := reads(); n != 0 {
		t.Fatalf("the site-wide allow was read %d times where the cluster refused policies", n)
	}
	// Rules that keep nothing out are taken there; a key the rules do not know is refused, not ignored.
	if code, data := e.call("owner-p", "POST", path, `{"name":"b","image":"nginx:1","network":{"allowOut":["203.0.113.9"]}}`); code != 200 || data["network"] == nil {
		t.Fatalf("an allowOut alone: %d %v", code, data)
	}
	if code, body := e.raw("owner-p", "POST", path, `{"name":"x","image":"nginx:1","network":{"allowInternett":false}}`); code != 400 || !strings.Contains(body, "unknown field") {
		t.Fatalf("a misspelt rule: %d %s", code, body)
	}

	// A minute later the read decides: present, 403 and a timeout prove nothing.
	clock = clock.Add(functionEgressRecheck)
	refused("site-wide allow present", 400, "site-wide internet allow for functions is in place")
	e.cluster.setSiteWide(func(context.Context) (map[string]any, error) {
		return nil, &kamajik8s.APIError{Status: http.StatusForbidden, Message: "forbidden"}
	})
	refused("read refused", 400, "may not read the site-wide internet allow")
	e.cluster.setSiteWide(func(ctx context.Context) (map[string]any, error) {
		<-ctx.Done()
		return nil, fmt.Errorf("%w: %w", kamajik8s.ErrUnreachable, ctx.Err())
	})
	refused("read timed out", 503, "could not be read")
	e.cluster.setSiteWide(func(context.Context) (map[string]any, error) { return map[string]any{"major": "1", "minor": "30"}, nil })
	refused("an answer that is not the policy", 503, "could not be read")
	// A 404, and still no verb: the policy write is refused, and the function with it.
	e.cluster.setSiteWide(gone)
	refused("404 without the verb", 400, "its cluster does not let the portal write them")

	// Chart 0.3.0 without the site-wide allow: taken, and the policy holds exactly the rules.
	e.cluster.policyVerb = true
	clock = clock.Add(functionEgressRecheck)
	c := e.ready(`{"name":"c","image":"nginx:1","network":` + closed + `}`)
	egress, _ := mapAt(e.cluster.policy(c), "spec")["egress"].([]any)
	if len(egress) != 2 || !reflect.DeepEqual(egress[1], map[string]any{"toCIDRSet": []any{map[string]any{"cidr": "203.0.113.0/24"}}}) || mapAt(e.cluster.policy(c), "spec")["egressDeny"] != nil {
		t.Fatalf("the policy of the rules: %v", e.cluster.policy(c))
	}
	if fn := e.fn(c); fn.Network == nil || fn.Network.Restrictive() != true || fn.EgressPolicyAt == nil || e.deployments(c)[0].Network == nil {
		t.Fatalf("the record of the rules: %+v, deployment %+v", fn.Network, e.deployments(c)[0].Network)
	}
	// A name is a rule like any other: a change of a name alone is a change of the rules, audited, and the rollback
	// from one name to the pattern that holds it widens them (the rows are counted below).
	w := e.ready(`{"name":"w","image":"nginx:1","network":{"allowInternet":false,"allowOut":["*.example.com"]}}`)
	if code, data := e.call("owner-p", "PATCH", path+"/"+w, `{"image":"nginx:2","network":{"allowInternet":false,"allowOut":["api.example.com"]}}`); code != 200 || !e.settle(w, false) {
		t.Fatalf("an image change with another name: %d %v", code, data)
	}
	if code, data := e.call("owner-p", "POST", path+"/"+w+"/rollback", `{"deploymentId":"`+e.deployments(w)[1].ID+`"}`); code != 200 || data["warning"] == nil || !e.settle(w, false) {
		t.Fatalf("a rollback from a name to its pattern: %d %v", code, data)
	}
	// The deploy sync writes the policy of a function with none on record from its rules, never the internet.
	if _, err := e.h.fns.SetByID(e.ctx, c, pgdoc.M{"updatedAt": time.Now().UTC()}, []string{"egressPolicyAt"}); err != nil {
		t.Fatal(err)
	}
	e.cluster.mu.Lock()
	delete(e.cluster.policies, "fn-p/"+c+"-egress")
	e.cluster.mu.Unlock()
	e.sync()
	if again, _ := mapAt(e.cluster.policy(c), "spec")["egress"].([]any); !reflect.DeepEqual(again, egress) || e.fn(c).EgressPolicyAt == nil {
		t.Fatalf("the policy the sync wrote: %v", e.cluster.policy(c))
	}

	// The same rules in another form are no change: no deployment, no read, no SET_NETWORK row. The site-wide allow is
	// there, so a read would refuse the allow list of c.
	e.cluster.setSiteWide(nil)
	before := reads()
	for _, same := range []struct{ id, network string }{
		{c, `{"allowInternet":false,"allowOut":["203.0.113.0/24"],"denyOut":[]}`},
		{c, `{"allowOut":["203.0.113.0/24"],"denyOut":["0.0.0.0/0"]}`},
		{c, `{"allowInternet":false,"allowOut":["203.0.113.7/24","203.0.113.0/24"],"dnsServers":["9.9.9.9"]}`},
		{a, `{}`},
		{a, `{"allowInternet":true}`},
		{a, `{"dnsServers":["9.9.9.9"]}`},
	} {
		deps := len(e.deployments(same.id))
		if code, body := e.raw("owner-p", "PATCH", path+"/"+same.id, `{"network":`+same.network+`}`); code != 200 || len(e.deployments(same.id)) != deps || e.fn(same.id).DeployingID != "" {
			t.Fatalf("the same rules %s: %d %s, deployments %d (were %d)", same.network, code, body, len(e.deployments(same.id)), deps)
		}
	}
	if n := reads(); n != before {
		t.Fatalf("the same rules read the site-wide allow %d times", n-before)
	}
	// Nor with a deployment for another reason: an image change that drops {"allowInternet":true}, and the rollback to
	// it, write no SET_NETWORK row (counted below).
	o := e.ready(`{"name":"o","image":"nginx:1","network":{"allowInternet":true}}`)
	if code, _ := e.call("owner-p", "PATCH", path+"/"+o, `{"image":"nginx:2","network":null}`); code != 200 || !e.settle(o, false) {
		t.Fatalf("an image change: %d", code)
	}
	if code, data := e.call("owner-p", "POST", path+"/"+o+"/rollback", `{"deploymentId":"`+e.deployments(o)[1].ID+`"}`); code != 200 || data["warning"] != nil || !e.settle(o, false) {
		t.Fatalf("a rollback to the same rules in another form: %d %v", code, data)
	}

	// Denies alone hold over the site-wide allow: an update to a deny is taken while it is there, without a read.
	d := e.ready(`{"name":"d","image":"nginx:1"}`)
	if code, _ := e.call("owner-p", "PATCH", path+"/"+d, `{"network":{"denyOut":["198.51.100.0/24"]}}`); code != 200 || !e.settle(d, false) || reads() != before {
		t.Fatalf("an update to a deny while the site-wide allow is there: %d, reads %d", code, reads()-before)
	}
	if deny := mapAt(e.cluster.policy(d), "spec")["egressDeny"]; deny == nil || e.fn(d).Network == nil {
		t.Fatalf("after the update: deny %v, record %+v", deny, e.fn(d).Network)
	}

	// B17: a rollback to the deployment without rules widens them, and says so.
	deps := e.deployments(d) // newest first: the deny, then the open internet
	code, data := e.call("owner-p", "POST", path+"/"+d+"/rollback", `{"deploymentId":"`+deps[1].ID+`"}`)
	if warning, _ := data["warning"].(string); code != 200 || !strings.Contains(warning, "widen") || !strings.Contains(warning, "deployment 1") {
		t.Fatalf("a rollback that widens the rules: %d %v", code, data)
	}
	if !e.settle(d, false) || e.fn(d).Network != nil || mapAt(e.cluster.policy(d), "spec")["egressDeny"] != nil {
		t.Fatalf("after the rollback: record %+v, policy %v", e.fn(d).Network, e.cluster.policy(d))
	}
	// Back to the deny: narrower, so no warning, and taken while the site-wide allow is there, as the update was.
	if code, data := e.call("owner-p", "POST", path+"/"+d+"/rollback", `{"deploymentId":"`+deps[0].ID+`"}`); code != 200 || data["warning"] != nil || !e.settle(d, false) || reads() != before {
		t.Fatalf("a rollback that narrows the rules: %d %v, reads %d", code, data, reads()-before)
	}

	// While the site-wide allow is there, an allow list is refused by an update and by a rollback alike, and the
	// function stays as it was: no deployment, its rules, its policy.
	kept := func(stage, id string, send func() (int, string)) {
		t.Helper()
		deps, pol := len(e.deployments(id)), e.cluster.policy(id)
		code, body := send()
		if code != 400 || !strings.Contains(body, "site-wide internet allow for functions is in place") || len(e.deployments(id)) != deps ||
			e.fn(id).DeployingID != "" || e.fn(id).Network != nil || !reflect.DeepEqual(e.cluster.policy(id), pol) {
			t.Fatalf("%s: %d %s, deployments %d (were %d), record %+v", stage, code, body, len(e.deployments(id)), deps, e.fn(id).Network)
		}
	}
	kept("an update to an allow list", a, func() (int, string) {
		return e.raw("owner-p", "PATCH", path+"/"+a, `{"network":`+closed+`}`)
	})
	if code, _ := e.call("owner-p", "PATCH", path+"/"+c, `{"network":null}`); code != 200 || !e.settle(c, false) || e.fn(c).Network != nil {
		t.Fatalf("c to the open internet: %d, record %+v", code, e.fn(c).Network)
	}
	kept("a rollback to an allow list", c, func() (int, string) {
		return e.raw("owner-p", "POST", path+"/"+c+"/rollback", `{"deploymentId":"`+e.deployments(c)[1].ID+`"}`)
	})

	// And a change of a name alone is read and refused there like any other change to an allow list: w has the
	// pattern, and one name under it is other rules.
	wDeps, wReads := len(e.deployments(w)), reads()
	if code, body := e.raw("owner-p", "PATCH", path+"/"+w, `{"network":{"allowInternet":false,"allowOut":["api.example.com"]}}`); code != 400 ||
		!strings.Contains(body, "site-wide internet allow for functions is in place") || len(e.deployments(w)) != wDeps || reads() != wReads+1 {
		t.Fatalf("a change of a name alone: %d %s, deployments %d (were %d), reads %d", code, body, len(e.deployments(w)), wDeps, reads()-wReads)
	}
	// Given rules replace the stored ones as a whole: another deny is a change, a deployment with exactly that deny.
	if code, body := e.raw("owner-p", "PATCH", path+"/"+d, `{"network":{"denyOut":["192.0.2.0/24"]}}`); code != 200 || !e.settle(d, false) ||
		!reflect.DeepEqual(e.fn(d).Network.DenyOut, []string{"192.0.2.0/24"}) {
		t.Fatalf("another deny: %d %s, record %+v", code, body, e.fn(d).Network)
	}

	// The audit rows: one SET_NETWORK per change of the rules (d's update, its two rollbacks and its other deny, c's
	// update, w's update and rollback), widened on the four that let out more (d and c to none, w to its pattern, d to
	// a deny that no longer covers the first); the refused ones write none.
	var rows []map[string]any
	for range 50 {
		var events []map[string]any
		if err := e.db.C("auditEvent").Find(e.ctx, pgdoc.M{}, &events); err != nil {
			t.Fatal(err)
		}
		rows = nil
		for _, ev := range events {
			if meta, _ := ev["resourceMetadata"].(map[string]any); meta["verb"] == "SET_NETWORK" {
				rows = append(rows, meta)
			}
		}
		if len(rows) >= 7 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	all, widened := map[any]int{}, map[any]int{}
	for _, meta := range rows {
		all[meta["functionId"]]++
		if meta["widened"] == true {
			widened[meta["functionId"]]++
			if meta["functionId"] == c && meta["network"] != nil { // c went to none
				t.Errorf("the widened row: %v", meta)
			}
		}
	}
	if !reflect.DeepEqual(all, map[any]int{d: 4, c: 1, w: 2}) || !reflect.DeepEqual(widened, map[any]int{d: 2, c: 1, w: 1}) {
		t.Fatalf("SET_NETWORK rows %v: by function %v, widened %v", rows, all, widened)
	}
}

// denies reports whether the function's policy on the cluster carries a deny.
func (c *fnCluster) denies(id string) bool {
	return mapAt(c.policy(id), "spec")["egressDeny"] != nil
}

// The deploy sync and a deployment both write a function's policy (the sync for a function with none on record). The
// sync never writes rules a deployment has replaced: not from the records it read when it began, and not between its
// own read and its write, for it reads and writes under the record's lock, which a deployment's claim waits for.
func TestFunctionEgressSyncYieldsToADeployment(t *testing.T) {
	e := newFnEnv(t)
	e.set(map[string]any{"maxFunctions": 10})
	clock := time.Now().UTC()
	e.h.fnClock = func() time.Time { return clock }
	path := "/project/p/functions"
	const deny = `{"network":{"denyOut":["198.51.100.0/24"]}}`
	// Two functions from before the cluster took policies: none written, none on record.
	a := e.ready(`{"name":"a","image":"nginx:1"}`)
	b := e.ready(`{"name":"b","image":"nginx:1"}`)
	e.cluster.policyVerb = true
	clock = clock.Add(functionEgressRecheck)

	// The sync read its records, then a deployment brought a deny: the sync's copy still says "no policy, no rollout,
	// the open internet", and must not be what is written.
	stale := e.records()
	live, err := e.fs().ListAll(e.ctx)
	if err != nil || len(stale) != 2 {
		t.Fatal(err, len(stale))
	}
	if code, body := e.raw("owner-p", "PATCH", path+"/"+a, deny); code != 200 || !e.cluster.denies(a) {
		t.Fatalf("an update to a deny: %d %s, policy %v", code, body, e.cluster.policy(a))
	}
	e.h.syncEgress(e.ctx, e.fs(), "svc", stale, live)
	if !e.cluster.denies(a) {
		t.Fatalf("the sync wrote the rules of its stale copy over the deployment's: %v", e.cluster.policy(a))
	}
	if !e.settle(a, false) || !e.fn(a).Network.Restrictive() || !e.cluster.denies(a) {
		t.Fatalf("after the rollout: record %+v, policy %v", e.fn(a).Network, e.cluster.policy(a))
	}

	// The update arrives while the sync is at its write of b's policy: its claim waits for the record's lock, which
	// the sync holds, so its deny is written after the sync's rules, not under them.
	if _, err := e.h.fns.SetByID(e.ctx, b, pgdoc.M{"updatedAt": time.Now().UTC()}, []string{"egressPolicyAt"}); err != nil {
		t.Fatal(err)
	}
	waiting := func() (n int) {
		err := e.db.WithTx(e.ctx, func(tc context.Context) error {
			tx, err := e.db.Tx(tc)
			if err != nil {
				return err
			}
			return tx.QueryRow(tc, `select count(*) from pg_stat_activity where datname = current_database() and wait_event_type = 'Lock'`).Scan(&n)
		})
		if err != nil {
			t.Error(err)
		}
		return n
	}
	done, held := make(chan int, 1), false
	e.cluster.mu.Lock()
	e.cluster.beforePolicy = func() {
		go func() {
			code, _ := e.raw("owner-p", "PATCH", path+"/"+b, deny)
			done <- code
		}()
		for range 100 { // until the update waits for the lock: 10 s at most, and then it never did
			if held = waiting() > 0; held {
				return
			}
			select {
			case code := <-done:
				done <- code
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	e.cluster.mu.Unlock()
	e.sync()
	if code := <-done; code != 200 || !held {
		t.Fatalf("an update during the sync's write: %d, held back by the record's lock: %v", code, held)
	}
	if !e.cluster.denies(b) || e.fn(b).EgressPolicyAt == nil {
		t.Fatalf("the sync's rules were written over the deployment's: %v", e.cluster.policy(b))
	}
	if !e.settle(b, false) || !e.fn(b).Network.Restrictive() || !e.cluster.denies(b) {
		t.Fatalf("after the rollout: record %+v, policy %v", e.fn(b).Network, e.cluster.policy(b))
	}
}

// A cluster that no longer lets the portal write policies (a role taken back). A function whose policy is on record
// keeps running, and an update that leaves its rules alone goes on: the policy there holds them. A change of its
// rules is refused and leaves everything as it was, also one to the open internet: applied without the write, the old
// deny would stay in force under a record that says there is none. Once the cluster takes policies again the change
// goes through. A function applied on a cluster that lost its Deployment gets the policy of its rules whatever the
// last refusal said.
func TestFunctionEgressVerbTakenBack(t *testing.T) {
	e := newFnEnv(t)
	e.set(map[string]any{"maxFunctions": 10})
	clock := time.Now().UTC()
	e.h.fnClock = func() time.Time { return clock }
	e.cluster.policyVerb = true
	path := "/project/p/functions"
	d := e.ready(`{"name":"d","image":"nginx:1"}`)
	open := e.deployments(d)[0].ID
	// A rollout that brought other rules and failed: its policy is the one on the cluster, so the way back writes the
	// policy of the serving rules again, whatever the last refusal said.
	if code, _ := e.call("owner-p", "PATCH", path+"/"+d, `{"image":"bad:1","network":{"denyOut":["198.51.100.0/24"]}}`); code != 200 || !e.cluster.denies(d) {
		t.Fatalf("an update to a deny with an image that cannot run: %d, policy %v", code, e.cluster.policy(d))
	}
	e.h.egressRefused("svc", errors.New("refused a moment ago"))
	if fn := e.fn(d); !e.settle(d, true) || e.fn(d).DeployingID != "" || fn.Network != nil || e.cluster.denies(d) {
		t.Fatalf("after the failed rollout: claim %q, record %+v, policy %v", e.fn(d).DeployingID, fn.Network, e.cluster.policy(d))
	}
	clock = clock.Add(functionEgressRecheck)
	if code, _ := e.call("owner-p", "PATCH", path+"/"+d, `{"network":{"denyOut":["198.51.100.0/24"]}}`); code != 200 || !e.settle(d, false) || !e.cluster.denies(d) {
		t.Fatalf("an update to a deny: %d, policy %v", code, e.cluster.policy(d))
	}

	e.cluster.policyVerb = false
	kept := func(stage, method, uri, body string) {
		t.Helper()
		pol, image := e.cluster.policy(d), depImage(e.cluster.get("fn-p", d))
		code, answer := e.raw("owner-p", method, uri, body)
		fn := e.fn(d)
		if code != 400 || !strings.Contains(answer, "cannot be changed now") || fn.DeployingID != "" || !fn.Network.Restrictive() || fn.LastError == "" ||
			!reflect.DeepEqual(e.cluster.policy(d), pol) || depImage(e.cluster.get("fn-p", d)) != image {
			t.Fatalf("%s: %d %s, claim %q, record %+v, policy %v", stage, code, answer, fn.DeployingID, fn.Network, e.cluster.policy(d))
		}
	}
	kept("an update to the open internet", "PATCH", path+"/"+d, `{"network":null}`)
	kept("a rollback to the open internet", "POST", path+"/"+d+"/rollback", `{"deploymentId":"`+open+`"}`)
	kept("an update to rules that keep nothing out, with another image", "PATCH", path+"/"+d, `{"image":"nginx:9","network":{}}`)
	// Its rules left alone: the update goes on without a policy write, under the deny that is there.
	writes := e.cluster.policyWrites()
	if code, body := e.raw("owner-p", "PATCH", path+"/"+d, `{"image":"nginx:2"}`); code != 200 || !e.settle(d, false) {
		t.Fatalf("an image change under the same rules: %d %s", code, body)
	}
	if fn := e.fn(d); fn.Image != "nginx:2" || depImage(e.cluster.get("fn-p", d)) != "nginx:2" || !e.cluster.denies(d) || e.cluster.policyWrites() != writes {
		t.Fatalf("after the image change: %+v, policy %v, %d policy writes (were %d)", fn.Snapshot, e.cluster.policy(d), e.cluster.policyWrites(), writes)
	}
	// Other rules that keep something out are refused before anything is asked of the cluster, as on any cluster
	// that refused a policy within the minute.
	if code, body := e.raw("owner-p", "PATCH", path+"/"+d, `{"network":{"denyOut":["192.0.2.0/24"]}}`); code != 400 || !strings.Contains(body, "does not let the portal write them") || e.fn(d).DeployingID != "" {
		t.Fatalf("another deny: %d %s", code, body)
	}

	// The cluster takes policies again: the change goes through, and the policy follows.
	e.cluster.policyVerb = true
	clock = clock.Add(functionEgressRecheck)
	if code, body := e.raw("owner-p", "PATCH", path+"/"+d, `{"network":null}`); code != 200 || !e.settle(d, false) || e.fn(d).Network != nil || e.cluster.denies(d) {
		t.Fatalf("the open internet once policies are taken again: %d %s, record %+v, policy %v", code, body, e.fn(d).Network, e.cluster.policy(d))
	}

	// A Deployment that is gone took its policy with it. The function is applied again with the policy of its rules,
	// also within the minute after a refusal: without it a deny would hold nothing.
	if code, _ := e.call("owner-p", "PATCH", path+"/"+d, `{"network":{"denyOut":["198.51.100.0/24"]}}`); code != 200 || !e.settle(d, false) {
		t.Fatal(code)
	}
	_ = e.cluster.DeleteCR(e.ctx, "", "", "", "fn-p", d)
	if e.cluster.policy(d) != nil {
		t.Fatal("the policy outlived its Deployment")
	}
	e.h.egressRefused("svc", errors.New("refused a moment ago"))
	e.sync()
	if e.cluster.get("fn-p", d) == nil || !e.cluster.denies(d) {
		t.Fatalf("applied again: Deployment %v, policy %v", e.cluster.get("fn-p", d) != nil, e.cluster.policy(d))
	}
	// One whose rules keep nothing out comes back also where the cluster refuses policies: the policy on its record
	// is gone, so there is none to replace.
	clock = clock.Add(functionEgressRecheck)
	o := e.ready(`{"name":"o","image":"nginx:1","network":{"allowOut":["203.0.113.9"]}}`)
	if e.fn(o).EgressPolicyAt == nil {
		t.Fatal("o has no policy on record")
	}
	_ = e.cluster.DeleteCR(e.ctx, "", "", "", "fn-p", o)
	e.cluster.policyVerb = false
	clock = clock.Add(functionEgressRecheck)
	e.sync()
	if e.cluster.get("fn-p", o) == nil || e.cluster.policy(o) != nil {
		t.Fatalf("applied again without the verb: Deployment %v, policy %v", e.cluster.get("fn-p", o) != nil, e.cluster.policy(o))
	}
}

// A function with no policy on record (made where the cluster refused policies) and an update to a deny whose apply
// wrote the policy and then failed at the Deployment. The way back writes the serving rules over that deny before it
// lets the claim go, also within the minute after a refusal: applied without the write, the deny would stay in force
// under a record that says the open internet, and the deploy sync would never look at it again.
func TestFunctionEgressWrittenByAFailedApply(t *testing.T) {
	e := newFnEnv(t)
	e.set(map[string]any{"maxFunctions": 10})
	clock := time.Now().UTC()
	e.h.fnClock = func() time.Time { return clock }
	d := e.ready(`{"name":"d","image":"nginx:1"}`)
	if e.fn(d).EgressPolicyAt != nil || e.cluster.policy(d) != nil {
		t.Fatal("a policy without the verb")
	}
	e.cluster.policyVerb = true
	clock = clock.Add(functionEgressRecheck)
	e.cluster.mu.Lock()
	e.cluster.beforePolicy = func() {
		e.h.egressRefused("svc", errors.New("refused a moment ago"))
		e.cluster.mu.Lock()
		e.cluster.failOnce = map[string]error{"ApplyCR": &kamajik8s.APIError{Status: http.StatusInternalServerError, Message: "etcd is down"}}
		e.cluster.mu.Unlock()
	}
	e.cluster.mu.Unlock()
	if code, body := e.raw("owner-p", "PATCH", "/project/p/functions/"+d, `{"network":{"denyOut":["198.51.100.0/24"]}}`); code == 200 {
		t.Fatalf("an update whose Deployment write failed: %d %s", code, body)
	}
	if fn := e.fn(d); fn.DeployingID != "" || fn.Network != nil || fn.LastError == "" || e.cluster.policy(d) == nil || e.cluster.denies(d) {
		t.Fatalf("after the failed update: claim %q, record %+v, lastError %q, policy %v", fn.DeployingID, fn.Network, fn.LastError, e.cluster.policy(d))
	}
}

// An update of the rules and of the public endpoint whose mark cannot be written answers the error, but its deployment
// runs and brings the rules: their SET_NETWORK row is written all the same.
func TestFunctionNetworkAuditedBeforeTheMark(t *testing.T) {
	e := newFnEnv(t)
	e.set(map[string]any{"maxFunctions": 10})
	e.cluster.policyVerb = true
	x := e.ready(`{"name":"x","image":"nginx:1"}`)
	e.cluster.mu.Lock()
	e.cluster.fail = map[string]error{"MergePatchCR": &kamajik8s.APIError{Status: http.StatusInternalServerError, Message: "etcd is down"}}
	e.cluster.mu.Unlock()
	if code, body := e.raw("owner-p", "PATCH", "/project/p/functions/"+x, `{"auth":"none","network":{"denyOut":["198.51.100.0/24"]}}`); code == 200 || e.fn(x).DeployingID == "" {
		t.Fatalf("an update whose mark failed: %d %s, claim %q", code, body, e.fn(x).DeployingID)
	}
	for range 50 {
		var events []map[string]any
		if err := e.db.C("auditEvent").Find(e.ctx, pgdoc.M{}, &events); err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			if meta, _ := ev["resourceMetadata"].(map[string]any); meta["verb"] == "SET_NETWORK" && meta["functionId"] == x {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("no SET_NETWORK row for the rules the deployment brings")
}

// A deployment is built on the function as its request read it, and its outbound rules were checked and audited
// against the ones that served then. One built before another deployment's rules became the serving ones is refused at
// its claim: it would bring the old rules back, over a deny too, with no check and no audit row.
func TestFunctionDeploymentBuiltOnOlderRules(t *testing.T) {
	e := newFnEnv(t)
	e.set(map[string]any{"maxFunctions": 10})
	e.cluster.policyVerb = true
	a := e.ready(`{"name":"a","image":"nginx:1"}`)
	stale := e.fn(a)
	if code, _ := e.call("owner-p", "PATCH", "/project/p/functions/"+a, `{"network":{"denyOut":["198.51.100.0/24"]}}`); code != 200 || !e.settle(a, false) {
		t.Fatal(code)
	}
	snap := stale.Snapshot
	snap.Image = "nginx:2"
	err := e.h.startDeployment(e.ctx, e.fs(), &stale, snap, 0, nil, nil, nil)
	if fn := e.fn(a); !errors.Is(err, errFunctionBusy) || fn.DeployingID != "" || !fn.Network.Restrictive() || !e.cluster.denies(a) || depImage(e.cluster.get("fn-p", a)) != "nginx:1" {
		t.Fatalf("a deployment built before the deny served: %v, claim %q, record %+v, policy %v", err, fn.DeployingID, fn.Network, e.cluster.policy(a))
	}
}
