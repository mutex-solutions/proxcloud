// Package kamajik8s is a deliberately minimal Kubernetes API client for the Kamaji
// MANAGEMENT cluster: enough REST to apply/read/delete a handful of namespaced objects
// (ArgoCD Application, Secret, Namespace, TenantControlPlane, MachineDeployment) over a
// kubeconfig, and nothing else.
//
// ponytail: hand-rolled REST instead of k8s.io/client-go — we need 6 verbs on 5 kinds, no
// watch/informers/discovery, and client-go would be the largest dependency in go.mod by far.
// Upgrade path: swap this package for client-go dynamic if we ever need watches. Exec is
// hand-rolled too (exec.go, over golang.org/x/net/websocket).
package kamajik8s

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// kubeconfig models the subset of a kubeconfig file we consume: current-context resolved to
// one cluster (server + CA) and one user (client cert/key or bearer token). Exec plugins,
// auth-provider blocks and proxy-url are NOT supported — the proxcloud service account is a
// plain token/cert kubeconfig minted for it (see the plan's mgmt-RBAC item).
type kubeconfig struct {
	CurrentContext string `yaml:"current-context"`
	Clusters       []struct {
		Name    string `yaml:"name"`
		Cluster struct {
			Server                string `yaml:"server"`
			CertificateAuthority  string `yaml:"certificate-authority"`
			CAData                string `yaml:"certificate-authority-data"`
			InsecureSkipTLSVerify bool   `yaml:"insecure-skip-tls-verify"`
		} `yaml:"cluster"`
	} `yaml:"clusters"`
	Contexts []struct {
		Name    string `yaml:"name"`
		Context struct {
			Cluster string `yaml:"cluster"`
			User    string `yaml:"user"`
		} `yaml:"context"`
	} `yaml:"contexts"`
	Users []struct {
		Name string `yaml:"name"`
		User struct {
			Token                 string `yaml:"token"`
			ClientCertificate     string `yaml:"client-certificate"`
			ClientCertificateData string `yaml:"client-certificate-data"`
			ClientKey             string `yaml:"client-key"`
			ClientKeyData         string `yaml:"client-key-data"`
		} `yaml:"user"`
	} `yaml:"users"`
}

// restConfig is the resolved connection: base URL + auth, ready to build an http.Client.
type restConfig struct {
	server  string
	token   string
	tlsCfg  *tls.Config
	caPEM   []byte // what tlsCfg.RootCAs was made of
	timeout time.Duration

	// In-cluster only: bound SA tokens rotate, so bearer() re-reads tokenFile every minute.
	tokenFile string
	mu        sync.Mutex
	readAt    time.Time
}

