package sandboxproxy

// fn_domains.go: custom domains of the public proxy. The portal writes them, with their certificates, to one Secret of
// the sandbox cluster (function.DomainSnapshot); the proxy reads it every function.DomainSnapshotPoll and serves each
// host name as the function's own public host, through the same handler and so the same checks.
//
// A custom domain ends by itself: with its DNS proof, its certificate or the snapshot, whichever is first. A Secret that
// cannot be read, or is malformed, changes nothing and extends nothing. The function's own host needs none of this.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// FnPublicCluster is the slice of kamajik8s.Client the public proxy uses. Read-only.
type FnPublicCluster interface {
	FnLister
	GetSecretData(ctx context.Context, ns, name string) (map[string][]byte, error)
}

// FnDomains is the custom domains the public proxy serves now: none until the first good read.
type FnDomains struct {
	zone, namespace string
	cur             atomic.Pointer[map[string]fnDomain] // by host name
}

// fnBinding is what a custom domain names. A renewed certificate or proof leaves it as it is.
type fnBinding struct{ id, function, namespace, label string }

type fnDomain struct {
	fnBinding
	cert  *tls.Certificate
	until time.Time // the end of the snapshot, the proof or the certificate, whichever is first
}

// NewFnDomains returns the custom domains of the public proxy of zone (lower case), read from the Secret in namespace.
func NewFnDomains(zone, namespace string) *FnDomains {
	return &FnDomains{zone: zone, namespace: namespace}
}

// find returns the custom domain host (lower case) while it may be served.
func (d *FnDomains) find(host string) (fnDomain, bool) {
	m := d.cur.Load()
	if m == nil {
		return fnDomain{}, false
	}
	b, ok := (*m)[host]
	now := time.Now()
	return b, ok && now.Before(b.until) && !now.Before(b.cert.Leaf.NotBefore)
}

// load replaces the custom domains by those of a snapshot, all or, when anything of it is malformed, none.
func (d *FnDomains) load(raw []byte) error {
	s, err := function.ParseDomainSnapshot(raw, d.zone, time.Now())
	if err != nil {
		return err
	}
	m := make(map[string]fnDomain, len(s.Entries))
	for i, e := range s.Entries {
		c, err := e.Certificate()
		if err != nil {
			return fmt.Errorf("domain snapshot entry %d: %w", i, err)
		}
		until := s.ExpiresAt
		for _, t := range []time.Time{e.ProofUntil, c.Leaf.NotAfter} {
			if t.Before(until) {
				until = t
			}
		}
		m[e.Hostname] = fnDomain{fnBinding{e.BindingID, e.FunctionID, function.NamespaceFor(e.ProjectID), e.Label}, c, until}
	}
	d.cur.Store(&m)
	return nil
}

// poll reads the Secret once. Its errors never carry what the cluster answered: that may hold the Secret.
func (d *FnDomains) poll(ctx context.Context, c FnPublicCluster) error {
	ctx, cancel := context.WithTimeout(ctx, function.DomainSnapshotPoll-time.Second)
	defer cancel()
	data, err := c.GetSecretData(ctx, d.namespace, function.DomainSnapshotSecret)
	var ae *kamajik8s.APIError
	switch raw, ok := data[function.DomainSnapshotKey]; {
	case errors.As(err, &ae):
		return fmt.Errorf("the Secret cannot be read: status %d", ae.Status)
	case err != nil:
		return errors.New("the Secret cannot be read")
	case !ok:
		return errors.New("no domain snapshot is published")
	default:
		return d.load(raw)
	}
}

// Run keeps the custom domains up to date until ctx ends. It logs a change of the outcome, not every read.
func (d *FnDomains) Run(ctx context.Context, c FnPublicCluster, log *slog.Logger) {
	t := time.NewTicker(function.DomainSnapshotPoll)
	defer t.Stop()
	for last := ""; ; {
		now := ""
		if err := d.poll(ctx, c); err != nil {
			now = err.Error()
		}
		switch {
		case ctx.Err() != nil:
			return
		case now == last:
		case now == "":
			log.Info("function domains are read again")
		default:
			log.Warn("function domains are not renewed: the ones served end with their snapshot", "reason", now)
		}
		last = now
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// native reports a host of one label under the public zone, which the platform's wildcard certificate is for.
func (d *FnDomains) native(host string) bool {
	label, zone, _ := strings.Cut(host, ".")
	return label != "" && zone == d.zone
}

// TLSConfig is the public listener's with custom domains: the platform's certificate (wildcard) for the hosts of its
// zone, a custom domain's own for exactly its name, and a failed handshake for every other name and for none. Sessions
// are not resumed: a resumed one would skip the choice of the certificate.
func (d *FnDomains) TLSConfig(wildcard func(*tls.ClientHelloInfo) (*tls.Certificate, error)) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, SessionTicketsDisabled: true,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := strings.ToLower(hello.ServerName)
			if d.native(name) {
				return wildcard(hello)
			}
			if b, ok := d.find(name); ok {
				return b.cert, nil
			}
			return nil, nil // the config has no other certificate: the client gets "unrecognized name"
		}}
}

// sameServer reports whether a request for host may come over the connection c: the one opened for that name. Hosts of
// the public zone share a certificate, so a browser may send requests for several of them over one connection.
func (d *FnDomains) sameServer(c *tls.ConnectionState, host string) bool {
	if c == nil {
		return false
	}
	name := strings.ToLower(c.ServerName)
	return name == host || (d.native(name) && d.native(host))
}

// serves reports whether host is still served as b.
func (d *FnDomains) serves(host string, b fnBinding) bool {
	now, ok := d.find(host)
	return ok && now.fnBinding == b
}

// only is lookup for the custom domain host: while it is served as b it finds the function b names, in its project's
// namespace, and no other that has its label.
func (d *FnDomains) only(lookup FnLookup, host string, b fnBinding) FnLookup {
	return func(ctx context.Context, label string) (Fn, error) {
		f, err := lookup(ctx, label)
		if err == nil && (f.ID != b.function || f.Namespace != b.namespace || !d.serves(host, b)) {
			return Fn{}, ErrNotFound
		}
		return f, err
	}
}

// watch returns a child of ctx that ends once host is no longer served as b. It asks nothing of the cluster, so a list
// call that hangs does not delay it.
func (d *FnDomains) watch(ctx context.Context, host string, b fnBinding) (context.Context, context.CancelFunc) {
	return watch(ctx, func(context.Context) bool { return !d.serves(host, b) })
}
