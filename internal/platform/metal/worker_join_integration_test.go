package metal_test

import (
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// One token at a time, one approved request for ever, and no way back to a second script once access may exist.
func TestWorkerJoinLedger(t *testing.T) {
	ctx, db, s, l, _, c, hold := plannedWorker(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, metal.ErrConflict) {
			t.Fatal(what, err)
		}
	}
	until := time.Now().Add(30 * time.Minute)
	_, err := s.IssueWorkerJoin(ctx, hold, "aaaaaa", until, "operator")
	refused("a token for a plan", err)
	bound, err := s.BeginWorkerBinding(ctx, hold, c, 5, netip.MustParseAddr("192.0.2.5"), "operator")
	if err != nil || !bound {
		t.Fatal(bound, err)
	}
	if bound, err := s.BeginWorkerBinding(ctx, hold, c, 6, netip.MustParseAddr("192.0.2.5"), "operator"); err != nil || bound {
		t.Fatal("a repeated bind reports a change", bound, err)
	}
	exec(`UPDATE project SET doc=jsonb_set(doc,'{status}','"DISABLED"') WHERE id='p'`)
	_, err = s.IssueWorkerJoin(ctx, hold, "aaaaaa", until, "operator")
	refused("a token for a disabled project", err)
	exec(`UPDATE project SET doc=jsonb_set(doc,'{status}','"ENABLED"') WHERE id='p'`)
	hold, err = s.IssueWorkerJoin(ctx, hold, "aaaaaa", until, "operator")
	must(err)
	if hold.TokenID != "aaaaaa" || hold.TokenUntil == nil || hold.State != metal.WorkerJoining || hold.NodeName != metal.WorkerNodeName(l.ID) || hold.Endpoint != "192.0.2.5" {
		t.Fatalf("%+v", hold)
	}
	joins := func() int {
		t.Helper()
		rows, err := s.WorkerJoins(ctx)
		must(err)
		return len(rows)
	}
	_, err = s.IssueWorkerJoin(ctx, hold, "bbbbbb", until, "operator")
	refused("a second token beside the first", err)
	refused("ended before its time", s.ExpireWorkerJoin(ctx, hold, false, "x"))
	if joins() != 1 {
		t.Fatal("the loop does not see the join")
	}

	// Nobody ran the script: the machine is bound as before and gets another one.
	exec(`UPDATE metal_worker_intents SET token_until=now()-interval '1 second'`)
	refused("approved after the end", s.ClaimWorkerRequest(ctx, hold, "r1"))
	refused("let go of a token that is still in the cluster", s.ExpireWorkerJoin(ctx, hold, false, "x"))
	must(s.WorkerTokenRevoked(ctx, hold))
	// The pass stopped here: the join has no result, so it stays on the list and gives out no other script.
	if joins() != 1 {
		t.Fatal("a join without a result is not followed any more")
	}
	_, err = s.IssueWorkerJoin(ctx, hold, "bbbbbb", until, "operator")
	refused("a second token before the first one's result", err)
	must(s.ExpireWorkerJoin(ctx, hold, false, "nobody ran it"))
	if now, err := s.WorkerIntent(ctx, l.ID, "w"); err != nil || now.State != metal.WorkerJoining || now.JoinReason != "nobody ran it" || now.TokenRevokedAt == nil || joins() != 0 {
		t.Fatalf("%+v %v", now, err)
	}
	old := hold
	// The cluster did not take the token: the next script need not wait.
	hold, err = s.IssueWorkerJoin(ctx, hold, "dddddd", until, "operator")
	must(err)
	refused("let go of a token that is still in the cluster", s.WithdrawWorkerJoin(ctx, hold, "not taken"))
	must(s.WorkerTokenRevoked(ctx, hold))
	must(s.WithdrawWorkerJoin(ctx, hold, "not taken"))
	if joins() != 0 {
		t.Fatal("a withdrawn join is followed")
	}
	hold, err = s.IssueWorkerJoin(ctx, hold, "bbbbbb", until, "operator")
	must(err)
	if hold.TokenRevokedAt != nil || hold.JoinReason != "" {
		t.Fatalf("%+v", hold)
	}
	refused("approved for the token before", s.ClaimWorkerRequest(ctx, old, "r1"))

	exec(`UPDATE metal_deliveries SET phase='return_held' WHERE lease_id=$1`, l.ID)
	refused("approved for a machine that is returned", s.ClaimWorkerRequest(ctx, hold, "r1"))
	exec(`UPDATE metal_deliveries SET phase='delivered' WHERE lease_id=$1`, l.ID)
	must(s.ClaimWorkerRequest(ctx, hold, "r1"))
	must(s.ClaimWorkerRequest(ctx, hold, "r1"))
	refused("a second request", s.ClaimWorkerRequest(ctx, hold, "r2"))
	refused("a node without the approved request", s.ActivateWorker(ctx, hold, "n1"))
	hold, err = s.WorkerIntent(ctx, l.ID, "w")
	must(err)
	must(s.SetWorkerAccess(ctx, hold, until))
	must(s.WorkerTokenRevoked(ctx, hold))
	if joins() != 1 {
		t.Fatal("the node is not waited for once the token is gone")
	}
	_, err = s.IssueWorkerJoin(ctx, hold, "cccccc", until, "operator")
	refused("another token after an approval", err)

	exec(`UPDATE metal_worker_intents SET token_until=now()-interval '1 second'`)
	must(s.ExpireWorkerJoin(ctx, hold, false, "no node"))
	if now, err := s.WorkerIntent(ctx, l.ID, "w"); err != nil || now.State != metal.WorkerLeaving || now.AccessUntil == nil {
		t.Fatalf("an approved request without a node must leave: %+v %v", now, err)
	}
	refused("active after the end", s.ActivateWorker(ctx, hold, "n1"))
	// That is no detach yet. The operator asks for it, with or without force, and until then nothing is blocked.
	if left, err := s.LeavingWorkers(ctx); err != nil || len(left) != 0 {
		t.Fatal("a detach that nobody asked for", left, err)
	}
	refused("released without a detach", s.ReleaseWorker(ctx, hold))
	for ref, force := range map[string]bool{"OPS-1": true, "OPS-2": false} {
		if out, changed, err := s.DetachWorker(ctx, l.ID, "w", metal.DetachRequest{EvidenceRef: ref, Force: force}, "operator"); err != nil || !changed || out.Detach == nil {
			t.Fatalf("%+v %t %v", out, changed, err)
		}
		exec(`UPDATE metal_worker_intents SET detach=NULL`)
	}
	exec(`UPDATE metal_worker_intents SET state='joining'`)
	must(s.ActivateWorker(ctx, hold, "n1"))
	if now, err := s.BoundWorkerForLease(ctx, l.ID); err != nil || now.State != metal.WorkerActive || now.NodeUID != "n1" || joins() != 0 {
		t.Fatalf("%+v %v", now, err)
	}

	// The kubelet renews its certificate, so the release counts the lifetime of the first one from now.
	exec(`UPDATE metal_worker_intents SET token_until=now()-interval '300 days',access_until=now()+interval '65 days'`)
	_, _, err = s.DetachWorker(ctx, l.ID, "w", metal.DetachRequest{EvidenceRef: "OPS-3", Force: true}, "operator")
	must(err)
	must(s.ReleaseWorker(ctx, hold))
	now, err := s.WorkerIntent(ctx, l.ID, "w")
	must(err)
	if now.State != metal.WorkerReleased || now.AccessUntil == nil || now.AccessUntil.Before(time.Now().Add(365*24*time.Hour)) {
		t.Fatalf("%+v", now)
	}
	// Access that cannot be excluded, but has no known end, is blocked as long as the lease lives.
	for token, want := range map[string]int{"bbbbbb": 1, "": 0} {
		exec(`UPDATE metal_worker_intents SET access_until=NULL,node_uid='',token_id=$1`, token)
		if got, err := s.BlockedEndpoints(ctx, l.ID); err != nil || len(got) != want {
			t.Fatal(token, got, err)
		}
	}
}
