package coding

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const (
	maxWarnings = 100
	minSecret   = 8 // a shorter one would be found everywhere
)

// Warning points at something that a person should look at before approving a change. It never holds the text that was
// found. Line is the line in the new file, 0 = the file itself.
type Warning struct {
	Code string `json:"code"` // credential | hidden | workflow | more
	Path string `json:"path"`
	Line int    `json:"line"`
}

// credentials: each begins with fixed letters, so that a search over 4 MiB is quick.
var credentials = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z0-9 ]{0,40}PRIVATE KEY`),
	regexp.MustCompile(`ghp_[A-Za-z0-9]{36}`),
	regexp.MustCompile(`gho_[A-Za-z0-9]{36}`),
	regexp.MustCompile(`ghs_[A-Za-z0-9._-]{36}`), // newer ones are longer and have more parts
	regexp.MustCompile(`github_pat_[A-Za-z0-9]{22}_[A-Za-z0-9]{59}`),
	regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{80}`),
	regexp.MustCompile(`AKIA[A-Z0-9]{16}`),
}

// Warnings looks at the names and at the added lines: the other lines are in the repository already. After 100 comes one
// with the code "more".
func (p *Patch) Warnings() []Warning {
	var found []Warning
	// add says whether there is room for another one.
	add := func(code, path string, line int) bool {
		if len(found) == maxWarnings {
			found = append(found, Warning{Code: "more"})
			return false
		}
		found = append(found, Warning{code, path, line})
		return true
	}
	workflows := p.Paths(".github/workflows")
	for _, f := range p.files {
		if slices.Contains(workflows, f.Path) && !add("workflow", f.Path, 0) {
			return found
		}
		if hidden([]byte(f.Path)) && !add("hidden", f.Path, 0) {
			return found
		}
		for _, h := range f.hunks {
			line := int(h.new)
			for sign, text := range p.lines(h) {
				if sign != '-' {
					line++
				}
				if sign != '+' {
					continue
				}
				if slices.ContainsFunc(credentials, func(re *regexp.Regexp) bool { return re.Match(text) }) && !add("credential", f.Path, line) {
					return found
				}
				if hidden(text) && !add("hidden", f.Path, line) {
					return found
				}
			}
		}
	}
	return found
}

// hidden finds what a page does not show as it is: controls and invisible characters. A tab and the end of a line are fine.
func hidden(text []byte) bool {
	text = bytes.TrimSuffix(bytes.TrimSuffix(text, []byte("\n")), []byte("\r"))
	return bytes.ContainsFunc(text, func(r rune) bool { return r != '\t' && unicode.IsControl(r) || invisible(r) })
}

// invisible is a character without a picture of its own: bidirectional controls, joiners, tags, fillers, other line ends.
func invisible(r rune) bool {
	return r >= 0x80 && r != 0xFE0F && // FE0F only makes the sign before it a coloured one
		unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// secretForms gives each secret as it is and in base64, the longest first. In base64 a text looks different at each of three
// offsets, and its first and last letter also depend on the neighbours, so these are left out.
func secretForms(secrets []string) []string {
	var forms []string
	for _, s := range secrets {
		if len(s) < minSecret {
			continue
		}
		forms = append(forms, s)
		for offset := range 3 {
			text := []byte(strings.Repeat("\x00", offset) + s)
			from, to := (offset*8+5)/6, len(text)*8/6
			forms = append(forms, base64.RawStdEncoding.EncodeToString(text)[from:to], base64.RawURLEncoding.EncodeToString(text)[from:to])
		}
	}
	slices.SortFunc(forms, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	return slices.Compact(forms)
}

// spelled gives the number of bytes at the beginning of text that stand for form, 0 = it does not stand there. Each byte may
// be URL-encoded or not, in large or small letters: encoders do not agree on which ones they encode.
func spelled(text []byte, form string) int {
	if len(text) >= len(form) && string(text[:len(form)]) == form {
		return len(form)
	}
	at := 0
	for i := range len(form) {
		if at >= len(text) {
			return 0
		}
		c, n := text[at], 1
		if c == '+' && form[i] == ' ' {
			c = ' '
		} else if c == '%' && at+2 < len(text) {
			var b [1]byte
			if _, err := hex.Decode(b[:], text[at+1:at+3]); err == nil {
				c, n = b[0], 3
			}
		}
		if c != form[i] {
			return 0
		}
		at += n
	}
	return at
}

// findSecret gives the place of the first form in text, from = -1 when there is none.
func findSecret(text []byte, forms []string) (from, to int) {
	for i := range text {
		for _, form := range forms {
			if n := spelled(text[i:], form); n > 0 {
				return i, i + n
			}
		}
	}
	return -1, -1
}

// Contains says whether one of the secrets stands in raw, also in base64 or URL-encoded. One under 8 characters is never found.
func Contains(raw []byte, secrets ...string) bool {
	from, _ := findSecret(raw, secretForms(secrets))
	return from >= 0
}

// Redact puts "[removed]" in the place of each secret that Contains would find.
func Redact(text string, secrets ...string) string {
	forms, rest := secretForms(secrets), []byte(text)
	var out []byte
	for {
		from, to := findSecret(rest, forms)
		if from < 0 {
			return string(append(out, rest...))
		}
		out = append(append(out, rest[:from]...), "[removed]"...)
		rest = rest[to:]
	}
}
