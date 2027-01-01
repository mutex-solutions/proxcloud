package platformlife

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// A request that this process does not take at all says why in the log.
func TestVaultRefusalBeforeTheSiteIsLogged(t *testing.T) {
	var out bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	for gate, j := range map[string]*VaultJobs{"maintenance": {Store: &Store{}}, "continuity": {Store: &Store{}, Enabled: true}} {
		for name, err := range map[string]error{
			"access": j.WithVaultAccess(t.Context(), "i", "s", "l", "r", func(context.Context, *Installation, bool) error { return nil }),
			"read":   j.WithVaultRead(t.Context(), "i", "s", "l", "r", func(context.Context, *Installation, bool) error { return nil }),
			"names":  j.WithVaultMetadata(t.Context(), "i", "s", "l", "r", func(string, string) error { return nil }),
		} {
			if !errors.Is(err, ErrVaultAccessClosed) {
				t.Errorf("%s, %s: %v", gate, name, err)
			}
		}
		if n := strings.Count(out.String(), "gate="+gate); n != 3 {
			t.Errorf("%d lines for %s, want 3:\n%s", n, gate, out.String())
		}
	}
}
