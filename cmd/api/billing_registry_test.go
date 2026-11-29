package main

import (
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
)

// Each provider is registered under the row type it bills, and function rows are billed: without their provider the
// charge skips every FUNCTION row and a running function costs nothing.
func TestBillingRegistry(t *testing.T) {
	reg := billingRegistry(nil)
	for typ, p := range reg {
		if p.Type() != typ {
			t.Errorf("%s is registered under %s", p.Type(), typ)
		}
	}
	if _, ok := reg[cloud.TypeFunction].(*billingresource.FunctionProvider); !ok {
		t.Errorf("no function provider for %s rows: %v", cloud.TypeFunction, reg[cloud.TypeFunction])
	}
}
