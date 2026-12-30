package functionarchive

import (
	"context"
	"errors"
	"os"
	"testing"
)

func fixedCanaries() CanarySet {
	return CanarySet{"10.1.0.1:443", "10.1.0.2:9000", "10.1.0.3:443", "10.1.0.4:10250", "10.1.0.5:6443", "10.1.0.6:8080", "192.0.2.1:443"}
}
func TestFunctionBuildProbeCanaries(t *testing.T) {
	ctx := t.Context()
	c := fixedCanaries()
	calls := 0
	positive := func(context.Context, string) error { calls++; return nil }
	if c.measure(ctx, positive, false) != nil || calls != 8 {
		t.Fatal("missing reference")
	}
	blocked := func(_ context.Context, a string) error {
		if a == c.Public {
			return nil
		}
		return os.ErrDeadlineExceeded
	}
	if err := c.measure(ctx, blocked, true); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		where string
		fail  error
	}{{c.Store, errors.New("refused")}, {c.Function, nil}, {c.Public, os.ErrDeadlineExceeded}, {"192.0.2.1:25", nil}} {
		f := func(ctx context.Context, a string) error {
			if a == tc.where {
				return tc.fail
			}
			return blocked(ctx, a)
		}
		if c.measure(ctx, f, true) == nil {
			t.Fatal(tc)
		}
	}
	cc, cancel := context.WithCancel(ctx)
	cancel()
	if c.measure(cc, blocked, true) == nil {
		t.Fatal("cancellation counted as a deny")
	}
	if c.measure(ctx, blocked, false) == nil {
		t.Fatal("missing reference counted as a deny")
	}
	for _, v := range []string{"", "127.0.0.1:443", "169.254.169.254:443", "internal.invalid:443", "10.1.0.3:444", c.KubernetesAPI} {
		q := c
		q.Portal = v
		if q.Validate() == nil {
			t.Fatal(v)
		}
	}
}
