package externalservice

// registry.go — typed accessors for the "registry" provider kind (config.provider == "registry"): the container
// registry of a platform. Document shape:
//
//	{
//	  "name": "Container registry", "type": "CLOUD", "status": "PUBLIC",
//	  "config": {
//	    "provider": "registry",
//	    "region": "az1", "regions": {"az1": {}},
//	    "services": {"registry": {"az1": true}},
//	    "registry": {
//	      "host": "registry.example.org",  // host[:port] as docker names it, lower case; the audience of every pass
//	      "defaultQuotaGiB": 10,           // what one project may store; absent or 0: 10
//	      "functions": true                // every sandbox machine's firewall opens the registry, so functions can run
//	                                       // its images; a platform run writes it (internal/platformlife/registry_run.go)
//	    }
//	  },
//	  "secret": {"signingKey": "<Ed25519 private key, PKCS#8 PEM>",   // signs the passes; the registry has the public key
//	             "pullKey": "<32 random bytes, base64>"}              // derives the functions' pull passwords, nothing else
//	}
//
// Nothing is created for a project up front: a binding is what lets a project use the registry.

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const defaultRegistryQuotaGiB = 10

// IsRegistry reports a container registry provider.
func (e *ExternalService) IsRegistry() bool { return e.Provider() == "registry" }

// RegistryEnabled reports whether the console offers this registry: the provider is on, and so is the registry on its
// Services tab in some region. A row without that map counts as on (ServiceEnabledInRegion).
func (e *ExternalService) RegistryEnabled() bool {
	if !e.IsRegistry() || e.IsDisabled() {
		return false
	}
	services, _ := e.Config["services"].(map[string]any)
	regions, _ := services["registry"].(map[string]any)
	for _, on := range regions {
		if boolean(on) {
			return true
		}
	}
	return len(services) == 0
}

// RegistryConfig is config.registry with the decrypted keys.
type RegistryConfig struct {
	Mirrors    RegistryMirrors
	MirrorKey  string `json:"-"`
	Host       string
	QuotaBytes int64
	Functions  bool
	SigningKey ed25519.PrivateKey
	PullKey    []byte
}

// RegistryConfig reads the provider's settings. An error names what is missing, never a value of a key.
func (e *ExternalService) RegistryConfig() (RegistryConfig, error) {
	m, _ := e.Config["registry"].(map[string]any)
	c := RegistryConfig{Host: str(m["host"])}
	if c.Host == "" {
		return c, errors.New("registry: config.registry.host is empty")
	}
	gib, _ := intFrom(m["defaultQuotaGiB"])
	if gib <= 0 {
		gib = defaultRegistryQuotaGiB
	}
	c.QuotaBytes = int64(gib) << 30
	c.Functions = m["functions"] == true
	c.MirrorKey = str(e.secretMap()["mirrorKey"])
	c.Mirrors = mirrorSettings(m, len(c.MirrorKey) >= 32 && e.RegistryEnabled())
	block, _ := pem.Decode([]byte(str(e.secretMap()["signingKey"])))
	if block == nil {
		return c, errors.New("registry: secret.signingKey is not PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return c, errors.New("registry: secret.signingKey is not a PKCS#8 key")
	}
	var ok bool
	if c.SigningKey, ok = key.(ed25519.PrivateKey); !ok {
		return c, errors.New("registry: secret.signingKey is not an Ed25519 key")
	}
	if c.PullKey, err = base64.StdEncoding.DecodeString(str(e.secretMap()["pullKey"])); err != nil || len(c.PullKey) < 32 {
		return c, errors.New("registry: secret.pullKey is not base64 of at least 32 bytes")
	}
	return c, nil
}

// RegistryMirrors is the public part of the operator's allowlist. AnyPublic
// never implicitly opts a site into mirroring Docker Hub.
type RegistryMirrors struct {
	Enabled   bool     `json:"enabled"`
	Hosts     []string `json:"hosts"`
	AnyPublic bool     `json:"anyPublic"`
	Anonymous bool     `json:"anonymous"`
	Max       int      `json:"max"`
}

func mirrorSettings(m map[string]any, ready bool) RegistryMirrors {
	opts, _ := m["mirrors"].(map[string]any)
	n, _ := intFrom(opts["max"])
	if n < 1 {
		n = 5
	}
	settings := RegistryMirrors{Enabled: ready && opts["enabled"] == true, Anonymous: opts["anonymous"] == true, AnyPublic: opts["anyPublic"] == true, Max: min(n, 20), Hosts: []string{}}
	for _, host := range []string{"docker.io", "ghcr.io", "quay.io", "registry.k8s.io"} {
		if opts[host] == true {
			settings.Hosts = append(settings.Hosts, host)
		}
	}
	return settings
}

func (m RegistryMirrors) Allows(host string, anonymous bool) bool {
	if !m.Enabled || anonymous && !m.Anonymous || host == "registry.k8s.io" && !anonymous {
		return false
	}
	switch host {
	case "docker.io", "ghcr.io", "quay.io", "registry.k8s.io":
		return slices.Contains(m.Hosts, host)
	case "registry-1.docker.io", "index.docker.io", "registry.hub.docker.com":
		return false
	default:
		return m.AnyPublic
	}
}

// RegistryHosts lists the enabled registries' public endpoints, without decrypting any provider secrets.
func (s *Service) RegistryHosts(ctx context.Context) ([]string, error) {
	rows, err := s.repo.find(ctx, pgdoc.M{"type": TypeCloud, "config.provider": "registry"})
	if err != nil {
		return nil, err
	}
	var hosts []string
	for i := range rows {
		if rows[i].RegistryEnabled() {
			cfg, _ := rows[i].Config["registry"].(map[string]any)
			if host := str(cfg["host"]); host != "" {
				hosts = append(hosts, host)
			}
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts), nil
}

// RegistryByHost is the registry provider with this host, decrypted, or nil. Two with the same host are an error: a
// registry takes the passes of one key, and a guess would sign with the wrong one.
func (s *Service) RegistryByHost(ctx context.Context, host string) (*ExternalService, error) {
	if host == "" {
		return nil, nil
	}
	found, err := s.repo.find(ctx, pgdoc.M{"type": TypeCloud, "config.provider": "registry", "config.registry.host": host})
	if err != nil || len(found) == 0 {
		return nil, err
	}
	if len(found) > 1 {
		return nil, fmt.Errorf("registry: %d providers have the host %s, remove all but one", len(found), host)
	}
	return s.decrypt(&found[0]), nil
}
