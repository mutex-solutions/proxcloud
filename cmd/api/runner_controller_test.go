package main

import (
	"errors"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

func TestManagedRunnerStartupRefusesUnwiredRuntime(t *testing.T) {
	for _, ready := range []func() bool{nil, func() bool { return true }} {
		stop, wait, err := startManagedRunnerController(t.Context(), &project.Handler{}, ready, nil)
		if stop != nil || wait != nil || !errors.Is(err, runners.ErrBlocked) {
			t.Fatal("startup did not require independently wired runner components")
		}
	}
}
