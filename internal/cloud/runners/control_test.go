package runners

import "testing"

func TestRunnerControlQuiescentAndDoesNotAdopt(t *testing.T) {
	p := fixture(t)
	p.State, p.ScaleSetID = Paused, 0
	p.Binding.GrantRevision = "current"
	if p.RequestResume(1) == nil || p.RequestDelete(1, false) == nil {
		t.Fatal("a pool with live slots admitted a quiescent control")
	}
	if err := p.RequestResume(0); err != nil || p.Control != ResumePool || p.State != Paused || p.Want(5) != 0 {
		t.Fatalf("resume request performed activation: %+v %v", p, err)
	}
	a := Admission{Binding: p.Binding, ScaleSetID: 123, PoolLimit: 4, SiteLimit: 10, Effective: 2, VMQualified: true}
	if p.FinishResume(0, a, now) == nil || p.ScaleSetID != 0 {
		t.Fatal("activation adopted an unrecorded set")
	}
	p.SetCreatePending = true
	if p.RequestDelete(0, true) == nil || p.RequestResume(0) == nil {
		t.Fatal("an ambiguous create lost its reservation")
	}
	p.SetCreatePending = false
	if err := p.ReplaceSet(123, 0); err != nil {
		t.Fatal(err)
	}
	a.Candidate = candidate()
	a.Binding.GrantRevision = "replaced"
	if p.FinishResume(0, a, now) == nil {
		t.Fatal("a replacement project grant silently activated a set")
	}
	a.Binding.GrantRevision = "current"
	if err := p.FinishResume(0, a, now); err != nil || p.State != Active || p.Control != "" || p.ScaleSetID != 123 {
		t.Fatalf("owned set did not activate: %+v %v", p, err)
	}
	if p.RequestDelete(1, false) == nil || p.RequestDelete(1, true) != nil || p.Control != DeletePool || p.State != Draining || p.Want(5) != 0 {
		t.Fatal("project teardown did not queue drain without granting capacity")
	}
}
