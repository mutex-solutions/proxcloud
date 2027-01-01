package powerdns

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// api answers what a create and the connection test read. soa is the server's default-soa-content, config the status of an
// error in its place, zones the server's list, posted the body of the last create.
type api struct {
	soa, zones string
	config     int
	posted     map[string]any
}

func (a *api) service(t *testing.T, nameservers ...string) *Service {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "k" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch strings.TrimPrefix(r.URL.Path, "/api/v1/servers/localhost") {
		case "":
			_, _ = io.WriteString(w, `{"type":"Server","version":"4.9.18"}`)
		case "/config":
			if a.config != 0 {
				w.WriteHeader(a.config)
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]string{{"name": "api", "value": "yes"}, {"name": "default-soa-content", "value": a.soa}})
		case "/zones":
			if r.Method == http.MethodPost {
				_ = json.NewDecoder(r.Body).Decode(&a.posted)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(a.posted)
				return
			}
			_, _ = io.WriteString(w, a.zones)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	s, err := New(srv.URL, "", "k", nameservers)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const placeholder = "a.misconfigured.dns.server.invalid hostmaster.@ 0 10800 3600 604800 3600"

// PowerDNS gives a zone made without an SOA its default, and that is a placeholder until the operator sets it.
func TestCreateSendsASOAInPlaceOfThePlaceholder(t *testing.T) {
	for name, tc := range map[string]struct {
		api  api
		sent bool
	}{
		"placeholder":             {api{soa: placeholder, zones: "[]"}, true},
		"placeholder with a dot":  {api{soa: "a.misconfigured.powerdns.server. hostmaster.@ 0 1 1 1 1", zones: "[]"}, true},
		"set by the operator":     {api{soa: "ns1.example.net hostmaster.example.net 0 10800 3600 604800 300", zones: "[]"}, false},
		"settings are not served": {api{config: 404, zones: "[]"}, true},
		"settings are closed":     {api{config: 403, zones: "[]"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := tc.api.service(t, "ns1.example.net", "ns2.example.net")
			if _, err := s.Create(t.Context(), "p1", "example.org"); err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(tc.api.posted["rrsets"])
			want := `[{"name":"example.org.","records":[{"content":"ns1.example.net. hostmaster.example.org. 0 10800 3600 604800 3600","disabled":false}],"ttl":3600,"type":"SOA"}]`
			if !tc.sent {
				want = "null"
			}
			if string(b) != want {
				t.Fatalf("rrsets %s, want %s", b, want)
			}
		})
	}
}

// A server that stops answering before the create must not cost the user his proof, which authorize spends.
func TestCreateSpendsNoProofOnASilentServer(t *testing.T) {
	a := &api{soa: placeholder, zones: "[]"}
	s := a.service(t, "ns1.example.net")
	s.HTTP.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/config") {
			return nil, errors.New("connection reset")
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	_, err := s.CreateWithGate(t.Context(), "p1", "example.org", func() error { t.Error("the proof was spent"); return nil })
	if err == nil || a.posted != nil {
		t.Fatalf("created %v, %v", a.posted, err)
	}
	// Nor one that cannot say now which SOA the operator set (204: a good answer with nothing in it).
	for _, status := range []int{204, 401, 408, 429, 500, 502, 503, 504} {
		a := &api{config: status, zones: "[]"}
		s := a.service(t, "ns1.example.net")
		_, err := s.CreateWithGate(t.Context(), "p1", "example.org", func() error { t.Errorf("%d: the proof was spent", status); return nil })
		if err == nil || errors.Is(err, ErrZone) || a.posted != nil {
			t.Errorf("%d: created %v, %v", status, a.posted, err)
		}
	}
}

// An answer without data is no empty list and no missing zone: rows are removed on the word of both.
func TestAnswersWithoutData(t *testing.T) {
	for name, tc := range map[string]struct {
		status, length int // length: what the header promises, 0 for the truth
		body           string
		good           bool
	}{
		"no content":   {204, 0, "", false},
		"empty":        {200, 0, "", false},
		"blank":        {200, 0, " \n", false},
		"null":         {200, 0, "null\n", false},
		"an object":    {200, 0, "{}", false},
		"a page":       {200, 0, "<html></html>", false},
		"broken off":   {200, 50, "[]", false},
		"an empty one": {200, 0, "[]", true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tc.length > 0 {
				w.Header().Set("Content-Length", strconv.Itoa(tc.length))
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		s, err := New(srv.URL, "", "k", []string{"ns1.example.net"})
		if err != nil {
			t.Fatal(err)
		}
		all, err := s.All(t.Context())
		if (err == nil) != tc.good || len(all) != 0 {
			t.Errorf("%s: zones %v, %v", name, all, err)
		}
		if !tc.good && name != "an object" {
			if err := s.Delete(t.Context(), "p1", "example.org."); err == nil {
				t.Errorf("%s: the zone counts as gone", name)
			}
		}
		if version, checks, err := s.Test(t.Context()); err == nil {
			t.Errorf("%s: the connection test passes: %q %+v", name, version, checks)
		}
		srv.Close()
	}
}

// Good JSON everywhere, and no word of PowerDNS: that is not a server to report as good.
func TestConnectionTestWantsAVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := "[]"
		if strings.HasSuffix(r.URL.Path, "/servers/localhost") {
			body = "{}"
		}
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	s, err := New(srv.URL, "", "k", []string{"ns1.example.net"})
	if err != nil {
		t.Fatal(err)
	}
	if _, checks, err := s.Test(t.Context()); err == nil || !strings.Contains(err.Error(), "names no PowerDNS version") {
		t.Fatalf("%+v %v", checks, err)
	}
}

// The operator must see what is wrong with the server, and no address: customers' requests log the same error.
func TestConnectionTestSaysWhy(t *testing.T) {
	serve := func(make func(http.Handler) *httptest.Server, answer http.HandlerFunc) string {
		srv := make(answer)
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "S3CRET-XYZ", code) }
	}
	closed := httptest.NewServer(status(200))
	closed.Close()
	plain := serve(httptest.NewServer, status(200))
	silent := serve(httptest.NewServer, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	for want, address := range map[string]string{
		"connection refused": closed.URL,
		"the certificate comes from an authority that the portal does not trust": serve(httptest.NewTLSServer, status(200)),
		"HTTP 502": serve(httptest.NewServer, status(502)),
		"HTTP 200: the answer is not from the PowerDNS API": plain,
		"the server does not speak HTTPS on this port":      strings.Replace(plain, "http:", "https:", 1),
		"no answer in time": silent,
	} {
		s, err := New(address, "", "k", []string{"ns1.example.net"})
		if err != nil {
			t.Fatal(err)
		}
		s.HTTP.Timeout = 2 * time.Second
		if _, _, err := s.Test(t.Context()); err == nil || err.Error() != "powerdns: GET failed: "+want {
			t.Errorf("got %v, want %s", err, want)
		}
	}
	for want, err := range map[string]error{
		"no such host":                                    &net.DNSError{Err: "no such host", Name: "dns.internal", IsNotFound: true},
		"the host name cannot be looked up":               &net.DNSError{Err: "server misbehaving", Name: "dns.internal"},
		"the certificate has expired or is not valid yet": &tls.CertificateVerificationError{Err: x509.CertificateInvalidError{Reason: x509.Expired}},
		"the certificate is for another host name":        &tls.CertificateVerificationError{Err: x509.HostnameError{Certificate: &x509.Certificate{}, Host: "dns.internal"}},
		"no route to the server":                          &net.OpError{Op: "dial", Err: syscall.EHOSTUNREACH},
		"the request was cancelled":                       context.Canceled,
	} {
		if got := transportReason(&url.Error{Op: "Get", URL: "https://dns.internal", Err: err}); got != want {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
}

func TestServerIsTheSameForEverySpelling(t *testing.T) {
	server := func(url, id string) string {
		s, err := New(url, id, "k", []string{"ns1.example.net"})
		if err != nil {
			t.Fatal(err)
		}
		return s.Server()
	}
	want := server("http://dns.example.net", "")
	for _, url := range []string{"http://DNS.example.net:80/", "HTTP://dns.example.net.", "http://dns.example.net/"} {
		if got := server(url, "localhost"); got != want {
			t.Errorf("%s is %q, want %q", url, got, want)
		}
	}
	for _, other := range []string{server("http://dns.example.net:8081", ""), server("https://dns.example.net", ""), server("http://dns.example.net/two", ""),
		server("http://dns2.example.net", ""), server("http://dns.example.net", "other"), server("http://[2001:db8::1]", "")} {
		if other == want {
			t.Errorf("%q is not another server", other)
		}
	}
}

// nameServer answers every SOA question over TCP: with the serial, or with REFUSED for serial 0.
func nameServer(t *testing.T, serial uint32, authoritative bool) (port string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			size := make([]byte, 2)
			_, _ = io.ReadFull(c, size)
			wire := make([]byte, binary.BigEndian.Uint16(size))
			_, _ = io.ReadFull(c, wire)
			var m dnsmessage.Message
			if m.Unpack(wire) == nil {
				m.Response, m.Authoritative = true, authoritative
				if serial == 0 {
					m.RCode = dnsmessage.RCodeRefused
				} else {
					n := m.Questions[0].Name
					m.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: n, Class: dnsmessage.ClassINET}, Body: &dnsmessage.SOAResource{NS: n, MBox: n, Serial: serial}}}
				}
				wire, _ = m.Pack()
				_, _ = c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(wire))), wire...))
			}
			_ = c.Close()
		}
	}()
	_, port, _ = net.SplitHostPort(l.Addr().String())
	return port
}

