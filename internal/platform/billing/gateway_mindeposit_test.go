package billing

import "testing"

// The minimum that is enforced is the minimum that is shown, also when it was saved as text.
func TestMinDepositEnforcedAsShown(t *testing.T) {
	for _, stored := range []any{"12.5", 12.5} {
		cfg := map[string]any{"minDeposit": stored}
		if got, shown := (&Gateway{Config: cfg}).MinDeposit(), minDeposit(cfg); got != 12.5 || shown != "12.5" {
			t.Errorf("minDeposit %#v: enforced %v, shown %s, want 12.5 for both", stored, got, shown)
		}
	}
	if got := (&Gateway{}).MinDeposit(); got != 0 {
		t.Errorf("no config: %v, want 0", got)
	}
}
