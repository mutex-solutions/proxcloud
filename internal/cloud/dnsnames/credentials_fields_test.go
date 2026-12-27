package dnsnames

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Only Zones may be called at save time. The named driver reads exactly the zone the form supplied.
type namedTestDriver struct {
	Driver
	zones func() ([]Zone, error)
}

func (d namedTestDriver) Zones(context.Context) ([]Zone, error) { return d.zones() }

func TestCredentialFields(t *testing.T) {
	ctx := t.Context()
	const key = "marked-private-field"
	const fields = `{"zone":"one","key":"` + key + `","region":"east"}`
	const create = `{"name":"main","provider":"named","fields":` + fields + `}`
	const path = "/dns-credentials"
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	var reads, replacements, audits int
	var readErr error
	var opened map[string]string
	zones := []Zone{{Name: "example.org", ZoneID: "one", Active: true, Editable: true}} // a read alone cannot prove writing
	p := Provider{ID: "named", Name: "Named", Zones: "named", Levels: []string{"certificates"}, Fields: []Field{
		{Name: "zone", Kind: "line", Max: 8, Pattern: `^[a-z]+$`},
		{Name: "key", Kind: "text", Max: 32, Secret: true},
		{Name: "region", Kind: "choice", Choices: []string{"east", "west"}, Optional: true},
	}, refuse: func(f map[string]string) string {
		if f["zone"] == "private" {
			return "A private zone cannot be used"
		}
		return ""
	}, open: func(f map[string]string, _ string) (Driver, error) {
		opened = maps.Clone(f)
		if f["key"] == "bad" {
			return nil, errors.New(key) // a parser's error must not be logged or returned
		}
		return namedTestDriver{zones: func() ([]Zone, error) {
			reads++
			if f["zone"] != "one" {
				t.Error("read the wrong zone")
			}
			return slices.Clone(zones), readErr
		}}, nil
	}}
	other := p
	other.ID = "other"
	original := Providers
	t.Cleanup(func() { Providers = original })
	Providers = append(slices.Clone(Providers), p, other)
	keys, err := textcrypt.NewBlobKeys("v1", map[string]string{"v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	s := NewCredentials(pgFixture(t).C("dnsCredential"), keys)
	if err := s.Store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	a := &Access{Owner: "owner", Credentials: s, Allowed: func(context.Context) error { return nil },
		Replaced: func(context.Context, *Credential) { replacements++ },
		Audit: func(action string, c *Credential, check *CheckResult) {
			audits++
			b, _ := json.Marshal([]any{action, c, check})
			checkPrivate(t, map[string]string{"key": key}, string(b))
		}}
	r := chi.NewRouter()
	Routes(r, "", func(http.ResponseWriter, *http.Request, bool) (*Access, bool) { return a, true })
	call := func(method, url, body string, status int, want string) string {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, url, strings.NewReader(body)))
		out := w.Body.String()
		checkPrivate(t, map[string]string{"key": key}, out+logs.String())
		if w.Code != status || !strings.Contains(out, want) {
			t.Fatalf("%s %s: got %d, want %d containing %q", method, url, w.Code, status, want)
		}
		return out
	}
	a.Owner = Site
	if strings.Contains(call("GET", "/certificate-options", "", 200, "cloudflare"), `"named"`) {
		t.Fatal("site offered a certificates-only driver")
	}
	call("POST", path, create, 400, "records")
	a.Owner = "owner"
	options := call("GET", "/certificate-options", "", 200, `"choices":["east","west"]`)
	if !strings.Contains(options, `"optional":true`) || !strings.Contains(options, `"zones":"named"`) {
		t.Fatal("missing provider rules")
	}
	if strings.Contains(call("GET", "/certificate-options?view=summary", "", 200, "named"), "fields") {
		t.Fatal("MCP received the credential form")
	}
	for _, c := range []struct{ from, to, want string }{
		{`"zone":"one",`, "", "zone"}, {`"one"`, `"ONE"`, "zone"}, {`"one"`, `"excessive"`, "zone"},
		{`"one"`, `"private"`, "private zone"}, {`"east"`, `"north"`, "region"}, {`"east"`, `42`, ""},
		{`"region":"east"`, `"` + key + `":"` + key + `"`, ""},
		{`"key":"` + key + `"`, `"key":"","` + key + `":"` + key + `"`, ""},
		{`"region"`, `"unknown"`, "unknown"}, {`"fields":`, `"token":"","fields":`, "token"},
		{`"fields":` + fields, `"token":"` + key + `"`, "token"}, {key, "bad", ""},
		{`"fields":` + fields, `"fields":null`, ""}, {create, create + strings.Repeat(" ", 8192), ""},
		{create, create + create, ""},
	} {
		call("POST", path, strings.Replace(create, c.from, c.to, 1), 400, c.want)
	}
	s.Keys = &textcrypt.BlobKeys{}
	call("POST", path, create, 503, "encryption key")
	s.Keys = keys
	if reads != 0 || audits != 0 {
		t.Fatal("invalid input reached the provider or the audit log")
	}
	one := zones
	zones = nil
	call("POST", path, create, 400, "no domain")
	zones = append(slices.Clone(one), Zone{Name: "example.net", ZoneID: "two"})
	call("POST", path, create, 502, "")
	zones = one
	call("POST", path, create, 200, `"levels":["certificates"]`)
	rows, err := s.rows(ctx, "owner")
	if err != nil || len(rows) != 1 || reads != 3 || audits != 1 || rows[0].Zones[0].Editable {
		t.Fatal("save must make one read and establish no write access")
	}
	row := rows[0]
	raw, _ := json.Marshal(row)
	checkPrivate(t, map[string]string{"key": key}, string(raw))
	// v0.18.0 claims a check by replacing the whole document before opening
	// the token. Only the fields its Credential knows survive that write.
	var legacy struct {
		ID        string          `json:"id"`
		ProjectID string          `json:"projectId"`
		Name      string          `json:"name"`
		Provider  string          `json:"provider"`
		KeyID     string          `json:"keyId"`
		Sealed    string          `json:"sealed"`
		Zones     []Zone          `json:"zones"`
		CreatedAt json.RawMessage `json:"createdAt"`
		CheckedAt json.RawMessage `json:"checkedAt"`
		Claim     string          `json:"claim"`
	}
	if ok, err := s.Store.Get(ctx, row.ID, &legacy); err != nil || !ok {
		t.Fatal("legacy reader could not load the row")
	}
	legacy.Claim = "old-check"
	if ok, err := s.Store.Replace(ctx, row.ID, &legacy); err != nil || !ok {
		t.Fatal("legacy reader could not claim the row")
	}
	if _, err := base64.StdEncoding.DecodeString(legacy.Sealed); err == nil {
		t.Fatal("legacy reader accepted the sealed format")
	}
	opened = nil
	if current, _, err := s.open(ctx, "owner", row.ID); err != nil || current.Sealed != row.Sealed || opened["key"] != key {
		t.Fatal("credential unreadable after a legacy claim")
	}
	encoded, ok := strings.CutPrefix(row.Sealed, "v2:")
	if !ok {
		t.Fatal("missing format 2")
	}
	blob, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keys.Open(row.KeyID, blob, []byte("dns-credential\x00owner\x00"+row.ID)); err == nil {
		t.Fatal("an older release could open the fields as a Cloudflare token")
	}
	plain, err := keys.Open(row.KeyID, blob, []byte("dns-credential\x00v2\x00named\x00owner\x00"+row.ID))
	var saved map[string]string
	if err != nil || json.Unmarshal(plain, &saved) != nil || !maps.Equal(saved, opened) {
		t.Fatal("fields not bound to provider, project and credential")
	}
	for _, change := range []func(*Credential){
		func(c *Credential) { c.Provider = "other" },
		func(c *Credential) { c.ProjectID = "foreign" },
		func(c *Credential) { c.ID = "different" },
		func(c *Credential) { c.Sealed = encoded },
		func(c *Credential) { c.Sealed = "v3:" + encoded },
	} {
		bad := row
		change(&bad)
		if _, err := s.client(&bad); err == nil {
			t.Fatal("opened a moved blob")
		}
	}
	url := path + "/" + row.ID
	put := `{"fields":` + fields + `}`
	a.Owner = "foreign"
	call("PUT", url, put, 404, "")
	call("POST", url+"/check", "", 404, "")
	a.Owner = "owner"
	call("PUT", url, `{"provider":"other","fields":`+fields+`}`, 400, "provider")
	call("PUT", url, `{"token":"`+key+`"}`, 400, "token")
	call("PUT", url, `{"token":"`+key+`","fields":`+fields+`}`, 400, "token")
	call("PUT", url, `{"fields":{"zone":"one"}}`, 400, "key")
	readErr = fmt.Errorf("%w: %s", ErrUnavailable, key)
	call("PUT", url, put, 502, "Named")
	readErr = nil
	call("PUT", url, `{"name":"renamed"}`, 200, "renamed")
	current, _, err := s.open(ctx, "owner", row.ID)
	if err != nil || current.Sealed != row.Sealed || !maps.Equal(opened, saved) || replacements != 0 || reads != 4 {
		t.Fatal("rename or failed replacement changed the credential or used a key")
	}
	call("PUT", url, `{"fields":{"zone":"one","key":"new-`+key+`"}}`, 200, "renamed")
	current, _, err = s.open(ctx, "owner", row.ID)
	if err != nil || current.Provider != p.ID || len(opened) != 2 || opened["key"] != "new-"+key || replacements != 1 || reads != 5 {
		t.Fatal("replacement did not recheck and replace the entire field set")
	}
	if summary := call("GET", path+"?view=summary", "", 200, row.ID); !strings.Contains(summary, "example.org") || strings.Contains(summary, "zoneId") || strings.Contains(summary, "fields") {
		t.Fatal("wrong MCP credential summary")
	}
}
