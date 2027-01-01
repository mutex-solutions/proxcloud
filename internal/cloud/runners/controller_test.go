package runners

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
)

func TestRunnerControllerFairnessAcrossPagesAndInstallations(t *testing.T) {
	s := newControllerState()
	var noisy []PoolWork
	for i := range ControllerPage {
		noisy = append(noisy, PoolWork{PoolID: fmt.Sprintf("p%02d", i), ProjectID: "project-a", InstallationID: 1})
	}
	if err := s.addPage(noisy, now, time.Second); err != nil || s.after != "p63" {
		t.Fatalf("page cursor: %q %v", s.after, err)
	}
	// Pools of one installation run side by side, but quiet ones leave a worker for a pool with a VM on its way.
	if got := s.take(now, 4); !reflect.DeepEqual(got, noisy[:3]) {
		t.Fatalf("quiet pools of one installation: %+v", got)
	}
	quiet := PoolWork{PoolID: "z01", ProjectID: "project-b", InstallationID: 2}
	boot := PoolWork{PoolID: "z02", ProjectID: "project-a", InstallationID: 1, Pending: true}
	if !s.shouldRead(now) || s.addPage([]PoolWork{quiet, boot}, now, time.Second) != nil || s.after != "" {
		t.Fatal("later pages starved behind installation work")
	}
	quiet.Turn, boot.Turn = ShortReceive, ShortReceive
	if got := s.take(now, 4); !reflect.DeepEqual(got, []PoolWork{boot}) {
		t.Fatalf("a pool with a VM on its way waited for quiet polls: %+v", got)
	}
	s.finish(now, time.Second, passResult{work: noisy[0]})
	if got := s.take(now, 4); !reflect.DeepEqual(got, []PoolWork{quiet}) {
		t.Fatalf("other installation did not get the next turn: %+v", got)
	}
	s.finish(now, time.Second, passResult{work: noisy[1]})
	next := noisy[3]
	next.Turn = ShortReceive
	if got := s.take(now, 4); !reflect.DeepEqual(got, []PoolWork{next}) {
		t.Fatalf("round robin: %+v", got)
	}
}

// heldSession is GitHub's queue without a message: it holds each poll for about 50 seconds.
type heldSession struct{ runnerSessionFake }

func (*heldSession) GetMessage(ctx context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(longPoll):
		return nil, nil
	}
}

// Quiet pools of the same organization hold their polls while one pool brings a VM up over several passes. The VM must be
// ready long before BootWait, and every quiet pool must still get its turn within about a minute.
func TestRunnerControllerBootsBesideQuietPools(t *testing.T) {
	for _, quiet := range []int{1, 3, 6, 12} {
		t.Run(fmt.Sprint(quiet), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				var mu sync.Mutex
				start := time.Now()
				boots, ready, polls := 0, time.Duration(0), map[string][]time.Time{}
				c := Controller{
					Source: workSourceFunc(func(context.Context, string, int) ([]PoolWork, error) {
						mu.Lock()
						defer mu.Unlock()
						var page []PoolWork
						for i := range quiet {
							page = append(page, PoolWork{PoolID: fmt.Sprintf("a%02d", i), ProjectID: "p", InstallationID: 1})
						}
						return append(page, PoolWork{PoolID: "boot", ProjectID: "p", InstallationID: 1, Pending: boots < 5}), nil
					}),
					Pass: func(ctx context.Context, work PoolWork) error {
						mu.Lock()
						polls[work.PoolID] = append(polls[work.PoolID], time.Now())
						mu.Unlock()
						session := ScaleSession{sdk: &heldSession{}, set: 42, fence: allowRunner, until: time.Now().Add(time.Hour), ReceiveTimeout: work.Turn}
						if _, err := session.Poll(ctx, 42, 0, 1); !errors.Is(err, ErrNoMessage) {
							return err
						}
						if work.PoolID == "boot" { // reserve and clone, lease, boot, register, online
							mu.Lock()
							if boots++; boots == 5 {
								ready = time.Since(start)
							}
							mu.Unlock()
						}
						return nil
					},
				}
				done := make(chan error, 1)
				go func() { done <- c.Run(ctx) }()
				time.Sleep(10 * time.Minute)
				stop()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if ready == 0 || ready > 90*time.Second {
					t.Errorf("the VM needed %s beside %d quiet pools", ready, quiet)
				}
				for id, at := range polls {
					for i := 1; i < len(at); i++ {
						if gap := at[i].Sub(at[i-1]); gap > 2*longPoll {
							t.Errorf("pool %s was not polled for %s", id, gap)
						}
					}
					if per := time.Since(start) / time.Duration(len(at)); id != "boot" && (len(at) < 2 || per < 40*time.Second) {
						t.Errorf("pool %s started a pass every %s: too many requests", id, per)
					}
				}
			})
		})
	}
}

