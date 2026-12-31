package runners

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
)

type registrarFake struct {
	scope                                                     RegistrarScope
	pool                                                      Pool
	vm                                                        VM
	set                                                       scaleset.RunnerScaleSet
	nameRef, idRef                                            *scaleset.RunnerReference
	jit                                                       *scaleset.RunnerScaleSetJitRunnerConfig
	status                                                    githubapp.RunnerStatus
	resolveErr, nameErr, idErr, mintErr, removeErr, statusErr error
	resolutions, reads, fences, mints, removes                int
	failFence                                                 int
	cancelAt                                                  string
	cancel                                                    func()
}

func (f *registrarFake) cancelIf(phase string) {
	if f.cancelAt == phase {
		f.cancel()
	}
}
func (f *registrarFake) GetRunnerScaleSetByID(ctx context.Context, id int) (*scaleset.RunnerScaleSet, error) {
	f.reads++
	if int64(id) != f.pool.ScaleSetID {
		return nil, ErrConflict
	}
	f.cancelIf("set")
	return &f.set, nil
}
func (f *registrarFake) GetRunnerByName(ctx context.Context, name string) (*scaleset.RunnerReference, error) {
	if name != f.vm.RunnerName {
		return nil, ErrConflict
	}
	f.cancelIf("name")
	return f.nameRef, f.nameErr
}
func (f *registrarFake) GetRunner(ctx context.Context, id int) (*scaleset.RunnerReference, error) {
	if id != 73 {
		return nil, ErrConflict
	}
	f.cancelIf("id")
	return f.idRef, f.idErr
}
func (f *registrarFake) GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, set int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	f.mints++
	if ctx.Err() != nil || setting.Name != f.vm.RunnerName || setting.WorkFolder != "_work" || set != 42 {
		return nil, ErrConflict
	}
	f.cancelIf("mint")
	return f.jit, f.mintErr
}
func (f *registrarFake) RemoveRunner(ctx context.Context, id int64) error {
	f.removes++
	if ctx.Err() != nil || id != 73 {
		return ErrConflict
	}
	f.cancelIf("remove")
	return f.removeErr
}
func (f *registrarFake) registrar() RunnerRegistrar {
	return sdkRegistrar{resolve: func(context.Context, Pool, VM) (RegistrarScope, registrationSDK, error) {
		f.resolutions++
		f.cancelIf("resolve")
		return f.scope, f, f.resolveErr
	}}
}
func registrarFixture(t *testing.T) *registrarFake {
	t.Helper()
	p := fixture(t)
	p.Binding.GrantRevision = "r1"
	p.Binding.CheckedAt = time.Now().UTC()
	v, err := p.Reserve("slot", 0, 4, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	v.Prepared = true
	v.Cluster = "cluster"
	v.VMID = 100
	v.UUID = "uuid"
	v.Runtime = MintIntent
	v.Placement.ServiceID = p.ServiceID
	v.Attachment = pve.RunnerAttachment{Slot: v.ID, UUID: v.UUID, Cluster: v.Cluster, Lease: "lease", CIDR: "10.20.0.0/24", IP: "10.20.0.2", Gateway: "10.20.0.1", MAC: "02:00:01:02:03:04", Resolver: "1.1.1.1", Deny: "192.0.2.0/24"}
	f := &registrarFake{pool: p, vm: v, set: scaleset.RunnerScaleSet{ID: 42, Name: p.Name, RunnerGroupID: 2, RunnerGroupName: p.Group, Labels: []scaleset.Label{{Name: p.Name}}, RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true}}, jit: &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 73, Name: v.RunnerName, RunnerScaleSetID: 42}, EncodedJITConfig: "opaque-fixture"}}
	f.scope = RegistrarScope{Admission: Admission{Binding: p.Binding, ScaleSetID: 42, VMQualified: true}, Verify: func(ctx context.Context) error {
		f.fences++
		f.cancelIf("fence")
		if f.fences == f.failFence {
			return errors.New("private details")
		}
		return nil
	}, Status: func(ctx context.Context, id int64, name string) (githubapp.RunnerStatus, error) {
		if id != 73 || name != v.RunnerName {
			return githubapp.RunnerStatus{}, ErrConflict
		}
		f.cancelIf("status")
		return f.status, f.statusErr
	}}
	return f
}
func (f *registrarFake) registered() {
	f.vm.Runtime = Registered
	f.vm.RunnerID = 73
	f.vm.State = Idle
	f.vm.RemoveIntent = true
	f.pool.State = Draining
	a, b := *f.jit.Runner, *f.jit.Runner
	f.nameRef = &a
	f.idRef = &b
	f.status.Online = true
}

