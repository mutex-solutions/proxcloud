package platformlife

import (
	"reflect"
	"testing"
)

func TestObjectStoreLifecycleRefusals(t *testing.T) {
	for name, mark := range map[string]func(*Installation){
		"desired pair only": func(in *Installation) { in.Spec.ObjectStore = &ObjectStoreSpec{Enabled: true} },
		"partial tenant":    func(in *Installation) { in.Status.Components = []ComponentStatus{{Name: "objectstore"}} },
		"internal claim": func(in *Installation) {
			in.Status.Volumes = []Volume{{Component: "objectstore-internal", PVC: "private/claim"}}
		},
		"off but retained": func(in *Installation) {
			in.Spec.ObjectStore = &ObjectStoreSpec{}
			in.Status.Volumes = []Volume{{Component: "objectstore"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := validInstallation(t)
			mark(in)
			if p, err := PlanFor(in, ""); err != nil || len(p.Blocking) == 0 || len(p.Changes) != 0 || p.Upgrade != nil || p.Replacement != nil {
				t.Errorf("unavailable pair was not blocked in plan: %v", err)
			}
			checks := (Preflight{Installation: in}).Run(t.Context())
			if len(checks) != 1 || OK(checks) || checks[0].ID != CodeObjectStorePreserved {
				t.Fatalf("preflight: %+v", checks)
			}
			for _, kind := range []string{RunApply, RunRemove} {
				p := newPlatform(t, kind)
				p.mutate(func(r *Run, in *Installation, _ *Secrets) { mark(in); r.Confirmed = true })
				if kind == RunRemove {
					p.upTo(StageRemoveSecrets)
				}
				_, before, creds := p.state.snapshot()
				if end := p.once(); end != "fail:object_store_preserved" || p.disabled != 0 || p.k8sWrites() != 0 || len(p.pve.writes) != 0 {
					t.Errorf("%s: %s, disabled=%d, Kubernetes=%d, PVE=%d", kind, end, p.disabled, p.k8sWrites(), len(p.pve.writes))
				}
				_, after, kept := p.state.snapshot()
				if !reflect.DeepEqual(before.Spec, after.Spec) || !reflect.DeepEqual(creds, kept) || !reflect.DeepEqual(before.Status.Components, after.Status.Components) || !reflect.DeepEqual(before.Status.Volumes, after.Status.Volumes) {
					t.Fatal("a failed resume discarded installation state")
				}
			}
		})
	}
}

func TestObjectStorePreserveSettings(t *testing.T) {
	on := ObjectStoreSpec{Enabled: true, TenantSizeGiB: 100, InternalCapacityGiB: 50, Host: "s3.example.org"}
	off := on
	off.Enabled = false
	for _, prev := range []*ObjectStoreSpec{nil, {}, &off, &on} {
		stored := Spec{ObjectStore: prev}
		for _, req := range []*ObjectStoreSpec{nil, prev} {
			s := Spec{ObjectStore: req}
			if err := s.PreserveObjectStore(&stored); err != nil || !reflect.DeepEqual(s.ObjectStore, prev) || (prev != nil && s.ObjectStore == prev) {
				t.Fatal("settings changed or aliased on PUT", err)
			}
		}
		if prev == nil || !prev.Enabled {
			in := validInstallation(t)
			in.Spec.ObjectStore = prev
			if p, err := PlanFor(in, ""); err != nil || len(p.Blocking) != 0 || len(p.Changes) == 0 {
				t.Fatal("legacy plan changed", err)
			}
		}
	}
}
