package powerdns

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Check is one row of the connection test. A warn works but wants the operator's attention, a fail does not work.
type Check struct {
	ID      string `json:"id"`
	Status  string `json:"status"` // ok | warn | fail
	Message string `json:"message"`
}

// Test asks the server and its name servers and changes nothing. An error means that the API cannot be used at all: no
// answer, a refused key, another server id. Its text is for the operator.
func (s *Service) Test(ctx context.Context) (version string, checks []Check, err error) {
	var server struct{ Version string }
	err = s.do(ctx, http.MethodGet, "", nil, &server)
	status := apiError(err)
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "", nil, fmt.Errorf("the server refuses the API key (HTTP %d)", status)
	case status == http.StatusNotFound:
		return "", nil, fmt.Errorf("the API has no server with the id %q", s.ServerID)
	case status/100 == 3:
		return "", nil, fmt.Errorf("the API answers with a redirect (HTTP %d), which is not followed: enter the final address as the API URL", status)
	case err != nil:
		return "", nil, err
	case server.Version == "":
		return "", nil, errors.New("the answer names no PowerDNS version: is this the API of a PowerDNS server?")
	}
	checks = append(checks, Check{"api", "ok", "PowerDNS " + server.Version + " answers and accepts the key."})

	soa, err := s.defaultSOA(ctx)
	switch {
	case settingsHidden(err):
		checks = append(checks, Check{"soa-default", "warn", "The server does not show its settings, so new zones get an SOA with the first name server: " + err.Error()})
	case err != nil:
		checks = append(checks, Check{"soa-default", "fail", "The server does not answer for its settings, and no zone can be created while that is so: " + err.Error()})
	case placeholderSOA(soa):
		checks = append(checks, Check{"soa-default", "warn", "default-soa-content is still the placeholder of PowerDNS. New zones get an SOA with the first name server instead. Zones that you make by hand get the placeholder until you set default-soa-content in pdns.conf, and zones made before v0.18.0 keep it until you repair them."})
	default:
		checks = append(checks, Check{"soa-default", "ok", "New zones get the server's default-soa-content."})
	}

	all, err := s.All(ctx)
	if err != nil {
		return "", nil, err
	}
	// ponytail: one zone, the one with the highest serial: with the usual date serials the last one edited, which a name
	// server that lags does not have yet. Ask for more of them if a site ever loses single zones.
	var last *Zone
	for i := range all {
		if strings.HasPrefix(all[i].Account, accountPrefix) && (last == nil || all[i].Serial > last.Serial) {
			last = &all[i]
		}
	}
	if last == nil {
		return server.Version, append(checks, Check{"name-servers", "warn", "No customer zone on this server yet, so the name servers were not asked. Test again after the first one."}), nil
	}
	rows := make([]Check, len(s.Nameservers))
	var wg sync.WaitGroup
	for i, ns := range s.Nameservers {
		wg.Go(func() { rows[i] = s.testNameServer(ctx, ns, last) })
	}
	wg.Wait()
	return server.Version, append(checks, rows...), nil
}

// testNameServer asks one name server for the zone's serial.
func (s *Service) testNameServer(ctx context.Context, ns string, z *Zone) Check {
	host := strings.TrimSuffix(ns, ".")
	c := Check{ID: "name-server:" + host}
	addrs := []string{host}
	if _, err := netip.ParseAddr(host); err != nil {
		rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		addrs, err = net.DefaultResolver.LookupHost(rctx, ns)
		cancel()
		if err != nil {
			c.Status, c.Message = "warn", host+" has no address that the portal can look up. Give it an A record at the parent domain."
			return c
		}
	}
	var err error
	for _, a := range addrs {
		var serial uint32
		actx, cancel := context.WithTimeout(ctx, 3*time.Second)
		serial, err = soaSerial(actx, net.JoinHostPort(a, cmp.Or(s.DNSPort, "53")), NormalizeZone(z.Name))
		cancel()
		if errors.Is(err, errNotServed) {
			break // it answered
		}
		if err != nil {
			continue
		}
		if want := uint32(cmp.Or(z.EditedSerial, z.Serial)); serial != want {
			c.Status, c.Message = "warn", fmt.Sprintf("%s answers for %s with serial %d, the server has %d. Test again in a minute: if they still differ, the copy to this name server does not work.", host, z.Name, serial, want)
			return c
		}
		c.Status, c.Message = "ok", fmt.Sprintf("%s answers for %s with serial %d.", host, z.Name, serial)
		return c
	}
	if errors.Is(err, errNotServed) {
		c.Status, c.Message = "fail", fmt.Sprintf("%s does not serve %s. If that is still so in a few minutes, zones are not copied to it, and domains that point at it fail.", host, z.Name)
		return c
	}
	c.Status, c.Message = "warn", fmt.Sprintf("%s does not answer the portal on TCP port 53 (%s).", host, strings.Join(addrs, ", "))
	return c
}

// publicName is a name of the public DNS that stays: IANA keeps it for examples (RFC 2606).
const publicName = "example.com"

// TestResolvers asks each resolver of OwnershipResolvers for a public name. One that has none for it may be right for a domain of the
// operator's own network, so it is a warn, never a fail.
func TestResolvers(ctx context.Context, resolvers []string) []Check {
	rows := make([]Check, len(resolvers))
	var wg sync.WaitGroup
	for i, r := range resolvers {
		wg.Go(func() {
			rows[i] = Check{"resolver:" + r, "ok", r + " answers for public names."}
			found, err := Query(ctx, r, publicName+".", dnsmessage.TypeSOA)
			why := ""
			var code rcodeError
			switch {
			case errors.As(err, &code) && dnsmessage.RCode(code) == dnsmessage.RCodeRefused:
				why = "refuses the question for " + publicName + ". A name server that knows only its own domains does that, and so does a resolver that does not serve the address of the portal"
			case errors.As(err, &code):
				why = "answers the question for " + publicName + " with an error (" + strings.TrimPrefix(dnsmessage.RCode(code).String(), "RCode") + ")"
			case err != nil:
				why = "does not answer the portal over TCP"
			case len(found) == 0:
				why = "has no answer for " + publicName + ", so it does not know the public DNS"
			default:
				return
			}
			rows[i].Status, rows[i].Message = "warn", r+" "+why+". When no resolver knows a domain, nobody can prove it here, and pages say that no DNS resolver answered. Unless only domains of your own network are used, name a resolver in ownershipResolvers that knows the public DNS."
		})
	}
	wg.Wait()
	return rows
}

var errNotServed = errors.New("the name server does not serve the zone")

// soaSerial asks one address for a zone's SOA. Only an authoritative answer counts: a resolver would repeat another
// server's.
func soaSerial(ctx context.Context, endpoint, zone string) (uint32, error) {
	m, err := QueryFull(ctx, endpoint, zone, dnsmessage.TypeSOA, false)
	if _, refused := errors.AsType[rcodeError](err); refused {
		return 0, errNotServed
	}
	if err != nil {
		return 0, err
	}
	i := slices.IndexFunc(m.Answers, func(rr dnsmessage.Resource) bool {
		return rr.Header.Class == dnsmessage.ClassINET && rr.Header.Type == dnsmessage.TypeSOA && strings.EqualFold(rr.Header.Name.String(), zone)
	})
	if !m.Authoritative || m.RCode != dnsmessage.RCodeSuccess || i < 0 {
		return 0, errNotServed
	}
	return m.Answers[i].Body.(*dnsmessage.SOAResource).Serial, nil
}
