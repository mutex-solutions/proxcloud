package project

import (
	"errors"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
)

func TestRunnerSDKRegistrarRequiresProjectWiring(t *testing.T) {
	h := &Handler{}
	p, _, _ := runnerFixture(t)
	if _, err := h.runnerRegistrarScope(t.Context(), p, runners.VM{}); !errors.Is(err, runners.ErrBlocked) {
		t.Fatal("unwired registrar resolved")
	}
	if j, err := h.SDKRunnerRegistrar().Mint(t.Context(), p, runners.VM{}); err == nil || j != (runners.JIT{}) {
		t.Fatal("unwired registration")
	}
}
