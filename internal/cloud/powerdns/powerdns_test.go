package powerdns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// fake is the smallest PowerDNS: zones by name, rrsets replaced on PATCH.
func fake(t *testing.T) *Service {
	t.Helper()
	zones := map[string]*Zone{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "k" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/servers/localhost/zones")
		name = strings.TrimPrefix(name, "/")
		switch {
		case r.Method == http.MethodGet && name == "":
			out := []Zone{}
			for _, z := range zones {
				out = append(out, *z)
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodPost:
			var in struct {
				Name, Account string
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if zones[in.Name] != nil {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"Conflict"}`))
				return
			}
			zones[in.Name] = &Zone{ID: in.Name, Name: in.Name, Account: in.Account, RRSets: []RRSet{{Name: in.Name, Type: "SOA"}, {Name: in.Name, Type: "NS"}}}
			_ = json.NewEncoder(w).Encode(zones[in.Name])
		case zones[name] == nil:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(zones[name])
		case r.Method == http.MethodPatch:
			var in struct{ RRSets []RRSet }
			_ = json.NewDecoder(r.Body).Decode(&in)
			for _, rr := range in.RRSets {
				var kept []RRSet
				for _, x := range zones[name].RRSets {
					if x.Name != rr.Name || x.Type != rr.Type {
						kept = append(kept, x)
					}
				}
				if rr.ChangeType == "REPLACE" {
					if rr.Type == "A" && rr.Records[0].Content == "bad" {
						w.WriteHeader(http.StatusUnprocessableEntity)
						_, _ = w.Write([]byte(`{"error":"Record bad: Parsing record content"}`))
						return
					}
					kept = append(kept, rr)
				}
				zones[name].RRSets = kept
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete:
			delete(zones, name)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	s, err := New(srv.URL, "", "k", []string{"ns1.example.net"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestZoneOwnership(t *testing.T) {
	s, ctx := fake(t), context.Background()
	z, err := s.Create(ctx, "p1", "Example.ORG")
	if err != nil || z.Name != "example.org." {
		t.Fatalf("create: %+v %v", z, err)
	}
	if _, err := s.Create(ctx, "p2", "example.org."); !errors.Is(err, ErrZone) {
		t.Fatalf("a taken name: %v", err)
	}
	if _, err := s.Create(ctx, "p1", "nodot"); !errors.Is(err, ErrZone) {
		t.Fatalf("a bad name: %v", err)
	}
	// Another project sees nothing and can change nothing.
	if list, _ := s.List(ctx, "p2"); len(list) != 0 {
		t.Fatalf("p2 lists %v", list)
	}
	if _, err := s.Records(ctx, "p2", "example.org."); !errors.Is(err, ErrZone) {
		t.Fatalf("foreign records: %v", err)
	}
	if err := s.SetRecord(ctx, "p2", "example.org.", "www", "A", 60, []string{"192.0.2.1"}, nil); !errors.Is(err, ErrZone) {
		t.Fatalf("foreign write: %v", err)
	}
	if err := s.Delete(ctx, "p2", "example.org."); err != nil {
		t.Fatalf("foreign delete is a no-op: %v", err)
	}
	if list, _ := s.List(ctx, "p1"); len(list) != 1 {
		t.Fatalf("the zone must survive a foreign delete: %v", list)
	}
}

func TestRecords(t *testing.T) {
	s, ctx := fake(t), context.Background()
	if _, err := s.Create(ctx, "p1", "example.org"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRecord(ctx, "p1", "example.org.", "www", "a", 0, []string{"192.0.2.1"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRecord(ctx, "p1", "example.org.", "@", "TXT", 60, []string{"hello"}, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Records(ctx, "p1", "example.org.")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]RRSet{}
	for _, r := range rows {
		if r.Type == "SOA" {
			t.Fatal("the SOA must stay out")
		}
		found[r.Name+r.Type] = r
	}
	if www := found["www.example.org.A"]; www.TTL != 3600 || www.Records[0].Content != "192.0.2.1" {
		t.Fatalf("www = %+v", www)
	}
	if txt := found["example.org.TXT"]; txt.Records[0].Content != `"hello"` {
		t.Fatalf("txt = %+v", txt)
	}
	for _, tt := range []struct{ name, typ, content string }{
		{"www.other.org.", "A", "192.0.2.1"}, // outside the zone
		{"@", "SOA", "x"},                    // the server's
		{"@", "NS", "ns.evil.example."},      // who serves the zone
		{"www", "A", "bad"},                  // the server refuses the content
	} {
		if err := s.SetRecord(ctx, "p1", "example.org.", tt.name, tt.typ, 60, []string{tt.content}, nil); !errors.Is(err, ErrZone) {
			t.Fatalf("%s %s: %v", tt.name, tt.typ, err)
		}
	}
	if err := s.SetRecord(ctx, "p1", "example.org.", "sub", "NS", 60, []string{"ns.sub.example."}, nil); err != nil {
		t.Fatalf("a delegation below the apex: %v", err)
	}
	if err := s.DeleteRecord(ctx, "p1", "example.org.", "www", "A", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRecord(ctx, "p1", "example.org.", "@", "NS", nil); !errors.Is(err, ErrZone) {
		t.Fatalf("deleting the apex NS: %v", err)
	}
}

func TestEditorTXTBackslashes(t *testing.T) {
	s, ctx := fake(t), t.Context()
	const zone = "example.org."
	if _, err := s.Create(ctx, "p1", zone); err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]string{
		`path=C:\Data\Reports`: `"path=C:\\Data\\Reports"`,
		`ends\`:                `"ends\\"`,
		`v=DKIM1\; k=rsa`:      `"v=DKIM1\\; k=rsa"`,
		`"v=DKIM1\; k=rsa"`:    `"v=DKIM1\; k=rsa"`,
	} {
		if err := s.SetRecord(ctx, "p1", zone, "@", "TXT", 60, []string{input}, nil); err != nil {
			t.Fatal(err)
		}
		sets, err := s.Records(ctx, "p1", zone)
		if err != nil {
			t.Fatal(err)
		}
		txt, _ := Find(sets, zone, "TXT")
		if len(txt.Records) != 1 || txt.Records[0].Content != want {
			t.Errorf("SetRecord(%q) stored %+v, want %s", input, txt.Records, want)
		}
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// status stands for an answer with this code.
type status int

func (s status) Error() string { return http.StatusText(int(s)) }

// A change that never reached the server, or that it refused, is told from one that had no answer: only that one can arrive later.
func TestAChangeThatWasNotSent(t *testing.T) {
	s := fake(t)
	if _, err := s.Create(t.Context(), "p1", "example.org"); err != nil {
		t.Fatal(err)
	}
	real := s.HTTP.Transport
	if real == nil {
		real = http.DefaultTransport
	}
	for _, c := range []struct {
		what, method string
		err          error
		unsent       bool
	}{
		{"the zone could not be read", http.MethodGet, io.ErrUnexpectedEOF, true},
		{"no connection for the change", http.MethodPatch, &net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{"no answer to the change", http.MethodPatch, io.ErrUnexpectedEOF, false},
		{"it refused the change", http.MethodPatch, status(http.StatusForbidden), true},
		{"it failed at the change", http.MethodPatch, status(http.StatusBadGateway), false},
	} {
		s.HTTP.Transport = transport(func(r *http.Request) (*http.Response, error) {
			if code := status(0); r.Method == c.method && errors.As(c.err, &code) {
				return &http.Response{StatusCode: int(code), Body: http.NoBody, Request: r}, nil
			} else if r.Method == c.method {
				return nil, c.err
			}
			return real.RoundTrip(r)
		})
		err := s.Change(t.Context(), "p1", "example.org", []Change{{Name: "www.example.org.", Type: "A", TTL: 60, Add: []string{"192.0.2.1"}}})
		if err == nil || errors.Is(err, ErrNotSent) != c.unsent || errors.Is(err, ErrZone) {
			t.Errorf("%s: %v", c.what, err)
		}
	}
}

// A zone must not sit above or below what the project does not own: the server answers from the longest match.
func TestZoneOverlap(t *testing.T) {
	s, ctx := fake(t), context.Background()
	if _, err := s.Create(ctx, "a", "victim.org"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, "a", "deep.parent.org"); err != nil {
		t.Fatal(err)
	}
	var operator Zone
	if err := s.do(ctx, http.MethodPost, "/zones", map[string]any{"name": "operator.org.", "account": ""}, &operator); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"www.victim.org",    // a child of another project's zone
		"a.b.victim.org",    // deeper
		"parent.org",        // a parent of another project's zone
		"api.operator.org",  // a child of an operator zone
		"example.net",       // holds the name server host
		"ns1.example.net",   // is the name server host
		"x.ns1.example.net", // below it
		"co.uk",             // a public suffix
	} {
		if _, err := s.Create(ctx, "b", name); !errors.Is(err, ErrZone) {
			t.Fatalf("%s: %v", name, err)
		}
		if list, _ := s.List(ctx, "b"); len(list) != 0 {
			t.Fatalf("%s left a zone: %v", name, list)
		}
	}
	for _, name := range []string{"notvictim.org", "other.co.uk"} { // a shared suffix is not a parent
		if _, err := s.Create(ctx, "b", name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := s.Create(ctx, "a", "www.victim.org"); err != nil {
		t.Fatalf("a child of the project's own zone: %v", err)
	}
	if _, err := s.Create(ctx, "a", "parent.org"); err != nil {
		t.Fatalf("a parent of the project's own zone: %v", err)
	}
}

// Two creates passing the check together: the one that sees the other after its POST gives its zone back.
func TestZoneOverlapRace(t *testing.T) {
	s, ctx := fake(t), context.Background()
	inner := s.HTTP.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	raced := false
	s.HTTP.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && !raced { // the rival lands right after our check
			raced = true
			if _, err := s.Create(ctx, "a", "victim.org"); err != nil {
				t.Fatal(err)
			}
		}
		return inner.RoundTrip(r)
	})
	if _, err := s.Create(ctx, "b", "www.victim.org"); !errors.Is(err, ErrZone) {
		t.Fatalf("the overlap must be refused: %v", err)
	}
	if list, _ := s.List(ctx, "b"); len(list) != 0 {
		t.Fatalf("the loser's zone stayed: %v", list)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRecordName(t *testing.T) {
	for in, want := range map[string]string{
		"":                 "example.org.",
		"@":                "example.org.",
		"www":              "www.example.org.",
		"www.example.org":  "www.example.org.",
		"WWW.Example.org.": "www.example.org.",
		"example.org":      "example.org.",
		"example.org.":     "example.org.",
		"a.b":              "a.b.example.org.",
		"notexample.org":   "notexample.org.example.org.",
	} {
		if got, err := recordName("example.org.", in); err != nil || got != want {
			t.Errorf("%q = %q %v, want %q", in, got, err, want)
		}
	}
	if _, err := recordName("example.org.", "www.other.org."); !errors.Is(err, ErrZone) {
		t.Fatalf("outside the zone: %v", err)
	}
	// The server would take both for www.example.org.
	for _, in := range []string{`w\119w`, `\www.example.org.`} {
		if _, err := recordName("example.org.", in); !errors.Is(err, ErrZone) {
			t.Errorf("%s: %v", in, err)
		}
	}
}

func TestRecordLimits(t *testing.T) {
	const zone = "example.org."
	full := make([]RRSet, maxZoneSets+1)
	for i := range full {
		full[i] = RRSet{Name: fmt.Sprintf("name%d.%s", i, zone), Type: "TXT", Records: []Record{{Content: `"value"`}}}
	}
	put := func(live []RRSet, name string, n int, merge Merge) error {
		_, err := SetOf(zone, live, name, "TXT", 60, slices.Repeat([]string{"value"}, n), merge)
		return err
	}
	if err := put(full[:maxZoneSets-1], "new", maxRecordValues, nil); err != nil {
		t.Fatal("at both limits:", err)
	}
	if err := put(nil, "new", maxRecordValues+1, nil); !errors.Is(err, ErrRecordLimit) {
		t.Fatal("too many values:", err)
	}
	if err := put(full[:maxZoneSets], "new", 1, nil); !errors.Is(err, ErrRecordLimit) {
		t.Fatal("full zone:", err)
	}
	if err := put(full, "name0", 1, nil); err != nil {
		t.Fatal("replace in full zone:", err)
	}
	if set, err := NoneOf(zone, full, "name0", "TXT", nil); err != nil || len(set.Records) != 0 {
		t.Fatal("delete in full zone:", err)
	}
	full[0].Records = slices.Repeat(full[0].Records, maxRecordValues+2)
	if err := put(full, "name0", maxRecordValues+1, nil); err != nil {
		t.Fatal("shrink a legacy set:", err)
	}
	if err := put(full, "name0", maxRecordValues+3, nil); !errors.Is(err, ErrRecordLimit) {
		t.Fatal("grow a legacy set:", err)
	}
	keep := func(was, set RRSet) (RRSet, error) {
		set.Records = append(set.Records, was.Records...)
		return set, nil
	}
	if err := put(full, "name1", maxRecordValues, keep); !errors.Is(err, ErrRecordLimit) {
		t.Fatal("merged values count toward the limit:", err)
	}
}

// The key goes to the address that the operator entered and to no other, and a change that a redirect swallowed is no success.
func TestRedirectIsNotFollowed(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("redirected: %s, key %q", r.Method, r.Header.Get("X-API-Key"))
		_, _ = io.WriteString(w, `{"version":"4.9.18"}`)
	}))
	t.Cleanup(other.Close)
	for _, status := range []int{301, 302, 307, 308} {
		srv := httptest.NewServer(http.RedirectHandler(other.URL, status))
		t.Cleanup(srv.Close)
		s, err := New(srv.URL, "", "k", []string{"ns1.example.net"})
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			if err := s.do(t.Context(), method, "/zones/example.org.", nil, nil); apiError(err) != status {
				t.Errorf("%s, %d: %v", method, status, err)
			}
		}
		if err := s.patch(t.Context(), "example.org.", RRSet{Name: "www.example.org.", Type: "A"}); !errors.Is(err, ErrNotSent) || apiError(err) != status {
			t.Errorf("PATCH, %d: %v", status, err)
		}
		if _, _, err := s.Test(t.Context()); err == nil || !strings.Contains(err.Error(), "enter the final address") {
			t.Errorf("connection test, %d: %v", status, err)
		}
	}
}
