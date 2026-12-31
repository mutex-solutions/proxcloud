package runners

import (
	"fmt"
	"math"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 31, 23, 50, 0, 0, time.UTC)

func fixture(t *testing.T) Pool {
	t.Helper()
	c := DefaultConfig()
	c.Name = "linux-x64"
	c.Organization = "acme"
	c.ServiceID = "pve"
	c.FlavorID = "m"
	c.Max = 4
	b := Binding{ProjectID: "project", Organization: c.Organization, Group: c.Group, InstallationID: 1, GroupID: 2, AdminVerified: true, PrivateOnly: true, CheckedAt: now}
	p, err := NewPool("pool", "project", c, Size{2, 8192, 40}, b, 4, now)
	if err != nil {
		t.Fatal(err)
	}
	if p.ReplaceSet(42, 0) != nil || p.Activate(b, 4, now) != nil {
		t.Fatal("activation")
	}
	return p
}

func TestAdmission(t *testing.T) {
	p := fixture(t)
	for _, change := range []func(*Binding){func(b *Binding) { b.AdminVerified = false }, func(b *Binding) { b.PrivateOnly = false }, func(b *Binding) { b.ProjectID = "other" }, func(b *Binding) { b.Organization = "other" }, func(b *Binding) { b.Group = "other" }, func(b *Binding) { b.GroupID++ }, func(b *Binding) { b.InstallationID++ }, func(b *Binding) { b.CheckedAt = now.Add(-5 * time.Minute) }, func(b *Binding) { b.CheckedAt = now.Add(time.Second) }} {
		b := p.Binding
		change(&b)
		if p.Activate(b, 4, now) != ErrBlocked {
			t.Fatalf("accepted %+v", b)
		}
	}
	if p.Want(4) != 1 {
		t.Fatal("floor")
	}
	p.MinIdle = 0
	if p.Want(4) != 0 {
		t.Fatal("cold start")
	}
	p.MinIdle = 1
	p.Assigned = math.MaxInt
	if p.Want(4) != 4 || p.Want(2) != 2 || p.Want(-1) != 0 {
		t.Fatal("clamp")
	}
	p.Drain(1)
	if p.Want(4) != 0 || p.Activate(p.Binding, 4, now) == nil {
		t.Fatal("resumed during drain")
	}
	p.Drain(0)
	if p.State != Draining || p.finishDrain(1) == nil {
		t.Fatal("paused before the queue and VM ledger were drained")
	}
	if p.finishDrain(0) != nil || p.State != Paused || p.Activate(p.Binding, 3, now) == nil {
		t.Fatal("site cap")
	}
}

func online(t *testing.T, p Pool, n int) VM {
	t.Helper()
	v, err := p.Reserve(fmt.Sprint(n), 0, 4, now)
	if err != nil {
		t.Fatal(err)
	}
	if v.Online(99) == nil || v.RecordClone(n, "uuid") != nil || v.RecordClone(n, "other") == nil || v.Online(int64(n)) != nil {
		t.Fatal("clone identity")
	}
	return v
}

func TestTwentyJobsNeverAFifthVM(t *testing.T) {
	for _, floor := range []int{0, 1} {
		p := fixture(t)
		p.MinIdle = floor
		var vms []VM
		for n := 1; n <= 20; n++ {
			id := int64(100000001 + (n-1)*2)
			m := Message{ScaleSetID: 42, ID: id, Assigned: 5, Running: 3}
			if p.Apply(m, vms, now) != nil || p.Waiting() != 2 {
				t.Fatal("statistic")
			}
			// Losing the session after storing does not repeat events or move the cursor.
			if p.Acknowledged == id || p.Apply(m, vms, now) != nil || p.Acknowledge(42, id) != nil {
				t.Fatal("cursor")
			}
			for Live(vms) < 4 {
				num := len(vms) + 1
				v, err := p.Reserve(fmt.Sprint(num), Live(vms), 4, now)
				if err != nil {
					t.Fatal(err)
				}
				if v.RecordClone(num, "uuid") != nil || v.Online(int64(num)) != nil {
					t.Fatal("boot")
				}
				vms = append(vms, v)
			}
			v := &vms[n-1]
			e := Event{v.RunnerName, 22, fmt.Sprint(n), now}
			done := e
			done.At = now.Add(time.Second)
			m.ID++
			m.Started = []Event{e}
			m.Completed = []Event{done}
			if p.Apply(m, vms, now) != nil || v.Job.Minutes() != 1 || v.State != Removing || p.Apply(m, vms, now) != nil || p.Acknowledge(42, m.ID) != nil {
				t.Fatal("batch")
			}
			if _, err := p.Reserve("fifth", Live(vms), 4, now); err == nil {
				t.Fatal("fifth while deleting")
			}
			if v.ConfirmDeleted(v.VMID, "other") == nil || Live(vms) != 4 || v.ConfirmDeleted(v.VMID, v.UUID) != nil || Live(vms) != 3 {
				t.Fatal("release")
			}
		}
	}
}

