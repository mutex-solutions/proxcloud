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

	// The audit rows: one SET_NETWORK per change of the rules (d's update and two rollbacks, c's update), widened on
	// the two that widened them, each to none; the refused ones write none.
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
		if len(rows) >= 4 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	widened := 0
	for _, meta := range rows {
		if meta["widened"] == true {
			widened++
			if meta["network"] != nil || (meta["functionId"] != d && meta["functionId"] != c) {
				t.Errorf("the widened row: %v", meta)
			}
		}
	}
	if len(rows) != 4 || widened != 2 {
		t.Fatalf("SET_NETWORK rows %v: want 4, two of them widened", rows)
	}
}
