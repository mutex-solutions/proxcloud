package apps

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
)

type RoleFacts struct{ PrivateIP, PrivateGateway, PublicIP string }

type Facts struct {
	ID, Reason string
	Values     map[string]any
	Generated  Secrets
	Roles      map[string]RoleFacts
	// Prepared holds FORM_NETWORKS and FORM_PREPARED of a VPN, as the portal checked them for this run.
	// They take the place of what the customer entered in those fields.
	Prepared map[string]string
}

type bindings map[string]string

// One pass: text supplied by the customer never becomes another placeholder.
func (vars bindings) expand(text string) (string, bool) {
	var b strings.Builder
	for {
		prefix, rest, more := strings.Cut(text, "${")
		b.WriteString(prefix)
		if !more {
			return b.String(), true
		}
		key, tail, closed := strings.Cut(rest, "}")
		value, known := vars[key]
		if !closed || !known || b.Len()+len(value) > maxFile {
			return "", false
		}
		b.WriteString(value)
		text = tail
	}
}

func (vars bindings) valid(text string) bool {
	value, ok := vars.expand(text)
	return ok && strings.TrimSpace(value) != ""
}

func (m *Manifest) bindings(f Facts) bindings {
	vars := bindings{}
	for _, r := range m.Roles {
		facts := f.Roles[r.Name]
		vars["role."+r.Name+".privateIp"] = facts.PrivateIP
		if r.Public {
			vars["role."+r.Name+".publicIp"] = facts.PublicIP
		}
	}
	for _, g := range m.Generated {
		if g.Type == "rsa2048" {
			if key := publicKey(f.Generated[g.Key]); key != "" {
				vars["generated."+g.Key+".public"] = key
			}
		}
	}
	for _, field := range m.Form {
		if field.Type != "secret" && field.Type != "note" && field.Type != "networks" && field.ShowIf.shown(vars) {
			if v, ok := f.Values[field.Key]; ok {
				vars["form."+field.Key] = text(v)
			} else if field.runtimeDefault() {
				s, resolved := vars.expand(field.Default.(string))
				if checked, problem := field.check(s); resolved && problem == "" && (s != "" || !field.Required) {
					vars["form."+field.Key] = text(checked)
				}
			}
		}
	}
	return vars
}

func envKey(key string) string { return strings.ToUpper(strings.ReplaceAll(key, "-", "_")) }

// prepared checks what stands in for the form of a VPN. A run that renews a certificate changes no routes and gets none.
func (m *Manifest) prepared(f Facts) error {
	vpn := VPN(m.Name)
	for key := range f.Prepared {
		if !vpn || key != "FORM_NETWORKS" && key != "FORM_PREPARED" {
			return errors.New("env: unexpected prepared value")
		}
	}
	if !vpn || f.Reason == "certificate" && len(f.Prepared) == 0 {
		return nil
	}
	networks, ok := f.Prepared["FORM_NETWORKS"]
	prefixes := strings.Fields(networks)
	if !ok || len(prefixes) > 64 || strings.Join(prefixes, " ") != networks {
		return errors.New("FORM_NETWORKS: expected at most 64 prepared networks")
	}
	for _, s := range prefixes {
		if p, err := netip.ParsePrefix(s); err != nil || !p.Addr().Is4() || p.Masked().String() != s {
			return errors.New("FORM_NETWORKS: expected IPv4 networks in CIDR notation")
		}
	}
	rule, ok := f.Prepared["FORM_PREPARED"]
	asks := slices.ContainsFunc(m.Form, func(f Field) bool { return f.Key == "prepared" })
	if ok != asks || ok && rule != "true" && rule != "false" {
		return errors.New("FORM_PREPARED: expected true or false for a form that asks for it")
	}
	return nil
}

