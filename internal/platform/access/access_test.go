package access

import "testing"

func TestGrantID(t *testing.T) {
	if got := GrantID("o", "p", "s", "user", "u"); got != "gr_3ff999ebad9f57a62ea1cdd7" {
		t.Fatalf("changed stored grant id: %s", got)
	}
}
