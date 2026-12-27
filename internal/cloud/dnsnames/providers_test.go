package dnsnames

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const proofName = "_acme-challenge.example.org"

// Each fake starts with a foreign value at proofName in the first zone.
type providerFake struct {
	server                  *httptest.Server
	zones                   int
	short                   func(bool) // cut the zone list short
	lose                    func(bool) // lose the answer after writing
	values                  func() []string
	addMethod, removeMethod string // writes to the existing set at proofName; defaults are POST and DELETE
}

// The test-only provider speaks the fake's protocol, but has no record ids
// or editor. Even a successful check has to remove its probe by value.
type noIDs struct{ Driver }

func (d noIDs) AddTXT(ctx context.Context, zoneID, name, value string) (string, error) {
	_, err := d.Driver.AddTXT(ctx, zoneID, name, value)
	return "", err
}

func TestProviders(t *testing.T) {
	original := Providers
	t.Cleanup(func() { Providers = original })
	other := Providers[0]
	other.ID, other.Name, other.Levels = "test-only", "Test DNS", []string{"certificates"}
	other.open = func(fields map[string]string, base string) (Driver, error) {
		d, err := original[0].open(fields, base)
		return noIDs{d}, err
	}
	Providers = append(slices.Clone(Providers), other)
	fakes := map[string]func(*testing.T, map[string]string) providerFake{
		"cloudflare": cloudflareFake, "desec": desecFake, "test-only": cloudflareFake, "digitalocean": digitalOceanFake,
	}
	for i, p := range Providers {
		t.Run(p.ID, func(t *testing.T) {
			if p.ID == "" || providerByID(p.ID) != &Providers[i] || p.open == nil || fakes[p.ID] == nil {
				t.Fatal("missing or duplicate provider, driver or fake")
			}
			if !slices.Contains([]string{"values", "guarded-set", "set"}, p.Writes) || p.Wait <= 0 || p.Wait > 10*time.Minute || p.Poll <= 0 || p.Poll >= p.Wait {
				t.Fatalf("unsupported writes %q, wait %s or poll %s", p.Writes, p.Wait, p.Poll)
			}
			fields := map[string]string{}
			for _, f := range p.Fields {
				if !slices.Contains([]string{"line", "text", "choice"}, f.Kind) || strings.ContainsAny(f.Name, ":/") ||
					slices.Contains([]string{"address", "endpoint", "host", "url", "base_url", "api_url"}, strings.ToLower(f.Name)) {
					t.Fatalf("provider must have a fixed address, got %q %q", f.Name, f.Kind)
				}
				fields[f.Name] = "marked-" + f.Name + "-" + strings.Repeat("x", 32)
			}
			var logs bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() {
				slog.SetDefault(before)
				checkPrivate(t, fields, logs.String())
			})
			fake := fakes[p.ID](t, fields)
			d, err := p.open(fields, fake.server.URL)
			if err != nil {
				t.Fatal("could not open test credential")
			}
			if _, ok := d.(Zoner); ok != slices.Contains(p.Levels, "records") {
				t.Fatal("record editing does not match provider levels")
			}
			t.Run("values", func(t *testing.T) { testValues(t, d, fake) })
			t.Run("errors", func(t *testing.T) {
				zones, err := d.Zones(t.Context())
				if err != nil || len(zones) == 0 {
					t.Fatal("missing test zone")
				}
				testProviderErrors(t, p, fields, fake, zones[0].ZoneID)
				if logs.Len() == 0 {
					t.Fatal("no causes logged")
				}
			})
			t.Run("routes", func(t *testing.T) { testProviderRoutes(t, p, fields, fake) })
		})
	}
}

func testValues(t *testing.T, d Driver, fake providerFake) {
	ctx := t.Context()
	zones, err := d.Zones(ctx)
	if err != nil || len(zones) != fake.zones || zones[0].Name != "example.org" {
		t.Fatalf("zones: %d, %v", len(zones), err)
	}
	fake.short(true)
	if partial, err := d.Zones(ctx); len(partial) != 0 || !errors.Is(err, ErrUnavailable) && !errors.Is(err, errTooMany) {
		t.Fatalf("short list: %d, %v", len(partial), err)
	}
	fake.short(false)
	zone := zones[0].ZoneID
	want := func(values ...string) {
		t.Helper()
		got := fake.values()
		slices.Sort(got)
		if !slices.Equal(got, values) {
			t.Fatalf("values: %v, want %v", got, values)
		}
	}
	for _, v := range []string{"one", "one", "two"} {
		if _, err := d.AddTXT(ctx, zone, proofName, v); err != nil {
			t.Fatal(err)
		}
	}
	want("foreign", "one", "two")
	for _, expected := range []bool{true, false} {
		if found, err := d.RemoveTXT(ctx, zone, proofName, "one", ""); err != nil || found != expected {
			t.Fatalf("remove: %v, %v, want found=%v", found, err, expected)
		}
		want("foreign", "two")
	}
	fake.lose(true)
	if _, err := d.AddTXT(ctx, zone, proofName, "lost"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("lost answer: %v", err)
	}
	fake.lose(false)
	want("foreign", "lost", "two")
	for _, v := range []string{"lost", "two"} {
		if found, err := d.RemoveTXT(ctx, zone, proofName, v, ""); err != nil || !found {
			t.Fatalf("cleanup: %v, %v", found, err)
		}
	}
	want("foreign")
}

