package main

import (
	"context"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
)

// Finding 1's guard, the wiring side: the catalog worker's run() blocks for the
// worker's whole life (its startup trusted-root refresh alone can take 90 s),
// so Run gives it its own goroutine and returns at once — an inline run()
// would keep the API from ever starting in follow or pinned mode. A fetching
// mode cannot build a reader on a branch (the placeholder floor refuses it),
// so the blocking follow path is proven where a follow reader exists:
// internal/templateupdates TestNewCatalogReaderNowRunAndAlerts. Here the
// contract Run has (returns at once, nil receiver safe) is checked.
func TestCatalogReaderRunReturnsAtOnce(t *testing.T) {
	reader, err := templateupdates.NewCatalogReader(templateupdates.CatalogConfig{Mode: "off"})
	if err != nil || reader != nil {
		t.Fatalf("off must build no reader: %v %v", reader, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		reader.Run(ctx) // nil receiver and off mode both return at once
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run blocked: the catalog worker would keep the API from starting")
	}
}
