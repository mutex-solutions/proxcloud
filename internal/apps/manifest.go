// Package apps checks and renders the app directories shipped with the API.
// It neither runs their scripts nor makes requests on their behalf.
package apps

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/mod/semver"
	"gopkg.in/yaml.v3"
)

type Manifest struct {
	Schema    int         `json:"schema"`
	Name      string      `json:"name"`
	Version   string      `json:"version"`
	Title     string      `json:"title"`
	Summary   string      `json:"summary"`
	Stability string      `json:"stability"`
	Licences  []Licence   `json:"licences"`
	Downloads []string    `json:"downloads"`
	Needs     []string    `json:"needs,omitempty"`
	Form      []Field     `json:"form"`
	Generated []Generated `json:"generated"`
	Roles     []Role      `json:"roles"`
	Records   []Record    `yaml:"dns" json:"dns"`
	Result    Finish      `yaml:"finish" json:"finish"`
}

type Licence struct {
	Name    string `json:"name"`
	Licence string `json:"licence"`
	URL     string `json:"url"`
}

type Field struct {
	Key      string   `json:"key"`
	Type     string   `json:"type"`
	Label    string   `json:"label"`
	Help     string   `json:"help,omitempty"`
	Default  any      `json:"default,omitempty"`
	Required bool     `json:"required,omitempty"`
	Fixed    bool     `json:"fixed,omitempty"`
	Advanced bool     `json:"advanced,omitempty"`
	Pattern  string   `json:"pattern,omitempty"`
	Options  []string `json:"options,omitempty"`
	For      []string `json:"for,omitempty"`
	Once     bool     `json:"once,omitempty"`
	ShowIf   *ShowIf  `yaml:"showIf" json:"showIf,omitempty"`
}

type ShowIf struct {
	Key    string `json:"key"`
	Equals any    `json:"equals"`
}

type Generated struct {
	Key   string   `json:"key"`
	Type  string   `json:"type"`
	For   []string `json:"for,omitempty"`
	Fixed bool     `json:"fixed,omitempty"` // only the first install reads it, so a new one would never work
}

type Role struct {
	Name           string    `json:"name"`
	Image          string    `json:"image"`
	Size           Size      `json:"size"`
	Public         bool      `json:"public"`
	Certificate    bool      `json:"certificate"`
	TimeoutMinutes int       `yaml:"timeoutMinutes" json:"timeoutMinutes"`
	Allow          []Opening `json:"allow"`
}

type Size struct {
	VCPU      int `json:"vcpu"`
	MemoryMiB int `yaml:"memoryMiB" json:"memoryMiB"`
	DiskGiB   int `yaml:"diskGiB" json:"diskGiB"`
}

type Opening struct {
	From     string `json:"from"`
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
}

type Record struct {
	Name   string  `json:"name"`
	Type   string  `json:"type"`
	Value  string  `json:"value"`
	ShowIf *ShowIf `yaml:"showIf" json:"showIf,omitempty"`
}

type Finish struct {
	Links  []Link   `json:"links"`
	Logins []Login  `json:"logins"`
	Notes  []string `json:"notes"`
}

type Link struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

type Login struct {
	Label    string `json:"label"`
	User     string `json:"user"`
	Password string `json:"password,omitempty"` // generated key, never its value
}

var (
	namePattern    = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	keyPattern     = regexp.MustCompile(`^[a-z][a-zA-Z0-9-]{0,30}$`)
	versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	unknownField   = regexp.MustCompile(`line [0-9]+: field [a-zA-Z0-9_-]+ not found`)
)

func Newer(a, b string) bool {
	return semver.Compare("v"+a, "v"+b) > 0
}

