package vaulteso

import (
	"bytes"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

type manifest struct {
	APIVersion string         `yaml:"apiVersion"`
	Kind       string         `yaml:"kind"`
	Metadata   namespaced     `yaml:"metadata"`
	Spec       map[string]any `yaml:"spec"`
}

type namespaced struct {
	Name      string `yaml:"name"`
	Namespace string `yaml:"namespace"`
}

// ValidFields checks names only. Choosing what ESO copies does not narrow the login's read grant.
func ValidFields(fields []string) bool {
	if len(fields) == 0 || len(fields) > 64 {
		return false
	}
	for i, field := range fields {
		if !vault.ValidKey(field) || slices.Contains(fields[:i], field) {
			return false
		}
	}
	return true
}

// RenderLogin uses the enrolled account and the verified site's public host.
// The login-specific audience is also a unique Kubernetes name, unlike the display name.
func RenderLogin(s Scope, host, role, audience string, fields []string) ([]byte, error) {
	op := Operator{Endpoint: "https://" + host, Mount: "kubernetes", Role: role, Audience: audience}
	if !validHTTPSOrigin(op.Endpoint) || !objectID.MatchString(role) || !label.MatchString(audience) || !s.Vault.Valid() ||
		!label.MatchString(s.Namespace) || !label.MatchString(s.ServiceAccount) || !vault.ValidPath(s.Path) || !ValidFields(fields) {
		return nil, ErrInvalid
	}
	return render(Reference{Scope: s, Operator: op, Name: audience}, fields)
}

func render(r Reference, fields []string) ([]byte, error) {
	s, op := r.Scope, r.Operator
	m := namespaced{Name: r.Name, Namespace: s.Namespace}
	store := manifest{operatorAPI, "SecretStore", m, map[string]any{
		"provider": map[string]any{"vault": map[string]any{
			"server": op.Endpoint, "namespace": s.Vault.Path, "path": kvMount, "version": "v2",
			"auth": map[string]any{"kubernetes": map[string]any{
				"mountPath": op.Mount, "role": op.Role,
				"serviceAccountRef": map[string]any{"name": s.ServiceAccount, "audiences": []string{op.Audience}},
			}},
		}},
	}}
	if op.Controller != "" {
		store.Spec["controller"] = op.Controller
	}
	key := s.Path
	// ESO strips a leading mount and optional data/ from a relative key.
	if strings.HasPrefix(key, kvMount+"/") {
		key = readPrefix + key
	}
	data := make([]map[string]any, len(fields))
	for i, field := range fields {
		data[i] = map[string]any{"secretKey": field, "remoteRef": map[string]string{"key": key, "property": field}}
	}
	sync := manifest{operatorAPI, "ExternalSecret", m, map[string]any{
		"refreshPolicy": "Periodic", "refreshInterval": "1m",
		"secretStoreRef": map[string]string{"kind": "SecretStore", "name": m.Name},
		"target":         map[string]string{"name": m.Name, "creationPolicy": "Owner", "deletionPolicy": "Retain"},
		"data":           data,
	}}
	var out bytes.Buffer
	out.WriteString("# Managed Vault: apply to the enrolled cluster with External Secrets Operator installed.\n")
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	for _, obj := range []manifest{store, sync} {
		if err := enc.Encode(obj); err != nil {
			return nil, ErrUnavailable
		}
	}
	if err := enc.Close(); err != nil {
		return nil, ErrUnavailable
	}
	return out.Bytes(), nil
}