func TestConnectionTest(t *testing.T) {
	statuses := func(t *testing.T, s *Service) string {
		t.Helper()
		version, checks, err := s.Test(t.Context())
		if err != nil || version != "4.9.18" {
			t.Fatalf("%q %v", version, err)
		}
		var out []string
		for _, c := range checks {
			out = append(out, c.ID+"="+c.Status)
		}
		return strings.Join(out, " ")
	}
	// The customers' zone with the highest serial is asked for; the operator's own may be served elsewhere.
	const zones = `[{"name":"old.example.org.","account":"proxcloud:p1","serial":5},{"name":"new.example.org.","account":"proxcloud:p2","serial":7,"edited_serial":9},{"name":"operator.example.","account":"","serial":99}]`
	const good = "ns1.example.net. hostmaster.example.net. 0 10800 3600 604800 300"
	for name, tc := range map[string]struct {
		soa, zones, port, want string
		config                 int
	}{
		"all good":                       {good, zones, nameServer(t, 9, true), "api=ok soa-default=ok name-server:127.0.0.1=ok", 0},
		"placeholder":                    {placeholder, zones, nameServer(t, 9, true), "api=ok soa-default=warn name-server:127.0.0.1=ok", 0},
		"older copy":                     {good, zones, nameServer(t, 7, true), "api=ok soa-default=ok name-server:127.0.0.1=warn", 0},
		"zone unknown there":             {good, zones, nameServer(t, 0, true), "api=ok soa-default=ok name-server:127.0.0.1=fail", 0},
		"a resolver, not a name server":  {good, zones, nameServer(t, 9, false), "api=ok soa-default=ok name-server:127.0.0.1=fail", 0},
		"nothing listens":                {good, zones, "1", "api=ok soa-default=ok name-server:127.0.0.1=warn", 0},
		"no zone of a customer to go by": {good, `[{"name":"operator.example.","account":"","serial":99}]`, "1", "api=ok soa-default=ok name-servers=warn", 0},
		"settings closed":                {good, "[]", "1", "api=ok soa-default=warn name-servers=warn", 403},
		"settings fail":                  {good, "[]", "1", "api=ok soa-default=fail name-servers=warn", 503},
	} {
		t.Run(name, func(t *testing.T) {
			s := (&api{soa: tc.soa, zones: tc.zones, config: tc.config}).service(t, "127.0.0.1")
			s.DNSPort = tc.port
			if got := statuses(t, s); got != tc.want {
				t.Fatalf("%s\nwant %s", got, tc.want)
			}
		})
	}
	s := (&api{zones: "[]"}).service(t, "127.0.0.1")
	s.APIKey = "wrong"
	if _, _, err := s.Test(context.Background()); err == nil || !strings.Contains(err.Error(), "refuses the API key") {
		t.Fatalf("a wrong key: %v", err)
	}
	s.APIKey, s.ServerID = "k", "other"
	if _, _, err := s.Test(context.Background()); err == nil || !strings.Contains(err.Error(), `no server with the id "other"`) {
		t.Fatalf("a wrong server id: %v", err)
	}
}

