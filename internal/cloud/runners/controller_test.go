package runners

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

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
	if got := s.take(now, 4); !reflect.DeepEqual(got, noisy[:1]) {
		t.Fatalf("one installation monopolized parallel workers: %+v", got)
	}
	quiet := PoolWork{PoolID: "z01", ProjectID: "project-b", InstallationID: 2}
	if !s.shouldRead(now) || s.addPage([]PoolWork{quiet}, now, time.Second) != nil || s.after != "" {
		t.Fatal("later pages starved behind installation work")
	}
	if got := s.take(now, 4); !reflect.DeepEqual(got, []PoolWork{quiet}) {
		t.Fatalf("other installation did not get a turn: %+v", got)
	}
	s.finish(now, time.Second, passResult{work: noisy[0]})
	if got := s.take(now, 4); !reflect.DeepEqual(got, noisy[1:2]) {
		t.Fatalf("same-installation round robin: %+v", got)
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
	if got := s.take(now, 4); !reflect.DeepEqual(got, []PoolWork{c}) {
		t.Fatalf("did not share the provider delay or blocked other installation: %+v", got)
	}
	at := now.Add(8 * time.Minute)
	if err := s.addPage([]PoolWork{a, b, c}, at, interval); err != nil {
		t.Fatal(err)
	}
	if got := s.take(at, 4); !reflect.DeepEqual(got, []PoolWork{a}) {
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
			return []PoolWork{{"a", "b", 1}}, nil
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
