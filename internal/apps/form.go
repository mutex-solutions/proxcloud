package apps

import (
	"errors"
	"fmt"
	"math"
	"net/mail"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mutex-solutions/proxcloud/internal/acme"
)

type Problem struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func safeValue(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsAny(s, "'\\") && !strings.ContainsFunc(s, unicode.IsControl)
}

func hostname(s string) (string, bool) {
	names, _, err := acme.CleanNames([]string{s})
	if err != nil || strings.ContainsAny(names[0], "*_") {
		return "", false
	}
	for label := range strings.SplitSeq(names[0], ".") {
		if len(label) == 0 || len(label) > 63 {
			return "", false
		}
	}
	return names[0], true
}

func webURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && !strings.Contains(s, `\`)
}

func scalar(v any) bool {
	switch v.(type) {
	case string, bool, int, float64:
		return true
	}
	return false
}

// Keep JSON numbers in decimal form for patterns, comparisons and substitutions.
func text(v any) string {
	if n, ok := v.(float64); ok {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

var networkID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// networkIDs checks the shape only. Who owns the networks is checked where they are used.
func networkIDs(v any) (any, string) {
	list, ok := v.([]any)
	if !ok || len(list) == 0 || len(list) > 16 {
		return nil, "Choose 1 to 16 networks"
	}
	seen := map[string]bool{}
	for _, item := range list {
		id, ok := item.(string)
		if !ok || !networkID.MatchString(id) {
			return nil, "Choose networks by their ID, not by address range"
		}
		if seen[id] {
			return nil, "Choose each network only once"
		}
		seen[id] = true
	}
	return slices.Clone(list), ""
}

func (c *ShowIf) options() []any {
	if list, ok := c.Equals.([]any); ok {
		return list
	}
	return []any{c.Equals}
}

func (c *ShowIf) shown(vars bindings) bool {
	if c == nil {
		return true
	}
	v, ok := vars["form."+c.Key]
	return ok && slices.ContainsFunc(c.options(), func(option any) bool { return text(option) == v })
}

func (c *ShowIf) validate(vars bindings) error {
	if c == nil {
		return nil
	}
	if _, ok := vars["form."+c.Key]; !ok || len(c.options()) == 0 {
		return errors.New("showIf needs an earlier public field and an equals value or list")
	}
	for _, option := range c.options() {
		if !scalar(option) || strings.Contains(text(option), "${") {
			return errors.New("showIf.equals expects literal values")
		}
	}
	return nil
}

func (f Field) validate(vars bindings) error {
	switch f.Type {
	case "text", "secret", "number", "boolean", "choice", "email", "emails", "domain", "hostname", "url", "cidr", "note":
	case "networks":
		if f.Key != "networks" || !f.Required || f.Default != nil || f.Pattern != "" || f.ShowIf != nil || f.Advanced || len(f.For) != 0 {
			return errors.New("the networks field is always required and shown, and takes only a label, help and fixed")
		}
	default:
		return errors.New("unknown field type")
	}
	if f.Once && (f.Type != "secret" || len(f.For) != 1) {
		return errors.New("once requires a secret with exactly one role in for")
	}
	if f.Type == "secret" && f.Default != nil && f.Default != "" {
		return errors.New("secret fields cannot have a default")
	}
	if f.Type == "note" {
		if !vars.valid(f.Label) || f.Help != "" && !vars.valid(f.Help) || f.Required {
			return errors.New("a note needs public text and cannot be required")
		}
	} else if !plain(f.Label) || strings.Contains(f.Help, "${") {
		return errors.New("give a literal label and help text")
	}
	if _, err := regexp.Compile(f.Pattern); err != nil || strings.Contains(f.Pattern, "${") {
		return errors.New("pattern must be a regular expression without placeholders")
	}
	if (f.Type == "choice") != (len(f.Options) > 0) {
		return errors.New("only a choice takes options and needs at least one")
	}
	for _, option := range f.Options {
		if !plain(option) || !safeValue(option) {
			return errors.New("options must be safe literal values")
		}
	}
	if err := f.ShowIf.validate(vars); err != nil {
		return err
	}
	if f.Advanced && f.Required && (f.Default == nil || f.Default == "") {
		return errors.New("a required advanced field needs a default")
	}
	if f.Default != nil && f.Default != "" {
		s := text(f.Default)
		if !scalar(f.Default) || !vars.valid(s) || f.Type != "note" && !safeValue(s) {
			return errors.New("default must be a scalar with valid public placeholders")
		}
		if f.Type != "note" && !strings.Contains(s, "${") {
			if _, problem := f.check(f.Default); problem != "" {
				return errors.New("default: " + problem)
			}
		}
	}
	return nil
}

func (f Field) check(v any) (any, string) {
	if f.Type == "networks" {
		return networkIDs(v)
	}
	if !scalar(v) {
		return nil, "Enter a single value"
	}
	s := text(v)
	if !safeValue(s) {
		return nil, "Do not use single quotes, backslashes or control characters"
	}
	if _, isText := v.(string); !isText && f.Type != "number" && f.Type != "boolean" {
		return nil, "Enter text"
	}
	if f.Pattern != "" {
		if matched, err := regexp.MatchString(f.Pattern, s); !matched || err != nil {
			return nil, "The value does not match the required pattern"
		}
	}
	switch f.Type {
	case "number":
		n, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, "Enter a number"
		}
		return n, ""
	case "boolean":
		if s != "true" && s != "false" {
			return nil, "Choose true or false"
		}
		return s == "true", ""
	case "choice":
		if !slices.Contains(f.Options, s) {
			return nil, "Choose one of the listed options"
		}
	case "email", "emails":
		addresses := []string{s}
		if f.Type == "emails" {
			addresses = strings.Split(s, ",")
		}
		for i, address := range addresses {
			addresses[i] = strings.TrimSpace(address)
			if a, err := mail.ParseAddress(addresses[i]); err != nil || a.Address != addresses[i] {
				return nil, "Enter valid email addresses"
			}
		}
		return strings.Join(addresses, ","), ""
	case "hostname", "domain":
		host, ok := hostname(s)
		if !ok {
			return nil, "Enter a domain name below a public suffix, without a wildcard"
		}
		return host, ""
	case "url":
		if !webURL(s) {
			return nil, "Enter an HTTP or HTTPS URL without credentials"
		}
	case "cidr":
		prefix, err := netip.ParsePrefix(s)
		if err != nil || !prefix.Addr().Is4() || prefix != prefix.Masked() {
			return nil, "Enter an IPv4 network in CIDR notation"
		}
	case "text", "secret":
	default:
		return nil, "Unknown field type"
	}
	return s, ""
}

// Addresses and public keys are not known at form submission. Leave these
// defaults out of stored values and resolve them from the facts of each run.
func (f Field) runtimeDefault() bool {
	s, _ := f.Default.(string)
	return strings.Contains(s, "${role.") || strings.Contains(s, "${generated.")
}

// CheckForm returns only visible, declared fields. Stored secrets never enter
// the public map, the substitution dictionary or a diagnostic.
func (m *Manifest) CheckForm(in map[string]any, kept Secrets) (values map[string]any, secrets Secrets, problems []Problem) {
	values, secrets = map[string]any{}, Secrets{}
	vars := bindings{}
	for key := range in {
		if !slices.ContainsFunc(m.Form, func(f Field) bool { return f.Key == key && f.Type != "note" }) {
			problems = append(problems, Problem{key, "Unknown input field"})
		}
	}
	for _, field := range m.Form {
		if field.Type == "note" || !field.ShowIf.shown(vars) {
			continue
		}
		key := field.Key
		v, supplied := in[key]
		if !supplied {
			if field.Type == "secret" {
				v = kept[key]
			} else if field.runtimeDefault() {
				continue
			} else {
				v = field.Default
				if s, ok := v.(string); ok {
					v, _ = vars.expand(s)
				}
			}
		}
		if field.Type == "secret" && field.Fixed && kept[key] != "" && v != kept[key] {
			problems = append(problems, Problem{key, "This field cannot be changed"})
			continue
		}
		if v == nil || v == "" {
			if field.Required {
				problems = append(problems, Problem{key, "This field is required"})
			}
			continue
		}
		checked, problem := field.check(v)
		if problem != "" {
			problems = append(problems, Problem{key, problem})
		} else if field.Type == "secret" {
			secrets[key] = checked.(string)
		} else {
			values[key] = checked
			if field.Type != "networks" {
				vars["form."+key] = text(checked)
			}
		}
	}
	return
}

func (m *Manifest) CheckChange(old, next map[string]any) []Problem {
	var problems []Problem
	for _, f := range m.Form {
		if f.Fixed && !reflect.DeepEqual(old[f.Key], next[f.Key]) {
			problems = append(problems, Problem{f.Key, "This field cannot be changed"})
		}
	}
	return problems
}
