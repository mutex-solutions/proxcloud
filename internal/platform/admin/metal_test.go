package admin

import (
	"context"
	"errors"
	"testing"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestMetalProviderHold(t *testing.T) {
	lookupErr := errors.New("ledger unavailable")
	h := &Handler{}
	for _, tt := range []struct {
		lease string
		err   error
	}{{"", nil}, {"lease1", nil}, {"", lookupErr}} {
		h.SetMetalProviderHold(func(_ context.Context, id string) (string, error) {
			if id != "svc" {
				t.Fatalf("queried %q", id)
			}
			return tt.lease, tt.err
		})
		err := h.checkMetalProvider(t.Context(), "svc")
		var he *httpx.HTTPError
		if tt.lease != "" {
			if !errors.As(err, &he) || he.Status != 409 {
				t.Fatalf("held: %v", err)
			}
		} else if err != tt.err {
			t.Fatalf("lookup: %v", err)
		}
	}
}
