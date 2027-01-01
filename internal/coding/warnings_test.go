package coding

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func warningsOf(t *testing.T, before, after tree) string {
	t.Helper()
	_, raw := gitDiff(t, before, after)
	p, err := ParsePatch(raw)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range p.Warnings() {
		got = append(got, fmt.Sprintf("%s %s %d", w.Code, w.Path, w.Line))
	}
	return strings.Join(got, ", ")
}

// The samples are put together here, so that no scanner takes this file for a leak.
func samples() map[string]string {
	x := func(n int) string { return strings.Repeat("aB3", n)[:n] }
	return map[string]string{
		"private key":         "-----BEGIN " + "PRIVATE KEY-----",
		"private key, RSA":    "-----BEGIN RSA " + "PRIVATE KEY-----",
		"private key, PGP":    "-----BEGIN PGP " + "PRIVATE KEY BLOCK-----",
		"classic token":       "ghp" + "_" + x(36),
		"user token":          "gho" + "_" + x(36),
		"installation token":  "ghs" + "_" + x(36),
		"longer installation": "ghs" + "_123456_" + x(40) + "." + x(200),
		"fine-grained token":  "github" + "_pat_" + x(22) + "_" + x(59),
		"model key":           "sk-" + "ant-api03-" + x(93) + "AA",
		"access key":          "AK" + "IA" + "ABCDEFGH23456789",
	}
}

func TestCredentialsInAddedLines(t *testing.T) {
	for name, key := range samples() {
		with := "1\n2\n  key = \"" + key + "\"\n4\n"
		if got := warningsOf(t, tree{"f": "1\n2\n4\n"}, tree{"f": with}); got != "credential f 3" {
			t.Errorf("%s added: %q", name, got)
		}
		if got := warningsOf(t, tree{"f": with}, tree{"f": "1\n2\n4\n"}); got != "" {
			t.Errorf("%s deleted: %q", name, got)
		}
		if got := warningsOf(t, tree{"f": with}, tree{"f": with + "5\n"}); got != "" {
			t.Errorf("%s as context: %q", name, got)
		}
	}
	for _, fine := range []string{"ghp_xxx", "github_pat_your_token", "sk-ant-...", "AKIAEXAMPLE", "-----BEGIN PUBLIC KEY-----", "-----BEGIN CERTIFICATE-----"} {
		if got := warningsOf(t, tree{}, tree{"f": fine + "\n"}); got != "" {
			t.Errorf("%s: %q", fine, got)
		}
	}
}

func TestHiddenCharacters(t *testing.T) {
	for _, s := range []string{"\u202e", "\u2066", "\u200b", "\u200d", "\ufeff", "\u00ad", "\u2028", "\u3164", "\U000e0041", "\U000e0101", "\x1b[8m", "a\rb", "\x7f", "\u0085"} {
		if got := warningsOf(t, tree{"f": "1\n"}, tree{"f": "1\nif a" + s + "b {\n"}); got != "hidden f 2" {
			t.Errorf("%q: %q", s, got)
		}
	}
	if got := warningsOf(t, tree{"f": "a\u202eb\n"}, tree{"f": "a\u202eb\nc\n"}); got != "" {
		t.Errorf("context: %q", got)
	}
	if got := warningsOf(t, tree{}, tree{"f": "\tä 日本語 é ❤\ufe0f — \u00a0 €\r\n\r\nend\r"}); got != "" {
		t.Errorf("visible text: %q", got)
	}
	if got := warningsOf(t, tree{}, tree{"a\u202eb": "1\n"}); got != "hidden a\u202eb 0" {
		t.Errorf("path: %q", got)
	}
}

func TestWorkflowsAndTheLimit(t *testing.T) {
	got := warningsOf(t, tree{".github/workflows/b.yml": "1\n"}, tree{".github/workflows/a.yml": "1\n", ".github/dependabot.yml": "1\n"})
	if got != "workflow .github/workflows/a.yml 0, workflow .github/workflows/b.yml 0" {
		t.Fatal(got)
	}
	all := strings.Split(warningsOf(t, tree{}, tree{"f": strings.Repeat("\u202e\n", 300)}), ", ")
	if len(all) != 101 || all[99] != "hidden f 100" || all[100] != "more  0" {
		t.Fatalf("%d, last %q", len(all), all[len(all)-1])
	}
	if all := strings.Split(warningsOf(t, tree{}, tree{"f": strings.Repeat("\u202e\n", 100)}), ", "); len(all) != 100 || all[99] != "hidden f 100" {
		t.Fatalf("%d, last %q", len(all), all[len(all)-1])
	}
}

func TestWarningHoldsNoText(t *testing.T) {
	key := samples()["model key"]
	p, err := ParsePatch([]byte(strings.Replace(change("f"), "+2\n", "+"+key+"\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(p.Warnings())
	if err != nil || string(raw) != `[{"code":"credential","path":"f","line":1}]` {
		t.Fatalf("%s %v", raw, err)
	}
	raw, err = json.Marshal(p.Files())
	if err != nil || string(raw) != `[{"path":"f","status":"changed","added":1,"deleted":1}]` {
		t.Fatalf("%s %v", raw, err)
	}
}

func TestContainsAndRedact(t *testing.T) {
	const secret, other = "s3cr3t/key+with=signs? ~50%41ü", "another-secret"
	every := "" // each byte encoded, the letters of the codes now large, now small
	for i := range len(secret) {
		every += fmt.Sprintf([]string{"%%%02X", "%%%02x"}[i%2], secret[i])
	}
	shown := []string{secret, url.QueryEscape(secret), url.PathEscape(secret), strings.ToLower(url.QueryEscape(secret)), every,
		"s3cr3t%2Fkey%2bwith%3Dsigns%3f+%7e50%2541%C3%bc", "%733cr3t/key%2Bwith=signs%3f%20~50%2541ü"}
	for _, before := range []string{"", "x", "xy", "xyz", "user:"} {
		for _, after := range []string{"", "z", "\n", "zz"} {
			shown = append(shown, base64.StdEncoding.EncodeToString([]byte(before+secret+after)), base64.RawURLEncoding.EncodeToString([]byte(before+secret+after)),
				url.QueryEscape(base64.StdEncoding.EncodeToString([]byte(before+secret+after))))
		}
	}
	for _, s := range shown {
		text := "begin " + s + " end"
		if !Contains([]byte(text), "", other, secret) {
			t.Errorf("not found in %q", text)
		}
		got := Redact(text, "", other, secret)
		if Contains([]byte(got), secret) || !strings.HasPrefix(got, "begin ") || !strings.HasSuffix(got, " end") || !strings.Contains(got, "[removed]") {
			t.Errorf("%q became %q", text, got)
		}
	}
	if got := Redact("a "+secret+" b "+other+secret+" c", secret, other); got != "a [removed] b [removed][removed] c" {
		t.Fatal(got)
	}
	if got := Redact("12345678-and-more", "12345678", "12345678-and"); got != "[removed]-more" {
		t.Fatal(got)
	}
	for _, text := range []string{"%", "%7", "%zz%", "another%2dsecre", "another%2-secret", "another%-secret", "another+secret"} {
		if Contains([]byte(text), other) || Redact(text, other) != text {
			t.Errorf("%q matched", text)
		}
	}
	for _, short := range []string{"", "1234567"} {
		if Contains([]byte("1234567"), short) || Redact("1234567", short) != "1234567" {
			t.Fatalf("%q matched", short)
		}
	}
	if Contains([]byte("text")) || Redact("text") != "text" {
		t.Fatal("found without a secret")
	}
}
