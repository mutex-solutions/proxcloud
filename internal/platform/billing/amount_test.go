package billing

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestParseAmount(t *testing.T) {
	for _, s := range []string{"0", "10.50", "-3", "1e3", "0.000000000000000001", strings.Repeat("9", 34)} {
		if _, err := ParseAmount(s); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range []string{"1e9000", "-1e9000", "1e-9000", "1e35", "0e9000", strings.Repeat("9", 35)} {
		if _, err := ParseAmount(s); !errors.Is(err, ErrAmountSize) {
			t.Errorf("%s: %v, want %v", s, err, ErrAmountSize)
		}
	}
	for _, s := range []string{"ten", "1e1000000000", "1e-1000000000"} {
		if _, err := ParseAmount(s); err == nil {
			t.Errorf("%s is an amount", s)
		}
	}
}

func TestCheckConfigurationAmounts(t *testing.T) {
	for minimum, refused := range map[string]bool{`"ten"`: true, `"1e99999999999"`: true, `{}`: true, `"10.5"`: false, `""`: false, `null`: false} {
		var m map[string]any
		if err := json.Unmarshal([]byte(`{"autoActivationFlow":{"minimumDepositAmount":`+minimum+`}}`), &m); err != nil {
			t.Fatal(err)
		}
		if err := CheckConfiguration(m); (err != nil) != refused {
			t.Errorf("minimumDepositAmount %s: %v, refused want %v", minimum, err, refused)
		}
	}
	for _, doc := range []string{
		`{"suspensionConfiguration":{"suspendedAt":{"balance":%}}}`,
		`{"suspensionConfiguration":{"notifications":[{"balance":%}]}}`,
		`{"provisioningSettings":{"promotionals":[{"amount":%}]}}`,
		`{"autoActivationFlow":{"minimumDepositAmount":%}}`,
	} {
		for amount, refused := range map[string]bool{"5": false, "1e9000": true} {
			d := json.NewDecoder(strings.NewReader(strings.ReplaceAll(doc, "%", amount)))
			d.UseNumber()
			var m map[string]any
			if err := d.Decode(&m); err != nil {
				t.Fatal(err)
			}
			if err := CheckConfiguration(m); errors.Is(err, ErrAmountSize) != refused || !refused && err != nil {
				t.Errorf("%s with %s: %v", doc, amount, err)
			}
		}
	}
}
