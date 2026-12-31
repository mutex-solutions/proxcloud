package externalservice

import "testing"

func TestDefaultQuotaNotWhole(t *testing.T) {
	for _, c := range []struct {
		q    map[string]any
		want string
	}{
		{map[string]any{"servers": float64(10), "diskGb": float64(-1), "vcpus": nil, "other": "text", "gpu": map[string]any{"*": float64(1)}}, ""},
		{map[string]any{"diskGb": 1.5}, "diskGb"},
		{map[string]any{"gigabytes": "100"}, "gigabytes"},
		{map[string]any{"securityGroups": 2.5}, "securityGroups"},
		{map[string]any{"gpu": map[string]any{"*": 0.5}}, "gpu.*"},
		{map[string]any{"servers": 1e300}, "servers"},
	} {
		if got := DefaultQuotaNotWhole(c.q); got != c.want {
			t.Errorf("%v: %q, want %q", c.q, got, c.want)
		}
	}
}
