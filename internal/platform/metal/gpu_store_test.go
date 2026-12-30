package metal

import (
	"errors"
	"github.com/jackc/pgx/v5"
	"testing"
)

func TestGPUReservationsStayUnsupported(t *testing.T) {
	unavailable := errors.New("inventory unavailable")
	for _, tc := range []struct {
		n          int
		read, want error
	}{{0, pgx.ErrNoRows, nil}, {0, nil, nil}, {1, nil, ErrConflict}, {64, nil, ErrConflict}, {0, unavailable, unavailable}} {
		if err := allowStageAReservation(tc.n, tc.read); !errors.Is(err, tc.want) {
			t.Fatalf("%d %v: %v", tc.n, tc.read, err)
		}
	}
}
