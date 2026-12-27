package dnsnames

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames/cftest"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestCloudflareOptions(t *testing.T) {
	r := chi.NewRouter()
	Routes(r, "", func(http.ResponseWriter, *http.Request, bool) (*Access, bool) {
		return &Access{Credentials: NewCredentials(nil, nil)}, true
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/certificate-options", nil))
	const want = `{"data":{"providers":[{"id":"cloudflare","name":"Cloudflare","fields":[{"name":"token","label":"API token","secret":true,"help":"A token needs two rights at Cloudflare, for the domain it is for: Zone, DNS, Edit and Zone, Zone, Read. Make it for one domain alone. The Global API Key is not taken: it opens the whole account"}]}]}}` + "\n"
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("options: %d %s", w.Code, w.Body)
	}
}

// A token with an unfinished check, as stored before the driver. Record what
// reaches Cloudflare, replacing only the random part of the new test value.
func TestCloudflareStoredToken(t *testing.T) {
	ctx := t.Context()
	keys, err := textcrypt.NewBlobKeys("v1", map[string]string{"v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	s := NewCredentials(pgFixture(t).C("dnsCredential"), keys)
	if err := s.Store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	const name = "_acme-challenge.example.org"
	old, next := strings.Repeat("old-", 10), strings.Repeat("new-", 10)
	aad := []byte("dns-credential\x00owner\x00token-id")
	key, blob, err := keys.Seal([]byte(old), aad)
	if err != nil {
		t.Fatal(err)
	}
	legacy := `{"id":"token-id","projectId":"owner","name":"main","provider":"cloudflare","keyId":"` + key +
		`","sealed":"` + base64.StdEncoding.EncodeToString(blob) + `","zones":[{"name":"example.org","zoneId":"z1","active":true,"editable":false}],` +
		`"createdAt":"2026-01-01T00:00:00Z","probes":[{"zoneId":"z1","name":"` + name + `","value":"pending","at":"2026-01-02T00:00:00Z"}]}`
	var row Credential
	if err := json.Unmarshal([]byte(legacy), &row); err != nil {
		t.Fatal(err)
	}
	if raw, err := json.Marshal(row); err != nil || string(raw) != legacy {
		t.Fatal("stored credential format changed")
	}
	if _, err := s.Store.InsertOne(ctx, &row); err != nil {
		t.Fatal(err)
	}
	cf := cftest.New(t)
	cf.Tokens[old] = cftest.Token{Zones: []string{"z1"}}
	cf.Tokens[next] = cf.Tokens[old]
	cf.Records["z1"] = []cftest.Record{{ID: "left", Type: "TXT", Name: name, Content: `"pending"`}}
	var calls []string
	probeValue := regexp.MustCompile(`proxcloud-check-[A-Za-z0-9_-]{32}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		which := map[string]string{"Bearer " + old: "old", "Bearer " + next: "new"}[r.Header.Get("Authorization")]
		if which == "" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("wrong Cloudflare headers")
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		line := which + " " + r.Method + " " + r.RequestURI
		if len(body) != 0 {
			line += " " + probeValue.ReplaceAllString(string(body), "probe")
		}
		calls = append(calls, line)
		cf.Config.Handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	s.Endpoint = srv.URL
	if rows, err := s.List(ctx, "owner"); err != nil || len(rows) != 1 || len(rows[0].Pending) != 1 {
		t.Fatalf("list: %v, %v", rows, err)
	}
	c, check, err := s.Check(ctx, "owner", row.ID, "example.org")
	if err != nil || !check.OK || len(c.Probes) != 0 || c.Sealed != row.Sealed {
		t.Fatalf("check: %v, %v", check, err)
	}
	place, err := s.Zone(ctx, "owner", row.ID, "z1", "example.org")
	if err != nil || place.Key != "cloudflare/z1" || place.NoWrite != "" {
		t.Fatalf("zone: %s, %v", place.NoWrite, err)
	}
	if recs, err := place.Backend.Records(ctx); err != nil || len(recs) != 0 {
		t.Fatalf("records: %v, %v", recs, err)
	}
	for range 2 {
		if err := s.AddTXT(ctx, "owner", row.ID, name, "proof"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RemoveTXT(ctx, "owner", name, "proof"); err != nil {
		t.Fatal(err)
	}
	c, err = s.Update(ctx, "owner", row.ID, "", next, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	blob, err = base64.StdEncoding.DecodeString(c.Sealed)
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := keys.Open(c.KeyID, blob, aad); err != nil || string(plain) != next {
		t.Fatal("replacement is not a sealed token in the original format")
	}
	const want = `old GET /zones?page=1&per_page=50
old GET /zones/z1/dns_records?name=_acme-challenge.example.org&per_page=1000&type=TXT
old DELETE /zones/z1/dns_records/left?
old POST /zones/z1/dns_records? {"content":"\"probe\"","name":"_acme-challenge.example.org","ttl":60,"type":"TXT"}
old DELETE /zones/z1/dns_records/new1?
old GET /zones/z1/dns_records?page=1&per_page=5000
old GET /zones/z1/dns_records?name=_acme-challenge.example.org&per_page=1000&type=TXT
old POST /zones/z1/dns_records? {"content":"\"proof\"","name":"_acme-challenge.example.org","ttl":60,"type":"TXT"}
old GET /zones/z1/dns_records?name=_acme-challenge.example.org&per_page=1000&type=TXT
old GET /zones/z1/dns_records?name=_acme-challenge.example.org&per_page=1000&type=TXT
old DELETE /zones/z1/dns_records/new2?
new GET /zones?page=1&per_page=50`
	if got := strings.Join(calls, "\n"); got != want {
		t.Fatalf("Cloudflare requests:\n%s", got)
	}
}