func TestRunnerControllerRetryAfterSharedButOrdinaryFailuresAreLocal(t *testing.T) {
	s := newControllerState()
	a := PoolWork{PoolID: "a", ProjectID: "x", InstallationID: 1}
	b := PoolWork{PoolID: "b", ProjectID: "y", InstallationID: 1}
	c := PoolWork{PoolID: "c", ProjectID: "z", InstallationID: 2}
	interval := 5 * time.Second
	for n := 1; n <= 8; n++ {
		s.finish(now, interval, passResult{a, ErrConflict})
		want := min(5*time.Minute, interval<<uint(n-1))
		if got := s.pool[a.PoolID].until.Sub(now); got != want || len(s.installations) != 0 {
			t.Fatalf("retry %d: got %s, want %s", n, got, want)
		}
	}
	s.finish(now, interval, passResult{a, &RetryAfterError{After: 8 * time.Minute}})
	if err := s.addPage([]PoolWork{a, b, c}, now, interval); err != nil {
		t.Fatal(err)
	}
	bHost := b
	bHost.HostOnly = true
	if got := s.take(now, 4); !reflect.DeepEqual(got, []PoolWork{bHost, c}) {
		t.Fatalf("did not share the provider delay or blocked other installation: %+v", got)
	}
	s.finish(now, interval, passResult{bHost, nil})
	s.finish(now, interval, passResult{c, nil})
	clock := now.Add(time.Minute)
	if err := s.addPage([]PoolWork{a}, clock, interval); err != nil {
		t.Fatal(err)
	}
	aHost := a
	aHost.HostOnly = true
	if got := s.take(clock, 4); !reflect.DeepEqual(got, []PoolWork{aHost}) {
		t.Fatalf("did not dispatch the deadline check during the provider hold: %+v", got)
	}
	f := runtimeFixture(t)
	f.v.State, f.v.Runtime, f.v.RunnerID, f.v.Attachment = Busy, Registered, 42, f.a
	f.v.Job = &Job{Deadline: clock}
	err := ReconcileRuntimeHost(t.Context(), f.p, f.v, f, func(_, next VM) error {
		f.v = next
		return nil
	}, func() time.Time { return clock })
	if !errors.Is(err, ErrVMPending) || f.clean != 1 || f.v.State != Removing || f.releases != 0 {
		t.Fatalf("job cutoff did not trigger host cleanup while retaining registration: %v, VM %s, cleanup %d", err, f.v.State, f.clean)
	}
	s.finish(clock, interval, passResult{aHost, nil})
	if err := s.addPage([]PoolWork{a}, clock.Add(interval), interval); err != nil {
		t.Fatal(err)
	}
	if got := s.take(clock.Add(interval), 4); len(got) != 0 {
		t.Fatalf("host work was not bounded: %+v", got)
	}
	at := now.Add(8 * time.Minute)
	if err := s.addPage([]PoolWork{a, b}, at, interval); err != nil {
		t.Fatal(err)
	}
	if got := s.take(at, 4); !reflect.DeepEqual(got, []PoolWork{a, b}) {
		t.Fatalf("did not resume after Retry-After: %+v", got)
	}
	s.finish(at, interval, passResult{a, nil})
	if s.pool[a.PoolID].tries != 0 {
		t.Fatal("success did not reset failure streak")
	}
}