func (m *Manifest) Env(role string, f Facts) (string, error) {
	if !slices.ContainsFunc(m.Roles, func(r Role) bool { return r.Name == role }) {
		return "", errors.New("env: unknown role")
	}
	if err := m.prepared(f); err != nil {
		return "", err
	}
	var b strings.Builder
	var err error
	put := func(key, value string) {
		if !safeValue(value) {
			err = fmt.Errorf("%s: single quotes, backslashes and control characters are not allowed", key)
			return
		}
		fmt.Fprintf(&b, "%s='%s'\n", key, value)
	}
	put("APP_ID", f.ID)
	put("APP_NAME", m.Name)
	put("APP_VERSION", m.Version)
	put("APP_ROLE", role)
	put("APP_REASON", f.Reason)
	vars := m.bindings(f)
	for _, field := range m.Form {
		if field.Type == "secret" || field.Type == "note" || !field.ShowIf.shown(vars) || !targets(field.For, role) ||
			field.Type == "networks" || VPN(m.Name) && field.Key == "prepared" {
			continue
		}
		v, ok := vars["form."+field.Key]
		if !ok && field.runtimeDefault() {
			return "", fmt.Errorf("%s: cannot resolve the default from the supplied facts", field.Key)
		}
		put("FORM_"+envKey(field.Key), v)
	}
	for _, key := range slices.Sorted(maps.Keys(f.Prepared)) {
		put(key, f.Prepared[key])
	}
	for _, r := range m.Roles {
		prefix := "ROLE_" + envKey(r.Name) + "_"
		facts := f.Roles[r.Name]
		put(prefix+"PRIVATE_IP", facts.PrivateIP)
		put(prefix+"PRIVATE_GATEWAY", facts.PrivateGateway)
		put(prefix+"PUBLIC_IP", facts.PublicIP)
	}
	if err != nil {
		return "", err
	}
	return b.String(), nil
}

func targets(roles []string, role string) bool {
	return len(roles) == 0 || slices.Contains(roles, role)
}

func (m *Manifest) SecretFiles(role string, form, generated Secrets) (files, once map[string]string) {
	files, once = map[string]string{}, map[string]string{}
	if !slices.ContainsFunc(m.Roles, func(r Role) bool { return r.Name == role }) {
		return
	}
	for _, field := range m.Form {
		if value, ok := form[field.Key]; ok && field.Type == "secret" && targets(field.For, role) {
			if field.Once {
				once[field.Key] = value
			} else {
				files[field.Key] = value
			}
		}
	}
	for _, g := range m.Generated {
		if value, ok := generated[g.Key]; ok && targets(g.For, role) {
			files[g.Key] = value
		}
	}
	return
}

func (m *Manifest) OnceKeys(role string) []string {
	var keys []string
	for _, f := range m.Form {
		if f.Once && (role == "" || targets(f.For, role)) {
			keys = append(keys, f.Key)
		}
	}
	return keys
}

var recordName = regexp.MustCompile(`^((?:[a-zA-Z0-9_.-]|\$\{app\.id\})*\.)?\$\{form\.([a-zA-Z0-9-]+)\}$`)

func (r Record) pointsAt(role string) bool {
	return r.Type == "A" && r.Value == "${role."+role+".publicIp}"
}

func (m *Manifest) CloudNameField() string {
	if len(m.Records) == 1 && m.Records[0].Type == "A" {
		for _, f := range m.Form {
			if f.Type == "hostname" && m.Records[0].Name == "${form."+f.Key+"}" {
				return f.Key
			}
		}
	}
	return ""
}

func (m *Manifest) CertificateNames(role string, values map[string]any) []string {
	if !slices.ContainsFunc(m.Roles, func(r Role) bool { return r.Name == role && r.Certificate }) {
		return nil
	}
	vars := m.bindings(Facts{Values: values})
	var names []string
	for _, d := range m.Records {
		if d.pointsAt(role) && d.ShowIf.shown(vars) {
			if name, ok := vars.expand(d.Name); ok {
				names = append(names, strings.ToLower(name))
			}
		}
	}
	return names
}