func TestSDKRegistrarOneJob(t *testing.T) {
	f := registrarFixture(t)
	r := f.registrar()
	ctx := t.Context()
	// An old stored timestamp does not replace or invalidate a fresh private grant.
	f.pool.Binding.CheckedAt = time.Now().Add(-time.Hour)
	j, err := r.Mint(ctx, f.pool, f.vm)
	if err != nil || j.ID != 73 || j.Name != f.vm.RunnerName || j.Encoded != "opaque-fixture" || f.mints != 1 || f.fences != 2 {
		t.Fatal("missing one-shot receipt")
	}
	encoded, _ := json.Marshal(j)
	if strings.Contains(string(encoded)+fmt.Sprintf("%v %#v %+v", j, j, j), j.Encoded) {
		t.Fatal("JIT payload escaped")
	}
	f.registered()
	result, err := r.Observed(ctx, f.pool, f.vm)
	if err != nil || !result.StatusKnown || result.Busy || !result.Online || result.Absent || result.ID != 73 {
		t.Fatal("online evidence")
	}
	if err := r.Remove(ctx, f.pool, f.vm); err != nil || f.removes != 1 || f.resolutions != 3 {
		t.Fatal("missing scoped removal")
	}
	f.nameRef = nil
	f.idRef = nil
	f.idErr = errors.Join(scaleset.NotFoundError, scaleset.RunnerNotFoundError)
	result, err = r.Observed(ctx, f.pool, f.vm)
	if err != nil || result != (Registration{Absent: true}) {
		t.Fatal("exact absence not recognized")
	}
}

func TestSDKRegistrarMintRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*registrarFake)
		mints  int
	}{
		{"stale", func(f *registrarFake) { f.scope.Admission.Binding.CheckedAt = time.Now().Add(-5 * time.Minute) }, 0},
		{"public", func(f *registrarFake) { f.scope.Admission.Binding.PrivateOnly = false }, 0},
		{"revision", func(f *registrarFake) { f.scope.Admission.Binding.GrantRevision = "replacement" }, 0},
		{"installation", func(f *registrarFake) { f.scope.Admission.Binding.InstallationID++ }, 0},
		{"different set", func(f *registrarFake) { f.set.ID++ }, 0},
		{"different group", func(f *registrarFake) { f.set.RunnerGroupID++ }, 0},
		{"label", func(f *registrarFake) { f.set.Labels[0].Name = "other" }, 0},
		{"site", func(f *registrarFake) { f.scope.Admission.VMQualified = false }, 0},
		{"wrong slot", func(f *registrarFake) { f.vm.Attachment.Slot = "another" }, 0},
		{"wrong name", func(f *registrarFake) { f.vm.RunnerName = "operator" }, 0},
		{"no intent", func(f *registrarFake) { f.vm.Runtime = BootIntent }, 0},
		{"already registered", func(f *registrarFake) { f.vm.RunnerID = 73 }, 0},
		{"drained", func(f *registrarFake) { f.pool.State = Draining }, 0},
		{"deadline", func(f *registrarFake) { f.vm.Deadline = time.Now().Add(-time.Second) }, 0},
		{"ambiguous name", func(f *registrarFake) { f.nameErr = errors.New("private details") }, 0},
		{"collision", func(f *registrarFake) { f.nameRef = f.jit.Runner }, 0},
		{"resolver", func(f *registrarFake) { f.resolveErr = errors.New("private details") }, 0},
		{"revoked", func(f *registrarFake) { f.failFence = 1 }, 0},
		{"revoked after effect", func(f *registrarFake) { f.failFence = 2 }, 1},
		{"lost response", func(f *registrarFake) { f.mintErr = errors.New("private details") }, 1},
		{"mismatched name", func(f *registrarFake) { f.jit.Runner.Name = "another" }, 1},
		{"mismatched set", func(f *registrarFake) { f.jit.Runner.RunnerScaleSetID++ }, 1},
		{"missing runner", func(f *registrarFake) { f.jit.Runner = nil }, 1},
		{"missing ID", func(f *registrarFake) { f.jit.Runner.ID = 0 }, 1},
		{"invalid payload", func(f *registrarFake) { f.jit.EncodedJITConfig = "x\n" }, 1},
		{"large payload", func(f *registrarFake) { f.jit.EncodedJITConfig = strings.Repeat("x", 45001) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := registrarFixture(t)
			tc.mutate(f)
			j, err := f.registrar().Mint(t.Context(), f.pool, f.vm)
			if err == nil || j != (JIT{}) || f.mints != tc.mints || strings.Contains(err.Error(), "private details") {
				t.Fatal("unexpected receipt, error disclosure or call count")
			}
		})
	}
}

