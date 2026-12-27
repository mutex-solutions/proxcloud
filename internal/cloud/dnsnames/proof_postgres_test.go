package dnsnames

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames/cftest"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The value of a proof is written with the token for the longest domain, once and beside what stands there. A token that is
// refused is marked and not used again until it is mended, another one takes over, and a value goes with whichever token still
// reaches it.
func TestProofWithATokenOfTheProject(t *testing.T) {
	ctx := t.Context()
	db := pgFixture(t)
	const wide, narrow = "wide0123456789wide0123456789wide01234567", "narrow3456789narrow3456789narrow12345678"
	zones := map[string][]string{wide: {"example.org", "example.com"}, narrow: {"sub.example.org", "example.org"}}
	refused := map[string]bool{}
	var throttled string
	var lostDelete bool
	var reads, deletes int
	records := map[string]map[string][2]string{} // by zone, then id
	next, posts := 0, []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		answer := func(v any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v, "result_info": map[string]any{"total_pages": 1}})
		}
		if refused[token] {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":9109,"message":"provider words"}]}`)
			return
		}
		part := strings.Split(r.URL.Path, "/")
		switch {
		case r.URL.Path == "/zones":
			var out []map[string]string
			for _, z := range zones[token] {
				out = append(out, map[string]string{"id": "id-" + z, "name": z, "status": "active"})
			}
			answer(out)
		case r.Method == http.MethodPost:
			var rec struct{ Name, Content string }
			_ = json.NewDecoder(r.Body).Decode(&rec)
			if records[part[2]] == nil {
				records[part[2]] = map[string][2]string{}
			}
			next++
			records[part[2]][fmt.Sprint(next)] = [2]string{rec.Name, rec.Content}
			posts = append(posts, token[:4]+" "+part[2])
			answer(map[string]string{"id": fmt.Sprint(next)})
		case r.Method == http.MethodDelete:
			deletes++
			if lostDelete {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			delete(records[part[2]], part[4])
			answer(nil)
		default:
			if token == throttled {
				reads++
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			out := []map[string]string{}
			for id, rec := range records[part[2]] {
				if rec[0] == r.URL.Query().Get("name") {
					out = append(out, map[string]string{"id": id, "type": "TXT", "name": rec[0], "content": rec[1]})
				}
			}
			answer(out)
		}
	}))
	defer srv.Close()
	keys, err := textcrypt.NewBlobKeys("v1", map[string]string{"v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	s := NewCredentials(db.C("dnsCredential"), keys)
	s.Endpoint = srv.URL
	if err := s.Store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	yes := func(context.Context) error { return nil }
	add := func(owner, name, token string) *Credential {
		c, err := s.Create(ctx, owner, "sub", name, "cloudflare", token, yes)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a, b := add("p1", "wide", wide), add("p1", "narrow", narrow)
	add("p2", "theirs", narrow)
	uses := func(what, name, without, want string) {
		t.Helper()
		c, _, err := s.For(ctx, "p1", name, Door{}, without)
		got := ""
		if c != nil {
			got = c.Name
		}
		if err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", what, got, err, want)
		}
	}
	const deep, top = "_acme-challenge.x.sub.example.org", "_acme-challenge.example.org"
	uses("the longest domain", deep, "", "narrow")
	uses("without that token", deep, b.ID, "wide")
	uses("a name nobody sees", "_acme-challenge.example.net", "", "")
	uses("a name that only ends alike", "_acme-challenge.notexample.com", "", "")
	if _, res, err := s.Check(ctx, "p1", b.ID, "example.org"); err != nil || !res.OK {
		t.Fatalf("%+v %v", res, err)
	}
	uses("where writing was proved", top, "", "narrow")
	posts = nil

	for range 2 { // the call may come again
		if err := s.AddTXT(ctx, "p1", b.ID, top, "mine"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddTXT(ctx, "p1", b.ID, top, "second"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(posts, []string{"narr id-example.org", "narr id-example.org"}) {
		t.Errorf("written: %v", posts)
	}
	// A failed lookup is not a lost deletion. The next token can still
	// remove the value within this call, without retrying the first read.
	for _, mixed := range []bool{false, true} {
		writer := a.ID
		var other *Credential
		if mixed {
			original := Providers
			t.Cleanup(func() { Providers = original })
			p := original[0]
			p.ID = "other"
			Providers = append(slices.Clone(original), p)
			other, err = s.create(ctx, "p1", "sub", credentialInput{name: "other", provider: p.ID, fields: map[string]string{"token": narrow}}, yes)
			if err != nil {
				t.Fatal(err)
			}
			writer += "/" + HostedKey("id-example.org")
		}
		if err := s.AddTXT(ctx, "p1", writer, top, "backup"); err != nil {
			t.Fatal(err)
		}
		if mixed {
			lostDelete, deletes = true, 0
			if err := s.RemoveTXT(ctx, "p1", writer, top, "backup"); !errors.Is(err, ErrUnavailable) || deletes != 1 {
				t.Errorf("lost delete reply: %d deletes, %v", deletes, err)
			}
			lostDelete = false
		}
		throttled, reads, deletes = wide, 0, 0
		if err := s.RemoveTXT(ctx, "p1", writer, top, "backup"); err != nil || reads != 1 || deletes != 1 {
			t.Errorf("after a throttled lookup (mixed=%t): %d reads, %d deletes, %v", mixed, reads, deletes, err)
		}
		throttled = ""
		if mixed {
			if _, _, err := s.Delete(ctx, "p1", other.ID, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	refused[narrow] = true
	if err := s.AddTXT(ctx, "p1", b.ID, top, "third"); err == nil {
		t.Fatal("a refusal is no error")
	}
	uses("a token that was refused", deep, "", "wide")
	if c, err := s.Refused(ctx, "p1", deep); err != nil || c == nil || c.Name != "narrow" || strings.Contains(c.Problem, "provider words") {
		t.Errorf("the refused one: %+v %v", c, err)
	}
	// The value that token wrote goes with the other one, and the domain only it sees is no reason to fail.
	if err := s.RemoveTXT(ctx, "p1", b.ID, top, "mine"); err != nil {
		t.Errorf("removed with the other token: %v", err)
	}
	if err := s.RemoveTXT(ctx, "p1", b.ID, top, "mine"); err != nil {
		t.Errorf("removed once more: %v", err)
	}
	if left := records["id-example.org"]; len(left) != 1 {
		t.Errorf("left %v", left)
	}
	if err := s.RemoveTXT(ctx, "p1", b.ID, deep, "v"); err == nil {
		t.Error("nobody could look into the domain, and that is no error")
	}
	if err := s.RemoveTXT(ctx, "p1", b.ID, "_acme-challenge.example.net", "v"); err == nil {
		t.Error("no token sees the domain, and that is no error")
	}
	refused[narrow] = false
	if _, _, err := s.Check(ctx, "p1", b.ID, ""); err != nil {
		t.Fatal(err)
	}
	uses("mended", deep, "", "narrow")
	refused[wide] = true
	if _, _, err := s.Delete(ctx, "p1", b.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTXT(ctx, "p1", a.ID, top, "x"); err == nil {
		t.Error("written with a refused token")
	}
	if err := s.AddTXT(ctx, "p1", a.ID, top, "x"); err == nil || !strings.Contains(err.Error(), "no DNS token") {
		t.Errorf("without any: %v", err)
	}
}

// A write that Cloudflare refuses is kept with its token, for that zone alone, and never with a token that was entered since.
func TestARefusedWriteIsKept(t *testing.T) {
	ctx := t.Context()
	const old, fresh = "oldtoken89oldtoken89oldtoken89oldtoken89", "newtoken89newtoken89newtoken89newtoken89"
	cf := cftest.New(t)
	cf.Zones = append(cf.Zones, cftest.Zone{ID: "z2", Name: "example.net", Status: "active"})
	may := func(write bool) {
		cf.Set(func(f *cftest.Server) {
			for _, token := range []string{old, fresh} {
				f.Tokens[token] = cftest.Token{Zones: []string{"z1", "z2"}, ReadOnly: !write}
			}
		})
	}
	may(true)
	keys, err := textcrypt.NewBlobKeys("v1", map[string]string{"v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	s := NewCredentials(pgFixture(t).C("dnsCredential"), keys)
	s.Endpoint = cf.URL
	if err := s.Store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	yes := func(context.Context) error { return nil }
	c, err := s.Create(ctx, "p1", "u1", "main", "cloudflare", old, yes)
	if err != nil {
		t.Fatal(err)
	}
	place := func(id, zone string) Place {
		t.Helper()
		p, err := s.Zone(ctx, "p1", c.ID, id, zone)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	refused := func(p Place) {
		t.Helper()
		may(false)
		if _, err := p.Backend.Change(ctx, nil, []powerdns.Change{{Name: "www.example.org.", Type: "A", TTL: 60, Add: []string{"192.0.2.1"}}}); !errors.Is(err, ErrToken) {
			t.Fatalf("written: %v", err)
		}
		may(true)
	}
	was := place("z1", "example.org")
	if _, err := s.Update(ctx, "p1", c.ID, "", fresh, yes); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"example.org", "example.net"} {
		if _, res, err := s.Check(ctx, "p1", c.ID, name); err != nil || !res.OK {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
	}
	if refused(was); place("z1", "example.org").NoWrite != "" {
		t.Errorf("the token of before was refused, and the new one counts for it: %s", place("z1", "example.org").NoWrite)
	}
	refused(place("z1", "example.org"))
	if a, b := place("z1", "example.org").NoWrite, place("z2", "example.net").NoWrite; !strings.Contains(a, "DNS token main may not change its records") || b != "" {
		t.Errorf("after the refused write: %q, and in another zone: %q", a, b)
	}
}