// Only the fixed prefix and a single validated domain can contribute to the name.
// Use the same rules for manifest examples and real values, including TXT policy.
func (m *Manifest) record(d Record, vars bindings) (dnsnames.Want, error) {
	var want dnsnames.Want
	match := recordName.FindStringSubmatch(d.Name)
	if match == nil || !slices.ContainsFunc(m.Form, func(f Field) bool {
		return f.Key == match[2] && (f.Type == "domain" || f.Type == "hostname")
	}) {
		return want, errors.New("name: use a domain or hostname field, optionally under fixed labels")
	}
	raw := vars["form."+match[2]]
	base, valid := hostname(raw)
	prefix, ok := vars.expand(match[1])
	if !ok {
		return want, errors.New("name: missing app.id")
	}
	prefix = strings.ToLower(prefix)
	if !valid || !strings.EqualFold(raw, base) || slices.Contains(strings.Split(prefix, "."), "_acme-challenge") {
		return want, errors.New("name: stay within the supplied domain and outside _acme-challenge")
	}
	value, ok := vars.expand(d.Value)
	if !ok {
		return want, errors.New("value: missing, secret or unknown placeholder")
	}
	switch d.Type {
	case "A":
		if !slices.ContainsFunc(m.Roles, func(r Role) bool { return r.Public && d.pointsAt(r.Name) }) {
			return want, errors.New("value: an A record must point at a public role's publicIp")
		}
	case "CNAME", "SRV", "TXT", "MX":
		if (d.Type == "MX" || d.Type == "TXT" && mailPolicy(value) != "") && !m.has("mail") {
			return want, errors.New("MX and mail policy TXT records require the mail capability")
		}
	default:
		return want, errors.New("type: use A, CNAME, SRV or TXT")
	}
	want = dnsnames.Want{FQDN: prefix + base, Type: d.Type, Values: []string{value}}
	if dnsnames.Validate([]dnsnames.Want{want}) != nil {
		return dnsnames.Want{}, errors.New("invalid DNS name or record value")
	}
	return want, nil
}

func (m *Manifest) DNS(f Facts) ([]dnsnames.Want, error) {
	vars := m.bindings(f)
	if f.ID != "" {
		vars["app.id"] = f.ID
	}
	spf := map[string]bool{}
	var wants []dnsnames.Want
	for i, d := range m.Records {
		if !d.ShowIf.shown(vars) || slices.ContainsFunc(m.Form, func(field Field) bool {
			ref := "${form." + field.Key + "}"
			return !field.ShowIf.shown(vars) && (strings.Contains(d.Name, ref) || strings.Contains(d.Value, ref))
		}) {
			continue
		}
		want, err := m.record(d, vars)
		if err != nil {
			return nil, fmt.Errorf("dns[%d]: %w", i, err)
		}
		if want.Type == "TXT" && mailPolicy(want.Values[0]) == "v=spf1" {
			if spf[want.FQDN] {
				return nil, fmt.Errorf("dns[%d]: more than one SPF record for %s", i, want.FQDN)
			}
			spf[want.FQDN] = true
		}
		wants = append(wants, want)
	}
	return wants, nil
}

func (m *Manifest) Finish(f Facts) (links []Link, logins []Login, notes []string) {
	vars := m.bindings(f)
	for _, l := range m.Result.Links {
		label, a := vars.expand(l.Label)
		url, b := vars.expand(l.URL)
		if a && b && webURL(url) {
			links = append(links, Link{label, url})
		}
	}
	for _, l := range m.Result.Logins {
		label, a := vars.expand(l.Label)
		user, b := vars.expand(l.User)
		if a && b {
			logins = append(logins, Login{label, user, l.Password})
		}
	}
	for _, note := range m.Result.Notes {
		if text, ok := vars.expand(note); ok {
			notes = append(notes, text)
		}
	}
	return
}
