package dnsnames

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames/cftest"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
)

func cloudflareFake(t *testing.T, fields map[string]string) providerFake {
	cf := cftest.New(t)
	ids := []string{"z1"}
	for i := 2; i <= cfPerPage+1; i++ {
		id := fmt.Sprintf("z%d", i)
		ids = append(ids, id)
		cf.Zones = append(cf.Zones, cftest.Zone{ID: id, Name: id + ".example.org", Status: "active"})
	}
	cf.Tokens[fields["token"]] = cftest.Token{Zones: ids}
	cf.Records["z1"] = []cftest.Record{{ID: "other", Name: proofName, Type: "TXT", Content: `"foreign"`}}
	return providerFake{
		server: cf.Server, zones: len(ids),
		short: func(b bool) { cf.Set(func(s *cftest.Server) { s.Short = b }) },
		lose:  func(b bool) { cf.Set(func(s *cftest.Server) { s.Lose = b }) },
		values: func() (out []string) {
			cf.Set(func(s *cftest.Server) {
				for _, r := range s.Records["z1"] {
					if r.Name == proofName && r.Type == "TXT" {
						out = append(out, strings.Trim(r.Content, `"`))
					}
				}
			})
			return out
		},
	}
}

func TestCloudflareFixedEndpoint(t *testing.T) {
	fields := map[string]string{"token": "tok", "endpoint": "https://example.org"}
	d, err := providerByID("cloudflare").open(fields, NewCredentials(nil, nil).Endpoint)
	if err != nil || d.(cloudflare).endpoint != cloudflareAPI {
		t.Fatal("the driver did not use its fixed API address")
	}
}

// The domains of a token come page by page, with the token in the header and never in the address.
func TestZonesReadsEveryPage(t *testing.T) {
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		if r.Header.Get("Authorization") != "Bearer tok" || strings.Contains(r.URL.String(), "tok") {
			t.Errorf("request %s with %q", r.URL, r.Header.Get("Authorization"))
		}
		var page int
		_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
		n := cfPerPage
		if page == 3 {
			n = 7
		}
		var zones []string
		for i := range n {
			zones = append(zones, fmt.Sprintf(`{"id":"z%d-%d","name":"d%d-%d.example.org","status":"active"}`, page, i, page, i))
		}
		fmt.Fprintf(w, `{"success":true,"errors":[],"result":[%s],"result_info":{"total_pages":3}}`, strings.Join(zones, ","))
	}))
	defer srv.Close()
	zones, err := cloudflare{srv.URL, "tok"}.zones(context.Background())
	if err != nil || len(zones) != 2*cfPerPage+7 || pages != 3 || zones[len(zones)-1].Name != "d3-6.example.org" {
		t.Fatalf("%d zones in %d pages, err %v", len(zones), pages, err)
	}
}

func TestCloudflarePageLimit(t *testing.T) {
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pages++
		fmt.Fprint(w, `{"success":true,"result":[{"id":"z1"}],"result_info":{"total_pages":41}}`)
	}))
	defer srv.Close()
	zones, err := cloudflare{srv.URL, "tok"}.Zones(t.Context())
	if !errors.Is(err, errTooMany) || len(zones) != 0 || pages != 40 {
		t.Fatalf("%d zones, %d pages, %v", len(zones), pages, err)
	}
}

