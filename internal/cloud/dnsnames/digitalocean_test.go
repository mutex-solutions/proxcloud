package dnsnames

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// https://docs.digitalocean.com/reference/api/reference/domain-records/
// The list filter takes an FQDN, but each record holds a relative name.
func digitalOceanFake(t *testing.T, fields map[string]string) providerFake {
	fields["token"] = "dop_v1_" + fields["token"]
	type record struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
		Data string `json:"data"`
		TTL  int    `json:"ttl"`
	}
	var mu sync.Mutex
	var short, lose atomic.Bool
	records := []record{{1, "_acme-challenge", "TXT", "foreign", 1800}}
	var nextID int64 = 1
	const path = "/v2/domains/example.org/records"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+fields["token"] || strings.Contains(r.RequestURI, fields["token"]) {
			t.Error("expected the token in the bearer header only")
		}
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch {
		case r.Method == "GET" && r.URL.Path == "/v2/domains":
			if q.Get("per_page") != "50" {
				t.Error("unexpected domain page size")
			}
			switch q.Get("page") {
			case "1":
				fmt.Fprint(w, `{"domains":[{"name":"example.org","ttl":1800,"zone_file":null}`)
				for i := 1; i < 50; i++ {
					fmt.Fprintf(w, `,{"name":"zone%d.example.org"}`, i)
				}
				fmt.Fprintf(w, `],"links":{"pages":{"next":"http://%s/v2/domains?page=2&per_page=50"}},"meta":{"total":51}}`, r.Host)
			case "2":
				if short.Load() {
					fmt.Fprint(w, `{"domains":[],"meta":{"total":51}}`)
					return
				}
				fmt.Fprint(w, `{"domains":[{"name":"last.example.org"}],"links":{},"meta":{"total":51}}`)
			default:
				t.Error("unexpected domain page")
			}
		case r.Method == "GET" && r.URL.Path == path:
			if q.Get("type") != "TXT" || q.Get("name") != proofName || q.Get("page") != "1" {
				t.Error("expected a TXT lookup by fully qualified name")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"domain_records": records, "meta": map[string]int{"total": len(records)}})
		case r.Method == "POST" && r.URL.Path == path:
			var rec record
			if json.NewDecoder(r.Body).Decode(&rec) != nil || rec.ID != 0 || rec.Type != "TXT" || rec.Name != "_acme-challenge" || rec.TTL != 60 || rec.Data == "" || strings.Contains(rec.Data, `"`) {
				t.Error("expected one unquoted value at the relative challenge name")
				return
			}
			nextID++
			rec.ID = nextID
			records = append(records, rec)
			if lose.Load() {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]record{"domain_record": rec})
		case (r.Method == "GET" || r.Method == "DELETE") && strings.HasPrefix(r.URL.Path, path+"/"):
			for i, rec := range records {
				if r.URL.Path == path+"/"+strconv.FormatInt(rec.ID, 10) {
					if r.Method == "GET" {
						_ = json.NewEncoder(w).Encode(map[string]record{"domain_record": rec})
						return
					}
					records = slices.Delete(records, i, i+1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Error("unexpected DigitalOcean operation")
		}
	}))
	t.Cleanup(srv.Close)
	return providerFake{server: srv, zones: 51, short: short.Store, lose: lose.Store, values: func() (out []string) {
		mu.Lock()
		defer mu.Unlock()
		for _, rec := range records {
			out = append(out, rec.Data)
		}
		return out
	}}
}

func TestDigitalOceanOptions(t *testing.T) {
	r := chi.NewRouter()
	a := &Access{Owner: "project", Credentials: NewCredentials(nil, nil)}
	Routes(r, "", func(http.ResponseWriter, *http.Request, bool) (*Access, bool) { return a, true })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/certificate-options", nil))
	var out struct {
		Data struct{ Providers []Provider }
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || !slices.ContainsFunc(out.Data.Providers, func(p Provider) bool {
		return p.ID == "digitalocean" && p.Name == "DigitalOcean" && p.Guide == "#digitalocean" && p.Proof == "fake" &&
			slices.Equal(p.Levels, []string{"certificates"}) && strings.Contains(p.Reach, "team") &&
			len(p.Fields) == 1 && p.Fields[0].Name == "token" && p.Fields[0].Secret
	}) {
		t.Error("project form must offer DigitalOcean for certificates with a team-wide warning")
	}
	a.Owner = Site
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/certificate-options", nil))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "digitalocean") {
		t.Error("the site must not offer DigitalOcean for zone editing")
	}
	w = httptest.NewRecorder()
	body := `{"name":"main","provider":"digitalocean","fields":{"token":"dop_v1_marked"}}`
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/dns-credentials", strings.NewReader(body)))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "records") || strings.Contains(w.Body.String(), "dop_v1_marked") {
		t.Error("the site must refuse the token without echoing it")
	}
}

