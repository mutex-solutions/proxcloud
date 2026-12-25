package acme

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	proto "github.com/mholt/acmez/v3/acme"
)

// askRevoked opens the receipts of c1, as who keeps the certificate does.
func (s *site) askRevoked(owner string, generation int64, wait time.Duration) (open []Order) {
	s.t.Helper()
	if err := s.Locked(context.Background(), "c1", func(tc context.Context) (err error) {
		open, err = s.AskRevocation(tc, "c1", owner, generation, wait)
		return err
	}); err != nil {
		s.t.Fatal(err)
	}
	return open
}

// A revocation from its receipt to the authority's yes. Every certificate of before is asked for, a try that fails leaves the
// receipt open and says why in a fixed sentence, an answer that was lost costs nothing, and a receipt ends once.
func TestRevocation(t *testing.T) {
	ctx := t.Context()
	s := newSite(t, 0)
	log := logged(t)
	for range 2 {
		s.ask("p1", "c1", false, "example.org")
		s.drain()
	}
	if open := s.askRevoked("p2", 2, time.Hour); len(open) != 0 {
		t.Errorf("of another owner: %+v", open)
	}
	if open := s.askRevoked("p1", 1, time.Hour); len(open) != 1 || open[0].BaseGeneration != 0 {
		t.Fatalf("up to the first: %+v", open)
	}
	first := s.askRevoked("p1", 2, 24*time.Hour)
	if len(first) != 2 {
		t.Fatalf("both: %+v", first)
	}
	for i, o := range s.askRevoked("p1", 2, 48*time.Hour) {
		if !o.Revocation.At.Equal(first[i].Revocation.At) || !o.Revocation.AskedAt.Equal(first[i].Revocation.AskedAt) {
			t.Errorf("asked again: %+v, was %+v", o.Revocation, first[i].Revocation)
		}
	}
	o := s.askRevoked("p1", 2, 0)[1]
	if o.Revocation.At.After(time.Now().Add(time.Minute)) {
		t.Errorf("asked again without a wait: %+v", o.Revocation)
	}

	var reasons []int
	status := http.StatusBadGateway
	s.hook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/revoke-cert" {
			return false
		}
		if status != 0 {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"type":"urn:ietf:params:acme:error:unauthorized","detail":"words of the authority"}`)
			return true
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var jws struct{ Payload string }
		var ask struct{ Reason int }
		_ = json.Unmarshal(body, &jws)
		raw, _ := base64.RawURLEncoding.DecodeString(jws.Payload)
		_ = json.Unmarshal(raw, &ask)
		reasons = append(reasons, ask.Reason)
		return false
	}, nil)
	ended := 0
	try := func(fail error) error {
		t.Helper()
		return s.Revoke(ctx, &o, func(_ context.Context, row *Order) error { ended++; o = *row; return fail })
	}
	receipt := func() Revocation { t.Helper(); return *s.rows("c1")[1].Revocation }
	for n, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		if err := try(nil); err != nil {
			t.Fatal(err)
		}
		r := receipt()
		if r.Tries != n+1 || r.EndedAt != nil || r.NextTryAt == nil || time.Until(*r.NextTryAt).Round(10*time.Second) != wait || r.Message != "The certificate authority refused the revocation" {
			t.Fatalf("try %d: %+v", n+1, r)
		}
	}
	if ended != 0 || strings.Contains(log(), "words of the authority") {
		t.Errorf("%d ends, and the log: %s", ended, log())
	}
	stopped, stop := context.WithCancel(ctx)
	stop()
	if err := s.Revoke(stopped, &o, nil); err == nil || receipt().Tries != 3 {
		t.Errorf("a stop of the portal counts as a try: %v %+v", err, receipt())
	}

	// The authority does it, and the portal cannot write that down: the next try gets "already revoked", which is a yes.
	status = 0
	if err := try(errors.New("no database")); err == nil || receipt().EndedAt != nil {
		t.Fatalf("a receipt that ended and did not: %v %+v", err, receipt())
	}
	if err := try(nil); err != nil {
		t.Fatal(err)
	}
	if r := receipt(); r.Result != Revoked || r.EndedAt == nil || r.NextTryAt != nil || r.Message != "" || ended != 2 {
		t.Errorf("done: %+v, %d ends", r, ended)
	}
	if len(reasons) < 2 || slices.ContainsFunc(reasons, func(r int) bool { return r != proto.ReasonKeyCompromise }) { // Pebble has some requests repeated
		t.Errorf("reasons %v", reasons)
	}
	if w, err := s.RenewalWindow(ctx, "c1", "p1", testAuthority, 2); err != nil || w.End.After(time.Now().Add(2*time.Second)) {
		t.Errorf("the authority does not want it replaced at once: %+v %v", w, err)
	}
	if err := try(nil); err != nil || ended != 2 {
		t.Errorf("ended once more: %v, %d", err, ended)
	}
	if open := s.askRevoked("p1", 2, 0); len(open) != 1 || open[0].BaseGeneration != 0 {
		t.Errorf("one that is revoked is asked for again: %+v", open)
	}
	if open, err := s.Revocations(ctx, "p1", false); err != nil || len(open) != 1 {
		t.Errorf("open: %+v %v", open, err)
	}
	if all, err := s.Revocations(ctx, "", true); err != nil || len(all) != 2 {
		t.Errorf("all: %+v %v", all, err)
	}

	// The other one ends before the authority was asked. Nobody is asked then.
	s.exec(`UPDATE "certificateOrder" SET doc=jsonb_set(doc, '{notAfter}', to_jsonb(clock_timestamp()-interval '1 second')) WHERE (doc->>'baseGeneration')::int=0`)
	o = s.rows("c1")[0]
	reasons = nil
	if err := try(nil); err != nil || s.rows("c1")[0].Revocation.Result != Expired || ended != 3 || reasons != nil {
		t.Errorf("one that ended: %v %+v", err, s.rows("c1")[0].Revocation)
	}
	if open := s.askRevoked("p1", 1, 0); len(open) != 0 {
		t.Errorf("one that ended is asked for: %+v", open)
	}
}

// The receipt stays on the row whatever the engine does with it, and an authority that is offered no more is a reason to wait.
func TestRevocationStaysOnTheRow(t *testing.T) {
	s := newSite(t, 0)
	s.dns.set(func() { s.dns.stuck = errors.New("no") }) // a TXT value is left, so the job of the order goes on
	s.ask("p1", "c1", false, "example.org")
	s.drain()
	s.askRevoked("p1", 1, time.Hour)
	s.dns.set(func() { s.dns.stuck = nil })
	s.pass(time.Hour)
	s.drain()
	o := s.last("c1")
	if len(o.TXT) != 0 || o.Revocation == nil {
		t.Fatalf("after the row was written again: %+v", o)
	}
	s.Authorities = nil
	if err := s.Revoke(t.Context(), &o, nil); err != nil || s.last("c1").Revocation.Message == "" || s.last("c1").Revocation.EndedAt != nil {
		t.Errorf("without its authority: %v %+v", err, s.last("c1").Revocation)
	}
}