// A clear no is told from a fault: only after a clear no is it known that nothing was written.
func TestRefusalAndOutage(t *testing.T) {
	for _, tc := range []struct {
		status         int
		body           string
		refused, token bool
	}{
		{403, `{"success":false,"errors":[{"code":9109}]}`, true, true},
		{400, `{"success":false,"errors":[{"code":6003}]}`, true, true},
		{400, `{"success":false,"errors":[{"code":81054}]}`, true, false},
		{200, `{"success":false,"errors":[{"code":10000}]}`, true, true},
		{403, `<html>`, true, true},
		{429, `{"success":false,"errors":[{"code":10000}]}`, false, false},
		{503, `<html>`, false, false},
		{302, ``, false, false},
		{200, `<html>`, false, false},
		{200, `{"success":true,"result":{"id":""}}`, false, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		_, err := cloudflare{srv.URL, "tok"}.addTXT(context.Background(), "z", "a.example.org", "v")
		srv.Close()
		var no *refusal
		if got := errors.As(err, &no); err == nil || got != tc.refused || got == errors.Is(err, ErrUnavailable) || got && no.token() != tc.token {
			t.Errorf("%d %s: %v", tc.status, tc.body, err)
		}
	}
}

func TestZoneOf(t *testing.T) {
	zones := []Zone{{Name: "example.org", ZoneID: "1"}, {Name: "example.org", ZoneID: "2", Active: true}, {Name: "sub.example.org", ZoneID: "3"}}
	for name, want := range map[string]string{
		"example.org": "2", "shop.example.org": "2", "a.sub.example.org": "3", "sub.example.org": "3", "notexample.org": "", "org": "",
	} {
		got := ""
		if z := zoneOf(zones, name); z != nil {
			got = z.ZoneID
		}
		if got != want {
			t.Errorf("%s: zone %q, want %q", name, got, want)
		}
	}
}

func TestChallengeName(t *testing.T) {
	for in, want := range map[string]string{
		"shop.example.org": "_acme-challenge.shop.example.org", "*.Example.org.": "_acme-challenge.example.org",
		"bücher.example": "_acme-challenge.xn--bcher-kva.example",
		"":               "", "org": "", "a b.example.org": "", "*.*.example.org": "", "a/b.example.org": "", strings.Repeat("a.", 125) + "org": "",
	} {
		if _, got, err := challengeName(in); got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
}

// Cloudflare takes the names of a domain with other letters than ASCII in Punycode and answers them in Unicode.
func TestCloudflareUnicodeNames(t *testing.T) {
	const domain, record = "xn--bcher-kva.example", "_acme-challenge.xn--bcher-kva.example"
	ctx := t.Context()
	cf := cftest.New(t)
	cf.Zones = append(cf.Zones, cftest.Zone{ID: "z2", Name: domain, Status: "active"}, cftest.Zone{ID: "z3", Name: "Odd name", Status: "active"})
	cf.Tokens["tok"] = cftest.Token{Zones: []string{"z1", "z2", "z3"}}
	api := cloudflare{cf.URL, "tok"}
	if raw, err := api.zones(ctx); err != nil || raw[1].Name != "bücher.example" {
		t.Fatalf("the fake: %+v, %v", raw, err)
	}
	zones, err := api.Zones(ctx)
	if err != nil || len(zones) != 3 || zones[2].Name != "odd name" {
		t.Fatalf("%+v, %v", zones, err)
	}
	if z := zoneOf(zones, "shop."+domain); z == nil || z.ZoneID != "z2" {
		t.Fatalf("no zone holds the name: %+v", zones)
	}
	for range 2 { // the second finds the value of the first
		if _, err := api.AddTXT(ctx, "z2", record, "proof"); err != nil {
			t.Fatal(err)
		}
	}
	if found, err := api.RemoveTXT(ctx, "z2", record, "proof", ""); !found || err != nil || cf.Dump("z2") != "" {
		t.Fatalf("removed %t, left %q, %v", found, cf.Dump("z2"), err)
	}
	z := CloudflareZone{api: api, id: "z2", name: domain + "."}
	c := powerdns.Change{Name: "www." + domain + ".", Type: "A", TTL: 60, Add: []string{"192.0.2.1"}}
	if err := z.change(ctx, c); err != nil {
		t.Fatal(err)
	}
	if sets, err := z.Records(ctx); err != nil || len(sets) != 1 || sets[0].Name != c.Name {
		t.Fatalf("%+v, %v", sets, err)
	}
	if err := z.change(ctx, powerdns.Change{Name: c.Name, Type: "A", Remove: c.Add}); err != nil || cf.Dump("z2") != "" {
		t.Fatalf("left %q, %v", cf.Dump("z2"), err)
	}
}
