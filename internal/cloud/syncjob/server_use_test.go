package syncjob

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// A pass keeps one sample over the limit at most, reads no project after that one, and says so once.
func TestServerUseLimit(t *testing.T) {
	at := time.Date(2026, 10, 10, 10, 0, 0, 0, time.UTC)
	for _, tt := range []struct{ last, reads, saved, warnings int }{
		{last: serverUseLimit - 15_000, reads: 5, saved: serverUseLimit, warnings: 0},
		{last: serverUseLimit - 15_000 + 1, reads: 4, saved: serverUseLimit, warnings: 1},
		{last: serverUseLimit, reads: 4, saved: serverUseLimit, warnings: 1},
	} {
		var use []cloud.ServerUse
		reads := 0
		for _, n := range []int{5000, 5000, 5000, tt.last, 0} { // projects
			use = addServerUse(use, func() []cloud.ServerUse { reads++; return make([]cloud.ServerUse, n) }, "svc", at)
		}
		if reads != tt.reads || len(use) > serverUseLimit+1 {
			t.Errorf("last project %d: %d reads and %d samples kept", tt.last, reads, len(use))
		}
		if u := use[len(use)-1]; u.ServiceID != "svc" || !u.At.Equal(at) {
			t.Errorf("sample %+v", u)
		}
		var log bytes.Buffer
		saved := 0
		j := &Job{now: func() time.Time { return at }, log: slog.New(slog.NewTextHandler(&log, nil))}
		j.WithServerUse(func(_ context.Context, use []cloud.ServerUse) error { saved = len(use); return nil })
		j.saveServerUse(t.Context(), use)
		if saved != tt.saved || strings.Count(log.String(), "too many running servers") != tt.warnings {
			t.Errorf("last project %d: %d saved, log %q", tt.last, saved, log.String())
		}
	}
}