func TestSDKRegistrarHoldUnprovenDrain(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*registrarFake)
		removes int
	}{
		{"status unknown", func(f *registrarFake) { f.statusErr = errors.New("private details") }, 0},
		{"remote busy", func(f *registrarFake) { f.status.Busy = true }, 0},
		{"local busy", func(f *registrarFake) { f.vm.State = Busy }, 0},
		{"missing intent", func(f *registrarFake) { f.vm.RemoveIntent = false }, 0},
		{"moved", func(f *registrarFake) { f.idRef.RunnerScaleSetID++ }, 0},
		{"foreign name", func(f *registrarFake) { f.nameRef.Name = "another" }, 0},
		{"foreign ID", func(f *registrarFake) { f.nameRef.ID++ }, 0},
		{"bare 404", func(f *registrarFake) { f.nameRef = nil; f.idRef = nil; f.idErr = scaleset.NotFoundError }, 0},
		{"revoked", func(f *registrarFake) { f.failFence = 1 }, 0},
		{"raced pickup", func(f *registrarFake) { f.removeErr = fmt.Errorf("private details: %w", scaleset.JobStillRunningError) }, 1},
		{"uncertain delete", func(f *registrarFake) { f.removeErr = errors.New("private details") }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := registrarFixture(t)
			f.registered()
			tc.mutate(f)
			err := f.registrar().Remove(t.Context(), f.pool, f.vm)
			if err == nil || strings.Contains(err.Error(), "private details") || f.removes != tc.removes {
				t.Fatal("unproven deregistration or retry")
			}
		})
	}
}

func TestSDKRegistrarCancellation(t *testing.T) {
	for _, phase := range []string{"before", "resolve", "set", "name", "id", "status", "fence", "mint", "remove"} {
		t.Run(phase, func(t *testing.T) {
			f := registrarFixture(t)
			r := f.registrar()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.cancelAt = phase
			f.cancel = cancel
			f.cancelIf("before")
			var err error
			if phase == "mint" {
				var j JIT
				j, err = r.Mint(ctx, f.pool, f.vm)
				if j != (JIT{}) {
					t.Fatal("canceled receipt escaped")
				}
			} else {
				f.registered()
				err = r.Remove(ctx, f.pool, f.vm)
			}
			if !errors.Is(err, context.Canceled) || (f.removes > 0) != (phase == "remove") || (f.mints > 0) != (phase == "mint") {
				t.Fatal("canceled operation advanced")
			}
		})
	}
}