func checkPrivate(t *testing.T, fields map[string]string, text string) {
	t.Helper()
	if strings.Contains(text, "http://") || strings.Contains(text, "https://") {
		t.Error("provider URL escaped")
	}
	for name, value := range fields {
		if strings.Contains(text, value) {
			t.Errorf("provider field %q escaped", name)
		}
	}
}

// Fail only the requested method so a lookup cannot mask a write failure.
func (fake providerFake) fault(t *testing.T, fields map[string]string, method string, status int) string {
	return fake.faultAfter(t, fields, method, status, 0)
}

func (fake providerFake) faultAfter(t *testing.T, fields map[string]string, method string, status int, pass int32) string {
	var hits atomic.Int32
	var location string
	if status == http.StatusTemporaryRedirect {
		target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed redirect") }))
		t.Cleanup(target.Close)
		location = target.URL
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method || hits.Add(1) <= pass {
			fake.server.Config.Handler.ServeHTTP(w, r)
			return
		}
		if status == 0 {
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Location", location)
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"success":false,"errors":[{"code":9109,"message":%q}]}`, fmt.Sprint(fields))
	}))
	t.Cleanup(func() {
		srv.Close()
		if hits.Load() <= pass {
			t.Errorf("never returned status %d for %s", status, method)
		}
	})
	return srv.URL
}

func testProviderErrors(t *testing.T, p Provider, fields map[string]string, fake providerFake, zone string) {
	ctx := t.Context()
	addMethod := cmp.Or(fake.addMethod, http.MethodPost)
	removeMethod := cmp.Or(fake.removeMethod, http.MethodDelete)
	for _, status := range []int{401, 403, 429, 500, 0, 307} {
		open := func(method string) Driver {
			d, err := p.open(fields, fake.fault(t, fields, method, status))
			if err != nil {
				t.Fatal("could not open test credential")
			}
			return d
		}
		d := open(http.MethodGet)
		_, list := d.Zones(ctx)
		_, addRead := d.AddTXT(ctx, zone, proofName, "one")
		_, removeRead := d.RemoveTXT(ctx, zone, proofName, "one", "")
		_, add := open(addMethod).AddTXT(ctx, zone, proofName, "one")
		_, remove := open(removeMethod).RemoveTXT(ctx, zone, proofName, "foreign", "")
		for _, err := range []error{list, addRead, removeRead, add, remove} {
			var no *refusal
			if status == 401 || status == 403 {
				if !errors.As(err, &no) || !no.token() || no.status != status {
					t.Fatalf("status %d did not refuse the key", status)
				}
			} else if !errors.Is(err, ErrUnavailable) || errors.As(err, &no) {
				t.Fatalf("status %d must be an outage, not a refusal", status)
			}
			var u *url.Error
			if errors.As(err, &u) {
				t.Error("error retained the request URL")
			}
			w := httptest.NewRecorder()
			httpx.WriteError(w, p.listErr(err)) // also logs the cause
			checkPrivate(t, fields, err.Error()+w.Body.String())
		}
	}
}

func testProviderRoutes(t *testing.T, p Provider, fields map[string]string, fake providerFake) {
	ctx := t.Context()
	keys, err := textcrypt.NewBlobKeys("v1", map[string]string{"v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	s := NewCredentials(pgFixture(t).C("dnsCredential"), keys)
	s.Endpoint = fake.server.URL
	if err := s.Store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	var audit bytes.Buffer
	access := &Access{Credentials: s, Owner: "owner", Allowed: func(context.Context) error { return nil },
		Audit: func(action string, c *Credential, check *CheckResult) {
			// Check all the inputs to the audit event, not just its metadata.
			if err := json.NewEncoder(&audit).Encode([]any{action, c, check}); err != nil {
				t.Fatal(err)
			}
		}}
	r := chi.NewRouter()
	Routes(r, "", func(http.ResponseWriter, *http.Request, bool) (*Access, bool) { return access, true })
	request := func(method, path, body string, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		checkPrivate(t, fields, w.Body.String()+audit.String())
		if w.Code != status {
			t.Fatalf("%s: status %d, want %d", path, w.Code, status)
		}
	}
	post := func(path, body string, status int) {
		t.Helper()
		request(http.MethodPost, path, body, status)
	}
	body, err := json.Marshal(map[string]any{"name": "main", "provider": p.ID, "fields": fields})
	if err != nil {
		t.Fatal(err)
	}
	fake.short(true)
	post("/dns-credentials", string(body), 502)
	fake.short(false)
	post("/dns-credentials", string(body), 200)
	rows, err := s.List(ctx, "owner")
	if err != nil || len(rows) != 1 || rows[0].Provider != p.ID {
		t.Fatal("missing credential")
	}
	id, zone := rows[0].ID, rows[0].Zones[0].ZoneID
	addMethod := cmp.Or(fake.addMethod, http.MethodPost)
	removeMethod := cmp.Or(fake.removeMethod, http.MethodDelete)
	settle := func() {
		t.Helper()
		if p.Writes == "set" || p.Writes == "guarded-set" {
			// The fake cannot have a pending write. Advance the persisted
			// deadline to exercise retries without waiting out the window.
			key := "dns-txt:" + p.ID + "/" + zone + "/" + proofName
			if _, err := s.Store.DB().C("dnsTXTChange").SetByID(ctx, key, pgdoc.M{"until": time.Now().Add(-time.Minute)}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	if p.ID == "cloudflare" {
		for _, replace := range []bool{false, true} {
			if replace {
				request(http.MethodPut, "/dns-credentials/"+id, string(body), 200)
			}
			var row Credential
			if ok, err := s.Store.Get(ctx, id, &row); !ok || err != nil {
				t.Fatal("missing Cloudflare credential")
			}
			blob, err := base64.StdEncoding.DecodeString(row.Sealed)
			if err != nil {
				t.Fatal("Cloudflare fields changed the stored format")
			}
			plain, err := keys.Open(row.KeyID, blob, []byte("dns-credential\x00owner\x00"+id))
			if err != nil || string(plain) != fields["token"] {
				t.Fatal("older releases cannot read the Cloudflare token")
			}
		}
	} else {
		legacy := fmt.Sprintf(`{"name":"legacy","provider":%q,"token":%q}`, p.ID, fields["token"])
		post("/dns-credentials", legacy, 400)
		request(http.MethodPut, "/dns-credentials/"+id, fmt.Sprintf(`{"token":%q}`, fields["token"]), 400)
	}
	_, err = s.Zone(ctx, "owner", id, zone, "example.org")
	if (err == nil) != slices.Contains(p.Levels, "records") {
		t.Fatal("stored token opened the wrong kind of driver")
	}
	path := "/dns-credentials/" + id + "/check"
	const probeBody = `{"name":"example.org"}`
	post(path, probeBody, 200)
	if !strings.Contains(audit.String(), "Writing proved for "+proofName) {
		t.Error("write check must name the record, not claim the whole zone")
	}
	post(path, `{}`, 200) // listing again must preserve the name, not infer it from the domain
	if rows, err := s.List(ctx, "owner"); err != nil || len(rows) != 1 || rows[0].Zones[0].ProvedFor != proofName {
		t.Error("the domain lost the name at which writing was proved")
	}
	if !slices.Equal(fake.values(), []string{"foreign"}) {
		t.Fatal("probe changed existing records")
	}
	for _, status := range []int{429, 500, 0, 307} {
		s.Endpoint = fake.fault(t, fields, http.MethodGet, status)
		post(path, `{}`, 502)
		for _, method := range []string{http.MethodGet, addMethod} {
			s.Endpoint = fake.fault(t, fields, method, status)
			err := s.AddTXT(ctx, "owner", id, proofName, "one")
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("%s status %d did not leave the token usable", method, status)
			}
			checkPrivate(t, fields, err.Error())
			settle()
		}
		rows, err := s.List(ctx, "owner")
		if err != nil || len(rows) != 1 || rows[0].Problem != "" || !rows[0].Zones[0].Editable {
			t.Fatalf("status %d marked the token", status)
		}
		view, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		checkPrivate(t, fields, string(view))
	}
	// The probe and the sweep log failed deletes separately. The next probe
	// clears the old value, then reports a failed write through the route.
	var pass int32
	if addMethod == removeMethod {
		pass = 1 // let the add through before failing the removal
	}
	s.Endpoint = fake.faultAfter(t, fields, removeMethod, 500, pass)
	post(path, probeBody, 200)
	settle()
	s.Endpoint = fake.fault(t, fields, removeMethod, 403)
	s.Sweep(ctx)
	s.Endpoint = fake.faultAfter(t, fields, addMethod, 500, pass)
	post(path, probeBody, 502)
	settle()
	refused := http.StatusForbidden
	if p.ID == "desec" {
		refused = http.StatusUnauthorized // a deSEC write policy may return 403 for just one record
	}
	s.Endpoint = fake.fault(t, fields, addMethod, refused)
	if err := s.AddTXT(ctx, "owner", id, proofName, "one"); err == nil {
		t.Fatal("refused write succeeded")
	}
	if rows, err := s.List(ctx, "owner"); err != nil || len(rows) != 1 || !strings.HasPrefix(rows[0].Problem, p.Name+" refused") {
		t.Error("refused write did not name its provider")
	}
	s.Endpoint = fake.fault(t, fields, http.MethodGet, http.StatusForbidden)
	post(path, `{}`, 200)
	if rows, err := s.List(ctx, "owner"); err != nil || len(rows) != 1 || rows[0].Zones[0].ProvedFor != "" {
		t.Error("refused token still has proof")
	}
	if !strings.Contains(audit.String(), p.Name+" does not accept this token") {
		t.Fatal("refusal not audited")
	}
}

func TestProviderHTTP(t *testing.T) {
	if providerClient.Timeout != 10*time.Second {
		t.Fatalf("timeout: %s", providerClient.Timeout)
	}
	for _, tc := range []struct {
		err  error
		kind string
	}{{context.DeadlineExceeded, "deadline"}, {context.Canceled, "canceled"}, {syscall.ECONNREFUSED, "refused"}, {tls.RecordHeaderError{}, "TLS"}} {
		err := networkError(&url.Error{URL: "https://example.org", Err: tc.err})
		if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), tc.kind) || strings.Contains(err.Error(), "example.org") {
			t.Errorf("lost network error kind %q or kept URL", tc.kind)
		}
	}
	if _, err := providerRequest(t.Context(), http.MethodGet, "https://example.org/%zz", nil, nil); err != ErrUnavailable {
		t.Error("invalid request URL was not discarded")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/date" {
			w.Header().Set("Retry-After", time.Now().UTC().Add(time.Minute).Format(http.TimeFormat))
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Retry-After", "12")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write(make([]byte, (8<<20)+1))
	}))
	defer srv.Close()
	r, err := providerRequest(t.Context(), http.MethodGet, srv.URL, nil, nil)
	if !errors.Is(err, ErrUnavailable) || r.retryAfter != 12*time.Second || len(r.body) != 8<<20 {
		t.Fatalf("provider limit: %s, %d bytes, %v", r.retryAfter, len(r.body), err)
	}
	r, err = providerRequest(t.Context(), http.MethodGet, srv.URL+"/date", nil, nil)
	if !errors.Is(err, ErrUnavailable) || r.retryAfter <= 0 || r.retryAfter > time.Minute {
		t.Fatalf("retry date: %s, %v", r.retryAfter, err)
	}
}

func TestProviderReadRetries(t *testing.T) {
	for _, tc := range []struct {
		method string
		status int
		after  string
		calls  int32
	}{
		{"GET", 429, "1", 3}, {"GET", 503, "", 3}, {"GET", 0, "", 3}, {"GET", 502, "", 3},
		{"GET", 503, "11", 1}, {"GET", 429, "99999999999", 1}, {"GET", 403, "", 1}, {"GET", 307, "", 1},
		{"POST", 503, "", 1}, {"PUT", 429, "", 1}, {"PATCH", 0, "", 1}, {"DELETE", 503, "", 1},
	} {
		t.Run(fmt.Sprintf("%s-%d-%s", tc.method, tc.status, tc.after), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 3 && tc.status != 502 {
					return
				}
				if tc.status == 0 {
					panic(http.ErrAbortHandler)
				}
				w.Header().Set("Retry-After", tc.after)
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			start := time.Now()
			_, err := providerRequest(t.Context(), tc.method, srv.URL, nil, nil)
			if calls.Load() != tc.calls || (err == nil) != (tc.calls == 3 && tc.status != 502) || tc.after == "1" && time.Since(start) < 2*time.Second {
				t.Fatalf("%d calls in %v: %v", calls.Load(), time.Since(start), err)
			}
		})
	}
}