// bearer returns the current bearer token, refreshing it from tokenFile when stale.
func (rc *restConfig) bearer() string {
	if rc.tokenFile == "" {
		return rc.token
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if time.Since(rc.readAt) > time.Minute {
		if b, err := os.ReadFile(rc.tokenFile); err == nil && len(b) > 0 {
			rc.token = strings.TrimSpace(string(b))
			rc.readAt = time.Now()
		}
	}
	return rc.token
}

// parseKubeconfig resolves the current-context of a kubeconfig into a restConfig.
func parseKubeconfig(raw []byte) (*restConfig, error) {
	var kc kubeconfig
	if err := yaml.Unmarshal(raw, &kc); err != nil {
		return nil, fmt.Errorf("kubeconfig: parse: %w", err)
	}
	if kc.CurrentContext == "" {
		return nil, fmt.Errorf("kubeconfig: no current-context")
	}
	var clusterName, userName string
	for _, c := range kc.Contexts {
		if c.Name == kc.CurrentContext {
			clusterName, userName = c.Context.Cluster, c.Context.User
			break
		}
	}
	if clusterName == "" {
		return nil, fmt.Errorf("kubeconfig: context %q not found", kc.CurrentContext)
	}

	rc := &restConfig{timeout: 30 * time.Second}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	for _, c := range kc.Clusters {
		if c.Name != clusterName {
			continue
		}
		if _, err := url.Parse(c.Cluster.Server); err != nil || c.Cluster.Server == "" {
			return nil, fmt.Errorf("kubeconfig: cluster %q has no valid server", clusterName)
		}
		rc.server = c.Cluster.Server
		tlsCfg.InsecureSkipVerify = c.Cluster.InsecureSkipTLSVerify
		ca, err := load(c.Cluster.CAData, c.Cluster.CertificateAuthority)
		if err != nil {
			return nil, fmt.Errorf("kubeconfig: cluster CA: %w", err)
		}
		if len(ca) > 0 {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(ca) {
				return nil, fmt.Errorf("kubeconfig: cluster CA: no PEM certs")
			}
			tlsCfg.RootCAs, rc.caPEM = pool, ca
		}
	}
	if rc.server == "" {
		return nil, fmt.Errorf("kubeconfig: cluster %q not found", clusterName)
	}
	for _, u := range kc.Users {
		if u.Name != userName {
			continue
		}
		rc.token = u.User.Token
		cert, err := load(u.User.ClientCertificateData, u.User.ClientCertificate)
		if err != nil {
			return nil, fmt.Errorf("kubeconfig: client cert: %w", err)
		}
		key, err := load(u.User.ClientKeyData, u.User.ClientKey)
		if err != nil {
			return nil, fmt.Errorf("kubeconfig: client key: %w", err)
		}
		if len(cert) > 0 && len(key) > 0 {
			pair, err := tls.X509KeyPair(cert, key)
			if err != nil {
				return nil, fmt.Errorf("kubeconfig: client keypair: %w", err)
			}
			tlsCfg.Certificates = []tls.Certificate{pair}
		}
	}
	if rc.token == "" && len(tlsCfg.Certificates) == 0 {
		return nil, fmt.Errorf("kubeconfig: user %q has neither token nor client certificate", userName)
	}
	rc.tlsCfg = tlsCfg
	return rc, nil
}

// BuildKubeconfig renders a one-context kubeconfig with a bearer token and no client certificate,
// trusting caPEM only (New pins TLS to it): the shape installer stage 60 writes into the provider
// secrets. name names the cluster, user and context, so the file merges into another without clashing.
// caPEM must hold certificates only: a key block is refused, and only the certificate blocks are
// written, so a CA private key handed in with its certificate never lands in the file.
func BuildKubeconfig(name, server string, caPEM []byte, token string) (string, error) {
	if u, err := url.Parse(server); err != nil || u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("kubeconfig: server %q is not an https URL", server)
	}
	var certs []byte
	for rest := caPEM; ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			return "", fmt.Errorf("kubeconfig: CA holds a %s block, want certificates only", b.Type)
		}
		if _, err := x509.ParseCertificate(b.Bytes); err != nil {
			return "", fmt.Errorf("kubeconfig: CA: %w", err)
		}
		certs = append(certs, pem.EncodeToMemory(&pem.Block{Type: b.Type, Bytes: b.Bytes})...)
	}
	if len(certs) == 0 {
		return "", fmt.Errorf("kubeconfig: CA has no PEM certificate")
	}
	if name == "" || token == "" {
		return "", fmt.Errorf("kubeconfig: name and token required")
	}
	out, err := yaml.Marshal(map[string]any{
		"apiVersion":      "v1",
		"kind":            "Config",
		"current-context": name,
		"clusters": []any{map[string]any{"name": name, "cluster": map[string]any{
			"server": server, "certificate-authority-data": base64.StdEncoding.EncodeToString(certs),
		}}},
		"contexts": []any{map[string]any{"name": name, "context": map[string]any{"cluster": name, "user": name}}},
		"users":    []any{map[string]any{"name": name, "user": map[string]any{"token": token}}},
	})
	return string(out), err
}

// CAKeyHashes are the pins of the cluster's CA as kubeadm takes them (--discovery-token-ca-cert-hash).
func (c *Client) CAKeyHashes() (out []string, err error) {
	for rest := c.rc.caPEM; ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		cert, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, fmt.Errorf("kubeconfig: CA: %w", err)
		}
		out = append(out, fmt.Sprintf("sha256:%x", sha256.Sum256(cert.RawSubjectPublicKeyInfo)))
	}
	if len(out) == 0 || !c.PinsCA() {
		return nil, fmt.Errorf("kubeconfig: names no CA")
	}
	return out, nil
}

// load returns inline base64 data when present, else reads the referenced file (both empty → nil).
func load(b64, path string) ([]byte, error) {
	if b64 != "" {
		return base64.StdEncoding.DecodeString(b64)
	}
	if path != "" {
		return os.ReadFile(path)
	}
	return nil, nil
}

// httpClient builds the TLS-configured http.Client for this restConfig. It follows no redirect: net/http resends the
// Authorization header to the same host on any port or scheme, plain http included, and an API server has no reason to
// redirect these paths. A 3xx reaches the caller as an APIError. Callers make a client for a single job and drop it, and
// neither Go nor k3s ends a connection that nobody uses: the time limit does.
func (rc *restConfig) httpClient() *http.Client {
	return &http.Client{
		Timeout:       rc.timeout,
		Transport:     &http.Transport{TLSClientConfig: rc.tlsCfg, IdleConnTimeout: 90 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
