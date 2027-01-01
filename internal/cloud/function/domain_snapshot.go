package function

// domain_snapshot.go: the custom domains of public functions, as the portal hands them to the public sandbox-proxy. One
// Secret on the sandbox cluster holds all of them, whole and with an end: a proxy that gets no new one stops serving
// them by itself.

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
)

const (
	DomainSnapshotVersion = 1
	// DomainSnapshotSecret is the Secret and DomainSnapshotKey its data key.
	DomainSnapshotSecret = "sandbox-function-domains"
	DomainSnapshotKey    = "snapshot.json"
	// DomainSnapshotTTL is how long after its build a snapshot is served, DomainSnapshotSkew how far the clocks of the
	// portal and a proxy may be apart, DomainSnapshotPoll how often a proxy reads the Secret.
	DomainSnapshotTTL  = 15 * time.Minute
	DomainSnapshotSkew = 5 * time.Second
	DomainSnapshotPoll = 5 * time.Second

	DomainSnapshotMaxEntries = 32
	DomainSnapshotMaxBytes   = 768 << 10
	DomainEntryMaxMaterial   = 20 << 10 // chain and key together
)

// DomainSnapshot is every custom domain that is served until ExpiresAt.
type DomainSnapshot struct {
	Version   int           `json:"version"`
	ExpiresAt time.Time     `json:"expiresAt"`
	Entries   []DomainEntry `json:"entries"`
}

// DomainEntry is one custom domain: the function it names (Label is the first label of the function's own host), until
// when its DNS proof holds, and its certificate in PEM.
type DomainEntry struct {
	Hostname   string    `json:"hostname"`
	BindingID  string    `json:"bindingId"`
	FunctionID string    `json:"functionId"`
	ProjectID  string    `json:"projectId"`
	Label      string    `json:"label"`
	ProofUntil time.Time `json:"proofUntil"`
	Chain      string    `json:"chain"`
	Key        string    `json:"key"`
}

// domainHostRe is a host name in its canonical form: lower-case ASCII labels, no trailing dot, no IP address.
var domainHostRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ParseDomainSnapshot reads a snapshot for the public proxy of zone and checks its form, its limits and its end. An
// entry whose proof has run out is no error. Certificate checks the certificates. No error here or there quotes what was
// read: it holds private keys.
func ParseDomainSnapshot(raw []byte, zone string, now time.Time) (DomainSnapshot, error) {
	var s DomainSnapshot
	err := func() error {
		switch {
		case len(raw) > DomainSnapshotMaxBytes:
			return errors.New("the domain snapshot is too large")
		case json.Unmarshal(raw, &s) != nil:
			return errors.New("the domain snapshot is not readable")
		case s.Version != DomainSnapshotVersion:
			return errors.New("the domain snapshot has an unknown version")
		case !s.ExpiresAt.After(now):
			return errors.New("the domain snapshot has expired")
		case s.ExpiresAt.After(now.Add(DomainSnapshotTTL + DomainSnapshotSkew)):
			return errors.New("the domain snapshot ends too late")
		case len(s.Entries) > DomainSnapshotMaxEntries:
			return errors.New("the domain snapshot has too many entries")
		}
		seen := map[string]bool{}
		for i, e := range s.Entries {
			switch {
			case len(e.Hostname) > 253 || !domainHostRe.MatchString(e.Hostname):
				return fmt.Errorf("domain snapshot entry %d: the host name is not canonical", i)
			case e.Hostname == zone || strings.HasSuffix(e.Hostname, "."+zone):
				return fmt.Errorf("domain snapshot entry %d: the host name is in the public zone", i)
			case seen[e.Hostname]:
				return fmt.Errorf("domain snapshot entry %d: the host name is there twice", i)
			case e.BindingID == "" || !ValidID(e.FunctionID) || e.ProjectID == "" || e.Label == "" || e.ProofUntil.IsZero():
				return fmt.Errorf("domain snapshot entry %d: a field is missing or malformed", i)
			case len(e.Chain)+len(e.Key) > DomainEntryMaxMaterial:
				return fmt.Errorf("domain snapshot entry %d: the certificate is too large", i)
			}
			seen[e.Hostname] = true
		}
		return nil
	}()
	if err != nil {
		return DomainSnapshot{}, err
	}
	return s, nil
}

// Certificate is the entry's certificate with its Leaf: an error unless the key is the leaf's and the leaf is for the
// entry's host name and nothing else. Its dates are the caller's to check.
func (e DomainEntry) Certificate() (*tls.Certificate, error) {
	c, err := tls.X509KeyPair([]byte(e.Chain), []byte(e.Key))
	if err != nil {
		return nil, errors.New("the certificate and its key cannot be used")
	}
	if l := c.Leaf; !slices.Equal(l.DNSNames, []string{e.Hostname}) || len(l.IPAddresses)+len(l.EmailAddresses)+len(l.URIs) > 0 {
		return nil, errors.New("the certificate is not for the host name alone")
	}
	return &c, nil
}

var (
	ErrDomainSnapshotDelivery = errors.New("function domain snapshot delivery failed")
	ErrDomainSnapshotConflict = errors.New("function domain snapshot changed")
)

// DomainSnapshotVersionOf reads the Secret that the installer made for installation, without returning any of its data.
// Another Secret of that name is an error: it is not ours to write private keys into.
func (s *Service) DomainSnapshotVersionOf(ctx context.Context, installation string) (rv string, hasData bool, err error) {
	// This system-namespace read is not part of the tenant function API.
	api, ok := s.api.(interface {
		GetCore(context.Context, string, string, string) (map[string]any, error)
	})
	if !ok || s.cfg.Functions.PublicEdge == nil || installation == "" {
		return "", false, ErrDomainSnapshotDelivery
	}
	obj, err := api.GetCore(ctx, "secrets", sandbox.SharedAccountNS, DomainSnapshotSecret)
	if err != nil {
		return "", false, ErrDomainSnapshotDelivery
	}
	rv = digStr(obj, "metadata", "resourceVersion")
	if rv == "" || digStr(obj, "type") != "Opaque" || digStr(obj, "metadata", "labels", "installation") != installation ||
		digStr(obj, "metadata", "labels", sandbox.LabelManagedBy) != sandbox.PlatformManagedBy {
		return "", false, ErrDomainSnapshotDelivery
	}
	return rv, digStr(obj, "data", DomainSnapshotKey) != "", nil
}

// PatchDomainSnapshot never creates the Secret or changes its other keys. A caller must rebuild after a conflict.
func (s *Service) PatchDomainSnapshot(ctx context.Context, rv string, raw []byte) error {
	if s.cfg.Functions.PublicEdge == nil || rv == "" || len(raw) > DomainSnapshotMaxBytes || ctx.Err() != nil {
		return ErrDomainSnapshotDelivery
	}
	err := s.api.MergePatchCore(ctx, "secrets", sandbox.SharedAccountNS, DomainSnapshotSecret, map[string]any{
		"metadata": map[string]any{"resourceVersion": rv},
		"data":     map[string]any{DomainSnapshotKey: base64.StdEncoding.EncodeToString(raw)},
	})
	var api *kamajik8s.APIError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &api) && api.Status == http.StatusConflict:
		return ErrDomainSnapshotConflict
	default:
		return ErrDomainSnapshotDelivery
	}
}