// A resolver that has no answer for a public name is a warn for the operator, who else hears of it from a customer whose domain nobody can prove.
func TestResolversOfTheConnectionTest(t *testing.T) {
	answer := func(change func(*dnsmessage.Message)) string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				var size [2]byte
				_, _ = io.ReadFull(c, size[:])
				wire := make([]byte, binary.BigEndian.Uint16(size[:]))
				_, _ = io.ReadFull(c, wire)
				var m dnsmessage.Message
				if m.Unpack(wire) == nil {
					m.Response = true
					change(&m)
					wire, _ = m.Pack()
					_, _ = c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(wire))), wire...))
				}
				_ = c.Close()
			}
		}()
		return l.Addr().String()
	}
	soa := func(m *dnsmessage.Message) {
		q, ns := m.Questions[0], dnsmessage.MustNewName("ns.example.com.")
		m.Answers = append(m.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: q.Class, TTL: 60}, Body: &dnsmessage.SOAResource{NS: ns, MBox: ns}})
	}
	code := func(c dnsmessage.RCode) func(*dnsmessage.Message) { return func(m *dnsmessage.Message) { m.RCode = c } }
	for _, c := range []struct{ what, resolver, status, says string }{
		{"a resolver", answer(soa), "ok", "answers for public names"},
		{"a name server for its own domains", answer(code(dnsmessage.RCodeRefused)), "warn", "refuses the question for example.com"},
		{"one that fails", answer(code(dnsmessage.RCodeServerFailure)), "warn", "with an error (ServerFailure)"},
		{"a network of its own", answer(code(dnsmessage.RCodeNameError)), "warn", "has no answer for example.com"},
		{"nothing there", "127.0.0.1:1", "warn", "does not answer the portal over TCP"},
	} {
		got := TestResolvers(t.Context(), []string{c.resolver, answer(soa)})
		if len(got) != 2 || got[0].ID != "resolver:"+c.resolver || got[0].Status != c.status || !strings.Contains(got[0].Message, c.says) || got[1].Status != "ok" ||
			(c.status == "warn") != strings.Contains(got[0].Message, "no DNS resolver answered") {
			t.Errorf("%s: %+v", c.what, got)
		}
	}
}