func TestDigitalOceanCredential(t *testing.T) {
	p := providerByID("digitalocean")
	if p == nil || !slices.Equal(p.Levels, []string{"certificates"}) || p.Zones != "list" || p.Writes != "values" || p.Proof != "fake" || p.Wait != time.Minute || p.Poll != 5*time.Second || p.TTL != 60 {
		t.Fatal("missing or incorrect DigitalOcean capabilities")
	}
	if len(p.Fields) != 1 || !p.Fields[0].Secret {
		t.Fatal("expected a single secret field")
	}
	help := p.Fields[0].Help
	if !strings.Contains(help, "domain:read") || !strings.Contains(help, "domain:update") || strings.Contains(help, "domain:create") || strings.Contains(help, "domain:delete") {
		t.Error("record operations need only domain:read and domain:update")
	}
	if !strings.Contains(help, "Do not edit _acme-challenge") {
		t.Error("warn against hand edits during certificate operations")
	}
	if !strings.Contains(p.Reach, "all DNS records") || !strings.Contains(p.Reach, "every domain") || !strings.Contains(p.Reach, "team") || strings.Contains(p.Reach, "delete every domain") || !strings.Contains(p.Reach, "CNAME") {
		t.Error("warn about team-wide DNS access and offer the CNAME")
	}
	fields := map[string]string{"token": "marked"}
	if err := p.validate(fields); err == nil {
		t.Fatal("accepted a token without the personal access token prefix")
	}
	fake := digitalOceanFake(t, fields)
	if err := p.validate(fields); err != nil {
		t.Fatal(err)
	}
	input := map[string]string{"token": fields["token"], "endpoint": fake.server.URL}
	fixed, err := p.open(input, "")
	if p.validate(input) == nil || err != nil || fixed.(digitalOcean).endpoint != "https://api.digitalocean.com" {
		t.Fatal("the token must only go to DigitalOcean")
	}
	d, err := p.open(fields, fake.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	zones, err := d.Zones(t.Context())
	if err != nil || len(zones) != 51 || zones[0].ZoneID != "example.org" || !zones[0].Active || zones[50].Name != "last.example.org" ||
		!slices.Equal(zones[0].NameServers, []string{"ns1.digitalocean.com", "ns2.digitalocean.com", "ns3.digitalocean.com"}) {
		t.Fatal("incomplete domain list or missing delegation information")
	}
	if _, err := d.AddTXT(t.Context(), "example.org", "_acme-challenge.notexample.org", "one"); err == nil {
		t.Fatal("accepted a name outside the domain")
	}
	if found, _ := d.RemoveTXT(t.Context(), "example.org", proofName, "gone", "1"); found || !slices.Equal(fake.values(), []string{"foreign"}) {
		t.Fatal("cleanup trusted an old record id over the current value")
	}
}

func TestDigitalOceanListLimits(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "29")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"id":"too_many_requests","message":"API rate limit exceeded."}`)
			return
		}
		fmt.Fprint(w, `{"domains":[`)
		for i := range 50 {
			if i != 0 {
				fmt.Fprint(w, ",")
			}
			fmt.Fprintf(w, `{"name":"zone%d.page%d.example.org"}`, i, n-1)
		}
		fmt.Fprintf(w, `],"meta":{"total":2050},"links":{"pages":{"next":"http://%s/v2/domains?page=%d&per_page=50"}}}`, r.Host, n)
	}))
	defer srv.Close()
	d := digitalOcean{endpoint: srv.URL}
	if _, err := d.Zones(t.Context()); !errors.Is(err, ErrUnavailable) || calls.Load() != 1 {
		t.Fatal("ignored DigitalOcean's long Retry-After")
	}
	if zones, err := d.Zones(t.Context()); !errors.Is(err, errTooMany) || len(zones) != 0 || calls.Load() != 41 {
		t.Fatal("did not stop at the page limit")
	}
	if msg := providerByID("digitalocean").listErr(errTooMany).Error(); !strings.Contains(msg, "CNAME") || strings.Contains(msg, "Make one for the domain") {
		t.Error("a team-wide token cannot be narrowed to one domain")
	}
}

func TestDigitalOceanCreate(t *testing.T) {
	const name = "_acme-challenge.shop.example.org"
	for zone, relative := range map[string]string{"example.org": "_acme-challenge.shop", name: "@"} {
		t.Run(relative, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v2/domains/"+zone+"/records" {
					t.Error("wrong domain")
				}
				if r.Method == "GET" && r.URL.Query().Get("name") == name {
					fmt.Fprint(w, `{"domain_records":[],"meta":{"total":0}}`)
					return
				}
				var rec struct {
					Name, Type, Data string
					Flags, Tag       json.RawMessage
				}
				if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&rec) != nil || rec.Name != relative || rec.Type != "TXT" {
					t.Error("expected a relative TXT name")
				}
				if string(rec.Flags) != "null" || string(rec.Tag) != "null" {
					t.Error("the TXT request schema requires flags and tag, both null for a non-CAA record")
				}
				w.WriteHeader(http.StatusCreated)
				fmt.Fprintf(w, `{"domain_record":{"id":12,"name":%q,"type":"TXT","data":"value"}}`, relative)
			}))
			defer srv.Close()
			d := digitalOcean{endpoint: srv.URL}
			if id, err := d.AddTXT(t.Context(), zone, name, "value"); err != nil || id != "12" {
				t.Fatalf("create: %q, %v", id, err)
			}
			if _, err := d.RemoveTXT(t.Context(), zone, name, "value", "12"); !errors.Is(err, ErrUnavailable) {
				t.Fatal("a list missing the new record must not clear the probe journal")
			}
			if _, err := d.AddTXT(t.Context(), zone, name, "different"); !errors.Is(err, ErrUnavailable) {
				t.Fatal("trusted an id for the wrong value")
			}
		})
	}
}

// A list can be stale even on the immediate undo of a successful probe.
func TestDigitalOceanRechecksRecord(t *testing.T) {
	const path = "/v2/domains/example.org/records"
	for _, tc := range []struct {
		edit, record string
	}{
		{"value", `{"id":1,"type":"TXT","name":"_acme-challenge","data":"One"}`},
		{"name", `{"id":1,"type":"TXT","name":"other","data":"one"}`},
		{"type", `{"id":1,"type":"CNAME","name":"_acme-challenge","data":"one"}`},
		{"id", `{"id":2,"type":"TXT","name":"_acme-challenge","data":"one"}`},
		{"gone", ""},
	} {
		t.Run(tc.edit, func(t *testing.T) {
			var reads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.URL.Path == path:
					fmt.Fprint(w, `{"domain_records":[{"id":1,"type":"TXT","name":"_acme-challenge","data":"one"}],"meta":{"total":1}}`)
				case r.Method == "GET" && r.URL.Path == path+"/1":
					reads.Add(1)
					if tc.record == "" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					fmt.Fprintf(w, `{"domain_record":%s}`, tc.record)
				default:
					t.Error("attempted to change a record that no longer matches")
				}
			}))
			defer srv.Close()
			d := digitalOcean{endpoint: srv.URL}
			for _, id := range []string{"", "1"} {
				found, err := d.RemoveTXT(t.Context(), "example.org", proofName, "one", id)
				if found || id != "" && !errors.Is(err, ErrUnavailable) {
					t.Errorf("cleanup with id %q: found=%v, err=%v", id, found, err)
				}
			}
			if reads.Load() != 2 {
				t.Error("both the sweep and the probe must check the record by id")
			}
		})
	}
}

func TestDigitalOceanRecordPages(t *testing.T) {
	const path = "/v2/domains/example.org/records"
	const name = "_acme-challenge.shop.example.org"
	var deletes atomic.Int32
	var cut atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed a pagination URL") }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == path+"/9876543210" {
			fmt.Fprint(w, `{"domain_record":{"id":9876543210,"type":"TXT","name":"_acme-challenge.SHOP","data":"one"}}`)
			return
		}
		if r.Method == "DELETE" && r.URL.Path == path+"/9876543210" {
			deletes.Add(1)
			w.WriteHeader(http.StatusNotFound) // already removed
			return
		}
		q := r.URL.Query()
		if r.Method != "GET" || r.URL.Path != path || q.Get("type") != "TXT" || q.Get("name") != name {
			t.Error("unexpected change or lost query filter")
			return
		}
		switch q.Get("page") {
		case "1":
			// Do not assume the provider applied both filters.
			fmt.Fprint(w, `{"domain_records":[{"id":1,"type":"TXT","name":"neighbor","data":"one"},{"id":2,"type":"CNAME","name":"_acme-challenge.shop","data":"one"},{"id":3,"type":"TXT","name":"_acme-challenge.shop","data":"One"}`)
			for i := 4; i <= 50; i++ {
				fmt.Fprintf(w, `,{"id":%d,"type":"TXT","name":"_acme-challenge.shop","data":"other%d"}`, i, i)
			}
			fmt.Fprintf(w, `],"meta":{"total":51},"links":{"pages":{"next":"%s/v2/domains/example.org/records?page=2"}}}`, other.URL)
		case "2":
			if cut.Load() {
				fmt.Fprint(w, `{"domain_records":[],"meta":{"total":50}}`)
				return
			}
			fmt.Fprint(w, `{"domain_records":[{"id":9876543210,"type":"TXT","name":"_acme-challenge.SHOP","data":"one"}],"meta":{"total":51}}`)
		default:
			t.Error("unexpected page")
		}
	}))
	defer srv.Close()
	d := digitalOcean{endpoint: srv.URL}
	ctx := t.Context()
	if id, err := d.AddTXT(ctx, "example.org", name+".", "one"); err != nil || id != "9876543210" {
		t.Fatalf("missed existing value on second page: %q, %v", id, err)
	}
	if _, err := d.RemoveTXT(ctx, "example.org", name, "one", ""); err != nil || deletes.Load() != 1 {
		t.Fatalf("delete after concurrent removal: %v", err)
	}
	cut.Store(true)
	if _, err := d.RemoveTXT(ctx, "example.org", name, "One", ""); !errors.Is(err, ErrUnavailable) || deletes.Load() != 1 {
		t.Fatalf("changed total allowed a partial list: %v", err)
	}
}