type workSourceFunc func(context.Context, string, int) ([]PoolWork, error)

func (f workSourceFunc) RunnerWork(ctx context.Context, after string, limit int) ([]PoolWork, error) {
	return f(ctx, after, limit)
}

func TestRunnerControllerDrainsWorkersOnContextCancellation(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ready, cleaned, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	c := Controller{
		Interval: 5 * time.Millisecond,
		Source: workSourceFunc(func(context.Context, string, int) ([]PoolWork, error) {
			return []PoolWork{{PoolID: "a", ProjectID: "b", InstallationID: 1}}, nil
		}),
		Pass: func(ctx context.Context, _ PoolWork) error {
			close(ready)
			<-ctx.Done()
			close(cleaned)
			return ctx.Err()
		},
	}
	go func() { done <- c.Run(ctx) }()
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("worker never claimed a pass")
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-cleaned:
		default:
			t.Fatal("controller returned before its worker")
		}
	case <-time.After(time.Second):
		t.Fatal("worker was not canceled")
	}
	if err := (Controller{}).Run(t.Context()); !errors.Is(err, ErrBlocked) {
		t.Fatal("misconfigured controller started")
	}
}

func TestRunnerControllerLogsTheFailedCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var out bytes.Buffer
	page := []PoolWork{{PoolID: "pool-1", ProjectID: "p", InstallationID: 1}}
	c := Controller{Source: workSourceFunc(func(context.Context, string, int) ([]PoolWork, error) { return page, nil }), Interval: time.Millisecond, Log: slog.New(slog.NewTextHandler(&out, nil)),
		Pass: func(context.Context, PoolWork) error {
			time.AfterFunc(20*time.Millisecond, cancel)
			// What Proxmox or a proxy answers can repeat a credential: only the status may be logged.
			return Refused("admission", Refused("node pve1", &pve.APIError{Status: 403, Message: "token dummy-credential", Errors: map[string]string{"secret": "dummy-credential"}}))
		}}
	if err := c.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "pool=pool-1") || !strings.Contains(s, ErrBlocked.Error()+": admission: node pve1: Proxmox HTTP 403") || strings.Contains(s, "dummy-credential") {
		t.Fatalf("the refusal does not name its check alone: %s", s)
	}
}

func TestReasonNamesOnlyKnownChecks(t *testing.T) {
	raw := errors.New("dummy-credential")
	for _, c := range []struct {
		err  error
		want string
	}{
		{nil, ""}, {raw, ""}, {ErrVMPending, ""}, {errors.Join(ErrVMPending, raw), ""},
		{fmt.Errorf("%w: %w", ErrBlocked, raw), ErrBlocked.Error()},
		{Refused("pool", raw), ErrBlocked.Error() + ": pool"},
		{Refused("pool", fmt.Errorf("%w: %w", ErrBlocked, raw)), ErrBlocked.Error() + ": pool"},
		{Refused("group", &githubapp.StatusError{Status: 429}), ErrBlocked.Error() + ": group: GitHub HTTP 429"},
		{errors.Join(raw, Held("boot", &pve.RunnerCheckError{Check: "the VM's firewall rules"})), ErrVMPending.Error() + ": boot: the VM's firewall rules"},
	} {
		if got := Reason(c.err); got != c.want {
			t.Errorf("%v: %q, want %q", c.err, got, c.want)
		}
	}
	if err := Held("boot", Refused("x", nil)); !errors.Is(err, ErrVMPending) || errors.Is(err, ErrBlocked) {
		t.Error("a wait must stay a wait")
	}
}