func TestEvidenceAndRedelivery(t *testing.T) {
	p := fixture(t)
	vms := []VM{online(t, p, 1)}
	e := Event{vms[0].RunnerName, 1, "job", now}
	end := e
	end.At = time.Time{}
	m := Message{ScaleSetID: 42, ID: 100000001, Started: []Event{e}, Completed: []Event{end}}
	if p.Apply(m, vms, now) != nil || vms[0].Job.Minutes() != 0 {
		t.Fatal("unproven time")
	}
	m.ID++
	m.Started = nil
	m.Completed[0].At = now.Add(20 * time.Minute)
	if p.Apply(m, vms, now) == nil || p.Acknowledge(42, m.ID-1) != nil || p.Apply(m, vms, now.Add(time.Hour)) != nil || vms[0].Job.Minutes() != 20 {
		t.Fatal("late correction")
	}
	m.ID++
	m.Completed[0].At = now.Add(time.Hour)
	if p.Acknowledge(42, m.ID-1) != nil || p.Apply(m, vms, now) != nil || vms[0].Job.Minutes() != 20 {
		t.Fatal("duplicate changed total")
	}
	p.Drain(0)
	if p.finishDrain(0) == nil || p.Acknowledge(42, m.ID) != nil || p.finishDrain(0) != nil || p.ReplaceSet(43, 0) != nil || p.Stored != 0 || p.Acknowledged != 0 || p.Apply(m, vms, now) == nil {
		t.Fatal("set reset")
	}
}

func TestDeadlineAndAtomicity(t *testing.T) {
	for _, delay := range []time.Duration{0, 6 * time.Hour} {
		p := fixture(t)
		vms := []VM{online(t, p, 1)}
		v := &vms[0]
		e := Event{v.RunnerName, 1, "job", now.Add(delay)}
		bad := e
		bad.JobID = "second"
		m := Message{ScaleSetID: 42, ID: 1, Started: []Event{e, bad}}
		if p.Apply(m, vms, now) == nil || p.Stored != 0 || v.State != Idle {
			t.Fatal("partial commit")
		}
		m.Started = m.Started[:1]
		if p.Apply(m, vms, now) != nil || v.RetireIdle(v.RunnerID) == nil || v.Job.Minutes() != 0 {
			t.Fatal("busy")
		}
		if !v.Expire(now.Add(12*time.Hour)) || v.Job.Lost != (delay != 0) {
			t.Fatal("deadline")
		}
		e.At = now.Add(12 * time.Hour)
		m.ID++
		m.Started = nil
		m.Completed = []Event{e}
		if p.Acknowledge(42, 1) != nil || p.Apply(m, vms, now) != nil {
			t.Fatal("late completion")
		}
		want := 390
		if delay != 0 {
			want = 0
		}
		if v.Job.Minutes() != want {
			t.Fatalf("minutes %+v", v.Job)
		}
	}
}

func TestRunnerBootFailureBackoffClearsOnJobStart(t *testing.T) {
	p := fixture(t)
	p.noteBootFailure(now)
	p.noteBootFailure(now)
	if _, err := p.Reserve("next", 0, p.Max, now); err != nil {
		t.Fatal("backed off before three failures", err)
	}
	p.noteBootFailure(now)
	if p.BootFailures != 3 || p.ReserveAfter.Sub(now) != 2*ControllerInterval {
		t.Fatal("third failure did not record the first retry delay", p.BootFailures, p.ReserveAfter)
	}
	if _, err := p.Reserve("next", 0, p.Max, now); err != ErrBlocked {
		t.Fatal("new reservation bypassed retry delay", err)
	}
	for range 12 {
		p.noteBootFailure(now)
	}
	if p.ReserveAfter.Sub(now) != 5*time.Minute {
		t.Fatal("backoff never capped", p.ReserveAfter)
	}
	vms := []VM{{PoolID: p.ID, RunnerName: "next", State: Starting, Runtime: HandoffIntent, RunnerID: 42, ScaleSetID: p.ScaleSetID}}
	m := Message{ID: 1, ScaleSetID: p.ScaleSetID, Started: []Event{{RunnerName: "next", JobID: "job", RunID: 2}}, RunnerIDs: map[string]int64{"next": 42}}
	if err := p.Apply(m, vms, now); err != nil || p.BootFailures != 0 || !p.ReserveAfter.IsZero() {
		t.Fatal("a ready runner did not clear boot backoff", err)
	}
}