func parse(raw []byte) (Manifest, error) {
	var m Manifest
	d := yaml.NewDecoder(bytes.NewReader(raw))
	d.KnownFields(true)
	if err := d.Decode(&m); err != nil {
		// Type errors can quote input, including an accidental secret default.
		if field := unknownField.FindString(err.Error()); field != "" {
			return Manifest{}, fmt.Errorf("app.yaml: %s", field)
		}
		return Manifest{}, errors.New("app.yaml: invalid YAML, duplicate key or wrong field type")
	}
	if d.Decode(new(yaml.Node)) != io.EOF {
		return Manifest{}, errors.New("app.yaml: expected exactly one document")
	}
	if err := m.validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func (m *Manifest) validate() error {
	switch {
	case m.Schema != 1:
		return errors.New("schema: expected 1")
	case !namePattern.MatchString(m.Name):
		return errors.New("name: expected [a-z][a-z0-9-]{1,30}")
	case !versionPattern.MatchString(m.Version) || !semver.IsValid("v"+m.Version):
		return errors.New("version: expected three numbers, such as 1.0.0")
	case !plain(m.Title) || !plain(m.Summary):
		return errors.New("title and summary: give literal text")
	case m.Stability != "preview" && m.Stability != "stable":
		return errors.New("stability: use preview or stable")
	case len(m.Roles) < 1 || len(m.Roles) > 4:
		return errors.New("roles: give one to four roles")
	}
	for i, l := range m.Licences {
		if !plain(l.Name) || !plain(l.Licence) || !plain(l.URL) || !webURL(l.URL) {
			return fmt.Errorf("licences[%d]: give a name, licence and web URL without placeholders", i)
		}
	}
	for i, host := range m.Downloads {
		if _, ok := hostname(host); !ok {
			return fmt.Errorf("downloads[%d]: expected a host name", i)
		}
	}
	for _, need := range m.Needs {
		if !m.has(need) {
			return fmt.Errorf("needs: capability %q is not granted to %s", need, m.Name)
		}
	}
	vpn := VPN(m.Name)
	if vpn && (!m.has(VPNNetworks) || !slices.ContainsFunc(m.Form, func(f Field) bool { return f.Type == "networks" })) {
		return fmt.Errorf("needs: %s requires the %s capability and a networks field", m.Name, VPNNetworks)
	}
	roles := map[string]bool{}
	// Only public inputs enter this dictionary, even for validation.
	vars := bindings{}
	for i, r := range m.Roles {
		if !namePattern.MatchString(r.Name) || roles[r.Name] || r.Name == "any" || r.Name == "project" {
			return fmt.Errorf("roles[%d].name: use a unique app-style name other than any or project", i)
		}
		roles[r.Name] = true
		vars["role."+r.Name+".privateIp"] = "192.0.2.1"
		if r.Public {
			vars["role."+r.Name+".publicIp"] = "192.0.2.2"
		}
	}
	for _, r := range m.Roles {
		switch {
		case !namePattern.MatchString(r.Image):
			return fmt.Errorf("role %s.image: give an image name", r.Name)
		case r.Size.VCPU < 1 || r.Size.MemoryMiB < 1 || r.Size.DiskGiB < 1:
			return fmt.Errorf("role %s.size: vcpu, memoryMiB and diskGiB must be positive", r.Name)
		case r.TimeoutMinutes < 1 || r.TimeoutMinutes > 60:
			return fmt.Errorf("role %s.timeoutMinutes: use 1 to 60 minutes", r.Name)
		case r.Certificate && (!r.Public || !slices.ContainsFunc(m.Records, func(d Record) bool { return d.pointsAt(r.Name) })):
			return fmt.Errorf("role %s.certificate: requires a public role and an A record pointing at it", r.Name)
		}
		for _, a := range r.Allow {
			switch {
			case a.From == "project" && r.Public:
				return fmt.Errorf("role %s.allow.from: project is only for private roles", r.Name)
			case a.From != "any" && a.From != "project" && (!roles[a.From] || a.From == r.Name):
				return fmt.Errorf("role %s.allow.from: use any, project or another role", r.Name)
			case a.Protocol != "tcp" && a.Protocol != "udp":
				return fmt.Errorf("role %s.allow.protocol: use tcp or udp", r.Name)
			case a.Port < 1 || a.Port > 65535:
				return fmt.Errorf("role %s.allow.port: use 1 to 65535", r.Name)
			}
		}
	}
	keys := map[string]bool{}
	checkKey := func(key string, targets []string, secret bool) error {
		if !keyPattern.MatchString(key) || keys[envKey(key)] {
			return errors.New("key: use a unique identifier beginning with a lower-case letter")
		}
		keys[envKey(key)] = true
		if secret && len(roles) > 1 && len(targets) == 0 {
			return fmt.Errorf("%s.for: name the roles that need this secret", key)
		}
		for _, role := range targets {
			if !roles[role] {
				return fmt.Errorf("%s.for: unknown role", key)
			}
		}
		return nil
	}
	passwords := map[string]bool{}
	for _, g := range m.Generated {
		if err := checkKey(g.Key, g.For, true); err != nil {
			return fmt.Errorf("generated: %w", err)
		}
		switch g.Type {
		case "password", "token":
			passwords[g.Key] = true
		case "key32":
		case "rsa2048":
			vars["generated."+g.Key+".public"] = "public"
		default:
			return fmt.Errorf("generated %s.type: use password, token, key32 or rsa2048", g.Key)
		}
	}
	for _, field := range m.Form {
		if err := checkKey(field.Key, field.For, field.Type == "secret"); err != nil {
			return fmt.Errorf("form: %w", err)
		}
		if err := field.validate(vars); err != nil {
			return fmt.Errorf("form %s: %w", field.Key, err)
		}
		if field.Type == "networks" && !vpn {
			return fmt.Errorf("form %s: a networks field requires the %s capability", field.Key, VPNNetworks)
		}
		if vpn && field.Key == "prepared" && field.Type != "boolean" {
			return errors.New("form prepared: expected a boolean")
		}
		switch field.Type {
		case "secret", "note", "networks":
			continue
		case "url":
			vars["form."+field.Key] = "https://example.org/"
		case "number":
			vars["form."+field.Key] = "1"
		default:
			vars["form."+field.Key] = "example.org"
		}
	}
	vars["app.id"] = "0123456789ab"
	for i, d := range m.Records {
		if err := d.ShowIf.validate(vars); err != nil {
			return fmt.Errorf("dns[%d]: %w", i, err)
		}
		if d.ShowIf != nil && slices.ContainsFunc(m.Roles, func(r Role) bool { return r.Certificate && d.pointsAt(r.Name) }) {
			return fmt.Errorf("dns[%d]: an A record for a certificate cannot have showIf", i)
		}
		if _, err := m.record(d, vars); err != nil {
			return fmt.Errorf("dns[%d]: %w", i, err)
		}
	}
	delete(vars, "app.id")
	for i, l := range m.Result.Links {
		url, ok := vars.expand(l.URL)
		if !ok || !webURL(url) || !vars.valid(l.Label) {
			return fmt.Errorf("finish.links[%d]: give a label and web URL with valid public placeholders", i)
		}
	}
	for i, l := range m.Result.Logins {
		if !passwords[l.Password] || !vars.valid(l.Label) || !vars.valid(l.User) {
			return fmt.Errorf("finish.logins[%d]: give a label, user and generated password or token key", i)
		}
	}
	for i, note := range m.Result.Notes {
		if !vars.valid(note) {
			return fmt.Errorf("finish.notes[%d]: give text with valid public placeholders", i)
		}
	}
	return nil
}

func plain(s string) bool { return strings.TrimSpace(s) != "" && !strings.Contains(s, "${") }
