package billing

import "testing"

// The minimum that is enforced is the minimum that is shown, also when it was saved as text.
func TestMinDepositEnforcedAsShown(t *testing.T) {
	for _, stored := range []any{"12.5", 12.5} {
		cfg := map[string]any{"minDeposit": stored}
		dto, _ := gatewayDTO(integration{ThirdParty: ThirdPartyStripe, Config: cfg})
		if got := (&Gateway{Config: cfg}).MinDeposit().String(); got != "12.5" || dto.MinDeposit != "12.5" || CheckGatewayConfig(cfg) != nil {
			t.Errorf("minDeposit %#v: enforced %v, shown %s, want 12.5 for both", stored, got, dto.MinDeposit)
		}
	}
	for _, unset := range []map[string]any{nil, {}, {"minDeposit": nil}, {"minDeposit": ""}} {
		if got := (&Gateway{Config: unset}).MinDeposit(); !got.IsZero() || CheckGatewayConfig(unset) != nil {
			t.Errorf("%v: %v, want 0 and accepted", unset, got)
		}
	}
	// One that cannot be read is refused when it is saved, and is no minimum when it is stored already.
	for _, bad := range []any{"1e999", "ten", 1e300, true} {
		cfg := map[string]any{"minDeposit": bad}
		dto, _ := gatewayDTO(integration{ThirdParty: ThirdPartyStripe, Config: cfg})
		if got := (&Gateway{Config: cfg}).MinDeposit(); !got.IsZero() || dto.MinDeposit != "0" || CheckGatewayConfig(cfg) == nil {
			t.Errorf("minDeposit %#v: enforced %v, shown %s, want 0, and refused", bad, got, dto.MinDeposit)
		}
	}
}
