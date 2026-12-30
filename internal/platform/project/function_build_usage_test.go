package project

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// Simulate a delayed observation, an inconclusive read and then a lost pod.
// The cache and attempt are serialized separately, as they are in PostgreSQL.
func TestFunctionBuildVerifiedUsageRoundTrip(t *testing.T) {
	start := time.Date(2026, 11, 30, 23, 58, 40, 500000000, time.UTC)
	fn, b := queuedFixture(t, start)
	if !b.admit(fn, nil, 1, start) {
		t.Fatal("admission")
	}
	j := b.job()
	check := func(want int) {
		t.Helper()
		a := b.Attempts[0]
		body, id, err := pgdoc.Marshal(cloud.CloudResource{ID: "row", ServiceID: b.ServiceID, ProjectID: b.ProjectID, ExternalID: sandbox.BuildResourceID(j.AttemptID), Type: cloud.TypeSandbox, CreatedAt: &a.DispatchedAt, Data: a.usage(fn.ID)})
		var row cloud.CloudResource
		if err != nil || pgdoc.Unmarshal(body, id, &row) != nil {
			t.Fatal(err)
		}
		out, err := billingresource.NewSandboxProvider().GetBillingInformation(t.Context(), billingapi.BillingContext{At: start.Add(time.Hour)}, &row)
		if err != nil || want == 0 && len(out) != 0 {
			t.Fatal(err, out)
		}
		if want == 0 {
			return
		}
		if len(out) != 1 || out[0].DeletedAt == nil || out[0].CreatedAt == nil || out[0].DeletedAt.Sub(*out[0].CreatedAt) != time.Duration(want)*time.Minute || out[0].ResourceID != sandbox.BuildResourceID(j.AttemptID) {
			t.Fatal(out)
		}
	}
	check(0)
	o := FunctionBuildObservation{AttemptID: j.AttemptID, Destination: j.Destination, PodUID: "uid", RunningSince: start}
	if !b.observe(o, start.Add(time.Second)) {
		t.Fatal("unknown phase")
	}
	check(0)
	verified := start.Add(time.Minute + time.Nanosecond)
	o.VerifiedThrough = verified
	if !b.observe(o, verified) {
		t.Fatal("running")
	}
	check(2)
	body, id, err := pgdoc.Marshal(b)
	b = &buildRecord{}
	if err != nil || pgdoc.Unmarshal(body, id, b) != nil {
		t.Fatal(err)
	}
	o.VerifiedThrough = time.Time{}
	if !b.observe(o, start.Add(5*time.Minute)) {
		t.Fatal("unknown")
	}
	check(2)
	b.State = functionBuildSuperseded
	o.Missing = true
	if !b.observe(o, start.Add(time.Hour)) || !b.Attempts[0].EndedAt.Equal(verified) {
		t.Fatal("missing pod advanced usage")
	}
	check(2)
}
