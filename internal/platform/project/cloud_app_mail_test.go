package project

import (
	"strings"
	"testing"
)

// An entry that the gateway refuses must fail in the form, not in the run.
func TestMailWelcomeForm(t *testing.T) {
	long := strings.Repeat(strings.Repeat("a", 49)+".", 5) + "abc" // 253 characters, the longest DNS name
	for _, tc := range []struct{ accept, problem string }{
		{"", ""},
		{"Partner.example news@partner.example First.Last+tag_1@mail.partner.example", ""},
		{"partner news@partner news@partner-.example", ""},
		{long, ""},
		{"partner.example name@", `"name@" is not`},
		{"a..b@partner.example", `"a..b@partner.example" is not`},
		{".a@partner.example", "is not"},
		{"a@b@partner.example", "is not"},
		{"@partner.example", `"@partner.example" is not`},
		{"@", "is not"},
		{"@@partner.example", "is not"},
		{"part_ner.example", "is not"},
		{"news@part_ner.example", "is not"},
		{"partner.example.", "is not"},
		{"partner-.example", "is not"},
		{"-partner.example", "is not"},
		{long + "a", "is not"},
		{"example.org", "your own domain"},
		{"admin@Sub.Example.org", "your own domain"},
	} {
		got := mailFormProblems(map[string]any{"domain": "example.org", "mxHost": "mx.example.org", "webHost": "mail.example.org", "accept": tc.accept})
		if tc.problem == "" {
			if len(got) != 0 {
				t.Errorf("%q: %v", tc.accept, got)
			}
		} else if len(got) != 1 || got[0].Field != "accept" || !strings.Contains(got[0].Message, tc.problem) {
			t.Errorf("%q: %v, want %q", tc.accept, got, tc.problem)
		}
	}
}