func TestSDKRegistrarUncertainIdentity(t *testing.T) {
	f := registrarFixture(t)
	r := f.registrar()
	if got, err := r.Observed(t.Context(), f.pool, f.vm); err == nil || got.Absent {
		t.Fatal("absence inferred for a VM that is not retiring")
	}
	f.vm.State, f.pool.State = Removing, Draining
	f.scope.Admission.VMQualified = false // no placement admission needed for drain
	if got, err := r.Observed(t.Context(), f.pool, f.vm); err != nil || got != (Registration{Absent: true}) {
		t.Fatal("successful empty name lookup did not establish absence")
	}
	f.nameErr = scaleset.NotFoundError
	if got, err := r.Observed(t.Context(), f.pool, f.vm); err == nil || got.Absent {
		t.Fatal("bare 404 accepted as absence for an unhanded mint")
	}
	f.nameErr = nil
	f.nameRef = f.jit.Runner
	f.idRef = f.jit.Runner
	f.jit.Runner.RunnerScaleSetID++
	if _, err := r.Observed(t.Context(), f.pool, f.vm); !errors.Is(err, ErrConflict) {
		t.Fatal("accepted same name in a different set")
	}
	f.jit.Runner.RunnerScaleSetID--
	if got, err := r.Observed(t.Context(), f.pool, f.vm); err != nil || got.ID != 73 || got.Name != f.vm.RunnerName {
		t.Fatal("exact lookup failed")
	}
	f.vm.RemoveIntent = true
	if err := r.Remove(t.Context(), f.pool, f.vm); err == nil || f.removes != 0 {
		t.Fatal("deleted by name alone")
	}
	f.vm.RunnerID = 73
	f.status.Online = true
	if err := r.Remove(t.Context(), f.pool, f.vm); err == nil || f.removes != 0 {
		t.Fatal("removed an unexpected online registration")
	}
	f.status.Online = false
	if err := r.Remove(t.Context(), f.pool, f.vm); err != nil || f.removes != 1 {
		t.Fatal("did not remove the checkpointed offline registration", err)
	}
	f.registered()
	f.statusErr = errors.New("untrusted provider message")
	if got, err := r.Observed(t.Context(), f.pool, f.vm); err == nil || got.StatusKnown || got.Absent {
		t.Fatal("unverified status accepted")
	}
	f.idRef = nil
	f.nameRef = nil
	f.idErr = scaleset.NotFoundError
	if got, err := r.Observed(t.Context(), f.pool, f.vm); err == nil || got.Absent {
		t.Fatal("bare 404 accepted")
	}
}

func TestSDKRegistrarEarlyRemovalRequiresSurplusDecision(t *testing.T) {
	f := registrarFixture(t)
	f.registered()
	f.pool.State, f.vm.ReservedAt = Active, time.Now()
	r := f.registrar()
	if err := r.Remove(t.Context(), f.pool, f.vm); !errors.Is(err, ErrBlocked) || f.removes != 0 {
		t.Fatal("normal idle runner was removed early", err)
	}
	f.vm.RetireReason = IdleSurplus
	f.status.Busy = true
	if err := r.Remove(t.Context(), f.pool, f.vm); !errors.Is(err, ErrConflict) || f.removes != 0 {
		t.Fatal("surplus bypassed busy verification", err)
	}
	f.status.Busy = false
	if err := r.Remove(t.Context(), f.pool, f.vm); err != nil || f.removes != 1 {
		t.Fatal("verified surplus was held to the ordinary idle lifetime", err)
	}
}

func TestSDKRegistrarRemovesWithoutAdmission(t *testing.T) {
	f := registrarFixture(t)
	f.registered()
	f.pool.State, f.vm.State, f.set.RunnerGroupName = Active, Removing, "renamed"
	f.scope.Admission.VMQualified = false
	r := f.registrar()
	if got, err := r.Observed(t.Context(), f.pool, f.vm); err != nil || got.ID != 73 {
		t.Fatal("removal waits for an open site", got, err)
	}
	if err := r.Remove(t.Context(), f.pool, f.vm); err != nil || f.removes != 1 {
		t.Fatal(err)
	}
	f.vm.State = Idle
	if _, err := r.Observed(t.Context(), f.pool, f.vm); !errors.Is(err, ErrBlocked) {
		t.Fatal("a runner in service needs an open site", err)
	}
	f = registrarFixture(t)
	f.scope.Admission.VMQualified = false
	if _, err := f.registrar().Mint(t.Context(), f.pool, f.vm); !errors.Is(err, ErrBlocked) || f.mints != 0 {
		t.Fatal("minted without admission", err)
	}
}
