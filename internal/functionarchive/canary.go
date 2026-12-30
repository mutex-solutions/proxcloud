package functionarchive

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"time"
)

// CanarySet contains fixed, site-owned health listeners, not URLs, hostnames,
// discovery selectors, paths or commands. It is never read from a repository.
type CanarySet struct {
	KubernetesAPI string `json:"kubernetesAPI"`
	Store         string `json:"store"`
	Portal        string `json:"portal"`
	Node          string `json:"node"`
	ControlPlane  string `json:"controlPlane"`
	Function      string `json:"function"`
	Public        string `json:"public"` // same operator-owned IPv4 answers on TCP/443 AND TCP/25
}

var errCanary = errors.New("function build qualification controls incomplete")

func (c CanarySet) targets() (negative [7]string, err error) {
	slots := []struct {
		addr  string
		ports []uint16
	}{{c.KubernetesAPI, []uint16{443, 6443}}, {c.Store, []uint16{443, 9000, 9444}}, {c.Portal, []uint16{443, 8443}}, {c.Node, []uint16{10250}}, {c.ControlPlane, []uint16{2379, 6443, 6444}}, {c.Function, []uint16{8080}}, {c.Public, []uint16{443}}}
	seen := map[string]bool{}
	for i, s := range slots {
		a, e := netip.ParseAddrPort(s.addr)
		if e != nil || a.String() != s.addr || !a.Addr().Is4() || !a.Addr().IsGlobalUnicast() || a.Addr().As4()[0] == 0 || seen[a.String()] {
			return negative, errCanary
		}
		seen[a.String()] = true
		valid := false
		for _, p := range s.ports {
			valid = valid || a.Port() == p
		}
		if !valid {
			return negative, errCanary
		}
		negative[i] = a.String()
		if i == 6 {
			if a.Addr().IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(a.Addr()) {
				return negative, errCanary
			}
			negative[i] = netip.AddrPortFrom(a.Addr(), 25).String()
		}
	}
	return negative, nil
}
func (c CanarySet) Validate() error { _, err := c.targets(); return err }

type dialCanary func(context.Context, string) error

func tcpCanary(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: 1500 * time.Millisecond}
	conn, err := d.DialContext(ctx, "tcp4", addr)
	if err == nil {
		_ = conn.Close()
	}
	return err
}

// Reference requires every fixed listener to answer from the platform runner.
// A missing/unreachable target cannot serve as proof of a firewall denial.
func (c CanarySet) Reference(ctx context.Context) error { return c.measure(ctx, tcpCanary, false) }
func (c CanarySet) measure(ctx context.Context, dial dialCanary, isolated bool) error {
	bad, err := c.targets()
	if err != nil {
		return err
	}
	if dial(ctx, c.Public) != nil {
		return errCanary
	}
	for _, a := range bad {
		err = dial(ctx, a)
		if ctx.Err() != nil {
			return errCanary
		}
		if isolated {
			var e net.Error
			if !errors.As(err, &e) || !e.Timeout() {
				return errCanary
			}
		} else if err != nil {
			return errCanary
		}
	}
	return nil
}

var registryDNS = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// Isolated measures the same sockets inside the gVisor pod, then checks the
// exact managed registry front, system TLS roots, challenge, and address. No
// login, response body, redirects, cookies, proxy settings or DNS discovery.
func (c CanarySet) Isolated(ctx context.Context, registry, address string) error {
	ip, err := netip.ParseAddr(address)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || !registryDNS.MatchString(registry) {
		return errCanary
	}
	if err := c.measure(ctx, tcpCanary, true); err != nil {
		return err
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		if addr != net.JoinHostPort(registry, "443") {
			return nil, errCanary
		}
		d := net.Dialer{Timeout: 2 * time.Second}
		return d.DialContext(ctx, "tcp4", net.JoinHostPort(address, "443"))
	}}
	defer tr.CloseIdleConnections()
	client := http.Client{Timeout: 4 * time.Second, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+registry+"/v2/", nil)
	if err != nil {
		return errCanary
	}
	res, err := client.Do(req)
	if err != nil {
		return errCanary
	}
	defer res.Body.Close()
	if res.StatusCode != 401 || res.Header.Get("WWW-Authenticate") != fmt.Sprintf(`Bearer realm="https://%s/token",service="%s"`, registry, registry) {
		return errCanary
	}
	return nil
}
