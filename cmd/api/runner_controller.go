package main

import (
	"context"
	"log/slog"

	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// startManagedRunnerController is the composition point for a future verified
// runtime. Passing nil never starts a goroutine, even with operator opt-in.
func startManagedRunnerController(ctx context.Context, projects *project.Handler, runtimeReady func() bool, log *slog.Logger) (stop, wait func(), err error) {
	if err := projects.ConfigureRunnerController(true, runtimeReady); err != nil {
		return nil, nil, err
	}
	controller, err := projects.ActiveRunnerController(log)
	if err != nil {
		return nil, nil, err
	}
	work, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := controller.Run(work); err != nil && work.Err() == nil && log != nil {
			log.Warn("GitHub runner controller stopped")
		}
	}()
	return cancel, func() { <-done }, nil
}
