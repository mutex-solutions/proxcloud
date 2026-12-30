package vaulteso

import (
	"bytes"

	"gopkg.in/yaml.v3"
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

func render(r Reference) ([]byte, error) {
	s, op := r.Scope, r.Operator
	m := namespaced{Name: r.Name, Namespace: s.Namespace}
	store := manifest{operatorAPI, "SecretStore", m, map[string]any{
		"controller": op.Controller,
		"provider": map[string]any{"vault": map[string]any{
			"server": op.Endpoint, "namespace": s.Vault.Path, "path": kvMount, "version": "v2",
			"auth": map[string]any{"kubernetes": map[string]any{
				"mountPath": op.Mount, "role": op.Role,
				"serviceAccountRef": map[string]any{"name": s.ServiceAccount, "audiences": []string{op.Audience}},
			}},
		}},
	}}
	sync := manifest{operatorAPI, "ExternalSecret", m, map[string]any{
		"refreshPolicy": "Periodic", "refreshInterval": "1m",
		"secretStoreRef": map[string]string{"kind": "SecretStore", "name": m.Name},
		"target":         map[string]string{"name": m.Name, "creationPolicy": "Owner", "deletionPolicy": "Retain"},
		"data": []map[string]any{{
			"secretKey": "value", "remoteRef": map[string]string{"key": s.Path, "property": r.Property},
		}},
	}}
	var out bytes.Buffer
	out.WriteString("# Reference only. This does not configure Vault, grant access, or install ESO.\n")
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
