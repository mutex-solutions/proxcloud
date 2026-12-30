package vault

import (
	"context"
	"errors"
	"net/http"
)

var ErrConfiguration = errors.New("vault: unexpected engine configuration")

type mount struct {
	Type    string            `json:"type"`
	Options map[string]string `json:"options,omitempty"`
}

type kvConfig struct {
	MaxVersions int    `json:"max_versions"`
	CASRequired bool   `json:"cas_required"`
	DeleteAfter string `json:"delete_version_after"`
}

type transitConfig struct {
	DisableUpsert bool `json:"disable_upsert"`
}

// VerifyEngines is a read-only drift check on an already verified namespace.
// Missing mounts, missing settings or a changed retention policy do not grant
// permission to reconfigure a live project.
func (n Namespace) VerifyEngines(ctx context.Context, provisioner string) error {
	if err := n.checkMount(ctx, provisioner, "secret", mount{Type: "kv", Options: map[string]string{"version": "2"}}); err != nil {
		return err
	}
	if err := n.checkMount(ctx, provisioner, "transit", mount{Type: "transit"}); err != nil {
		return err
	}
	var current struct{ Data kvConfig }
	if err := n.client.call(ctx, http.MethodGet, "secret/config", n.path, provisioner, nil, &current); err != nil {
		return err
	}
	if current.Data != (kvConfig{MaxVersions: 10, CASRequired: true, DeleteAfter: "0s"}) {
		return ErrConfiguration
	}
	var keys struct{ Data transitConfig }
	if err := n.client.call(ctx, http.MethodGet, "transit/config/keys", n.path, provisioner, nil, &keys); err != nil {
		return err
	}
	if !keys.Data.DisableUpsert {
		return ErrConfiguration
	}
	return nil
}

// PrepareEngines is for a pending namespace under the project lock, not a
// live drift repair. Verify ownership again before any provisioning writes.
// A retry may complete a partial install, never unmount or convert a backend.
func (c *Client) PrepareEngines(ctx context.Context, provisioner string, b Binding) error {
	n, err := c.VerifyNamespace(ctx, provisioner, b)
	if err != nil {
		return err
	}
	want := []struct {
		name   string
		config mount
	}{
		{"secret", mount{Type: "kv", Options: map[string]string{"version": "2"}}},
		{"transit", mount{Type: "transit"}},
	}
	var missing []int
	for i, m := range want {
		err := n.checkMount(ctx, provisioner, m.name, m.config)
		if err == ErrNotFound {
			missing = append(missing, i)
		} else if err != nil {
			return err
		}
	}
	for _, i := range missing {
		m := want[i]
		if err := c.call(ctx, http.MethodPost, "sys/mounts/"+m.name, n.path, provisioner, m.config, nil); err != nil {
			return err
		}
		if err := n.checkMount(ctx, provisioner, m.name, m.config); err != nil {
			return err
		}
	}
	kv := kvConfig{MaxVersions: 10, CASRequired: true, DeleteAfter: "0s"}
	if err := c.call(ctx, http.MethodPost, "secret/config", n.path, provisioner, kv, nil); err != nil {
		return err
	}
	var current struct{ Data kvConfig }
	if err := c.call(ctx, http.MethodGet, "secret/config", n.path, provisioner, nil, &current); err != nil {
		return err
	}
	if current.Data != kv {
		return ErrConfiguration
	}
	if err := c.call(ctx, http.MethodPost, "transit/config/keys", n.path, provisioner, transitConfig{DisableUpsert: true}, nil); err != nil {
		return err
	}
	var keys struct{ Data transitConfig }
	if err := c.call(ctx, http.MethodGet, "transit/config/keys", n.path, provisioner, nil, &keys); err != nil {
		return err
	}
	if !keys.Data.DisableUpsert {
		return ErrConfiguration
	}
	return nil
}

func (n Namespace) checkMount(ctx context.Context, token, name string, want mount) error {
	var result struct{ Data mount }
	if err := n.client.call(ctx, http.MethodGet, "sys/mounts/"+name, n.path, token, nil, &result); err != nil {
		return err
	}
	if result.Data.Type != want.Type || result.Data.Options["version"] != want.Options["version"] {
		return ErrConfiguration
	}
	return nil
}
