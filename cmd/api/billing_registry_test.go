package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// Each provider is registered under the row type it bills, and function, registry, bare metal and runner standby rows are billed: without its
// provider the charge skips every row of a type, and what it stands for costs nothing.
func TestBillingRegistry(t *testing.T) {
	reg := billingRegistry(nil, nil)
	for typ, p := range reg {
		if p.Type() != typ {
			t.Errorf("%s is registered under %s", p.Type(), typ)
		}
	}
	if _, ok := reg[cloud.TypeFunction].(*billingresource.FunctionProvider); !ok {
		t.Errorf("no function provider for %s rows: %v", cloud.TypeFunction, reg[cloud.TypeFunction])
	}
	if _, ok := reg[cloud.TypeRegistry].(*billingresource.RegistryProvider); !ok {
		t.Errorf("no container registry provider for %s rows: %v", cloud.TypeRegistry, reg[cloud.TypeRegistry])
	}
	if _, ok := reg[cloud.TypeBaremetalServer].(billingresource.BaremetalProvider); !ok {
		t.Errorf("no provider for %s rows: %v", cloud.TypeBaremetalServer, reg[cloud.TypeBaremetalServer])
	}
	if _, ok := reg[cloud.TypeRunnerStandby].(billingresource.RunnerStandbyProvider); !ok {
		t.Errorf("no runner standby provider for %s rows: %v", cloud.TypeRunnerStandby, reg[cloud.TypeRunnerStandby])
	}
}

// A project that moves to a billing profile that cannot pay is no longer charged. So a new billed type must also hold that
// move, or be named here.
func TestBilledRowsHoldAProjectMove(t *testing.T) {
	// The media library holds a move itself. Sandboxes and functions do not hold one.
	held := append(project.BillableRowTypes(), cloud.TypeMedia, cloud.TypeSandbox, cloud.TypeSandboxSnapshot, cloud.TypeFunction)
	reg := billingRegistry(nil, nil)
	for typ := range reg {
		if !slices.Contains(held, typ) {
			t.Errorf("%s rows are billed and do not hold a move of their project", typ)
		}
	}
	for _, typ := range held {
		if reg[typ] == nil {
			t.Errorf("%s rows hold a move and are not billed", typ)
		}
	}
}

// An engine that is away is asked once for a whole pass. A closed or open fence is read each time.
func TestRentalsHeldAsksAnAbsentEngineOnce(t *testing.T) {
	for _, tc := range []struct {
		why  string
		err  error
		held bool
		asks int
	}{{"", errors.New("no answer"), true, 1}, {"closed", nil, true, 3}, {"", nil, false, 3}} {
		asks := 0
		held := rentalsHeld(func(context.Context) (string, error) { asks++; return tc.why, tc.err })
		for range 3 {
			if held(t.Context()) != tc.held {
				t.Fatalf("%+v: not %t", tc, tc.held)
			}
		}
		if asks != tc.asks {
			t.Fatalf("%+v: asked %d times", tc, asks)
		}
	}
}
