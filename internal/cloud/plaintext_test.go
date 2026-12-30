package cloud

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// What PlainText accepts stays one string where it stands without quotes: behind an argument's name and as a value.
func TestPlainText(t *testing.T) {
	for _, v := range []string{"kube", "email", "groups", "oidc:staff", "cognito:groups", "https://example.com/claims#groups", "a-b_c.d", "a-", "/kube/",
		"https://id.example.com:8443/realms/a%20b?p=1&q=2,3", strings.Repeat("a", 64)} {
		if err := PlainText(v, 64); err != nil {
			t.Errorf("%q: %v", v, err)
		}
		var doc struct {
			List []string
			Key  string
		}
		if err := yaml.Unmarshal([]byte("list:\n  - --flag="+v+"\nkey: "+v+"\n"), &doc); err != nil || len(doc.List) != 1 || doc.List[0] != "--flag="+v || doc.Key != v {
			t.Errorf("%q reads as %+v, %v", v, doc, err)
		}
	}
	for v, ok := range map[string]bool{"https://[2001:db8::1]:8443/a": true, "http://[::1]": true, "https://a.example.com/?b=c": true, "https://[::1]/[a]": false,
		"https://[::1%25a]/": false, "https://[::1]:": false, "https://[::1]/" + strings.Repeat("a", 51): false, "a.example.com": false, "https://a.example.com\n": false} {
		if _, err := PlainURL(v, 64); (err == nil) != ok {
			t.Errorf("%q: %v", v, err)
		}
	}
	for _, v := range []string{"", "a b", "a: b", "a #b", "#a", "-", "- a", "a:", "*a", "&a", "@a", "a\nb", "a\rb", "a\tb", "a\x00b", "a\u0085b", "a\u2028b", `"a"`, "'a'", `a\b`, "`a`", "{a}", "$(A)", "é",
		"a\n", strings.Repeat("a", 65)} {
		if err := PlainText(v, 64); err == nil {
			t.Errorf("%q is accepted", v)
		}
	}
}
