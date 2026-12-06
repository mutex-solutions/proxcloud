//go:build integration

package project

import (
	"net/http"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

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
