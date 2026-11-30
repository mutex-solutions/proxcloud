package main

import (
	"context"
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

type fakeRecords struct{ calls []string }

func (f *fakeRecords) FunctionsExist(_ context.Context, id string) (bool, error) {
	f.calls = append(f.calls, "exist "+id)
	return true, nil
}

func (f *fakeRecords) EndFunctions(_ context.Context, id string) error {
	f.calls = append(f.calls, "end "+id)
	return nil
}

func (f *fakeRecords) ForgetFunctionTokens() { f.calls = append(f.calls, "forget") }

// A platform run reads and ends the function records through the project handler, and the admin handler gets the
// same read and the drop of the cached wake tokens: without them a run refuses functions off, sandboxes off and
// Remove on a platform that ran functions.
func TestWireFunctionRecords(t *testing.T) {
	f := &fakeRecords{}
	r := &platformlife.Runner{}
	var exist func(context.Context, string) (bool, error)
	var forget func()
	wireFunctionRecords(r, func(e func(context.Context, string) (bool, error), fg func()) { exist, forget = e, fg }, f)
	if r.FunctionsExist == nil || r.EndFunctions == nil || exist == nil || forget == nil {
		t.Fatal("a call is not wired")
	}
	ctx := context.Background()
	_, _ = r.FunctionsExist(ctx, "svc-1")
	_ = r.EndFunctions(ctx, "svc-1")
	_, _ = exist(ctx, "svc-2")
	forget()
	if want := []string{"exist svc-1", "end svc-1", "exist svc-2", "forget"}; !slices.Equal(f.calls, want) {
		t.Fatalf("calls %v", f.calls)
	}
}
