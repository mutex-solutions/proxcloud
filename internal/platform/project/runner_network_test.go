package project

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
)

// The mode gates are optional: a record without them keeps the commitment it was approved with.
func TestRunnerNetworkGates(t *testing.T) {
	now := time.Now().UTC()
	doc, manifest := runnerEvidenceFixture(now)
	raw, _ := json.Marshal(doc.Sites[0])
	if strings.Contains(string(raw), "NetworkGates") {
		t.Fatal("approved records change")
	}
	pin := func(d string) bool { return d == manifest }
	gate := runnerGateProof{ID: networkGate(runners.NetworkDHCP), Result: "trial", ReviewRef: "synthetic/fixture-1", MeasuredAt: now.Add(-time.Hour), ValidUntil: now.Add(24 * time.Hour)}
	doc.Sites[0].Nodes[0].NetworkGates = []runnerGateProof{gate}
	read := func(own bool) error {
		b, _ := json.Marshal(doc)
		_, err := readRunnerEvidence(b, map[string]bool{runnerSiteCommitment(doc.Sites[0]): own}, pin, now)
		return err
	}
	if err := read(true); err != nil {
		t.Fatal(err)
	}
	if err := read(false); err == nil {
		t.Fatal("a release list admitted a trial")
	}
	s := doc.Sites[0]
	if !s.networkUntil(runners.NetworkDHCP, now).Equal(gate.ValidUntil) || !s.networkUntil(runners.NetworkStatic, now).IsZero() || !s.networkUntil(runners.NetworkDHCP, gate.ValidUntil).IsZero() {
		t.Fatal("mode window")
	}
	doc.Sites[0].Nodes[0].NetworkGates[0].ValidUntil = now.Add(-time.Minute)
	if err := read(true); err != nil {
		t.Fatalf("an expired network mode closed the whole site: %v", err)
	}
	second := s.Nodes[0]
	second.Node, second.NetworkGates = "pve2", nil
	s.Nodes = append(slices.Clone(s.Nodes), second)
	if !s.networkUntil(runners.NetworkDHCP, now).IsZero() {
		t.Fatal("a mode is offered although one node did not measure it")
	}
}
