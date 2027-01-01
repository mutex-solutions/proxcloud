package project

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// Renewal is due one third of the lifetime before the end, however long that is, and earlier in the authority's window. A window
// that opens later than that is not waited for. No answer of the authority makes a loop of it.
func TestCertificateDue(t *testing.T) {
	const day = 24 * time.Hour
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	never := func() (int, error) { t.Error("counted without need"); return 0, nil }
	for _, c := range []struct {
		what     string
		lifetime time.Duration
		window   *certWindow
		renewed  func() (int, error)
		at       time.Duration // after the start
		want     bool

		revoke, generation int
	}{
		{what: "90 days, early", lifetime: 90 * day, at: 60*day - time.Minute},
		{what: "90 days", lifetime: 90 * day, at: 60 * day, want: true},
		{what: "64 days, early", lifetime: 63 * day, at: 42*day - time.Minute},
		{what: "64 days", lifetime: 63 * day, at: 42 * day, want: true},
		{what: "45 days, early", lifetime: 45 * day, at: 30*day - time.Minute},
		{what: "45 days", lifetime: 45 * day, at: 30 * day, want: true},
		{what: "3 hours", lifetime: 3 * time.Hour, at: 2 * time.Hour, want: true},
		{what: "the moment in the window", lifetime: 90 * day, window: &certWindow{Start: start.Add(40 * day), End: start.Add(44 * day), Pick: start.Add(41 * day)}, at: 41 * day, want: true},
		{what: "before that moment", lifetime: 90 * day, window: &certWindow{Start: start.Add(40 * day), End: start.Add(44 * day), Pick: start.Add(41 * day)}, at: 40*day + time.Hour},
		{what: "a window that comes too late", lifetime: 90 * day, window: &certWindow{Start: start.Add(80 * day), End: start.Add(85 * day), Pick: start.Add(82 * day)}, at: 60 * day, want: true},
		{what: "an authority that did not answer", lifetime: 90 * day, window: &certWindow{AskAgain: start}, at: 60*day - time.Minute},
		{what: "an open window, just renewed", lifetime: 90 * day, window: &certWindow{Start: start, End: start.Add(90 * day), Pick: start}, at: 14 * day},
		{what: "an open window, a sixth later", lifetime: 90 * day, window: &certWindow{Start: start, End: start.Add(90 * day), Pick: start}, at: 15 * day, want: true},
		{what: "revoked, just renewed", lifetime: 90 * day, window: &certWindow{Start: start, End: start.Add(time.Second), Pick: start}, renewed: func() (int, error) { return 1, nil }, at: time.Hour, want: true},
		{what: "somebody asked to have it revoked", lifetime: 90 * day, revoke: 1, want: true},
		{what: "somebody asked to have the one before revoked", lifetime: 90 * day, revoke: 1, generation: 2, at: time.Hour},
		{what: "revoked, renewed twice today", lifetime: 90 * day, window: &certWindow{Start: start, End: start.Add(time.Second), Pick: start}, renewed: func() (int, error) { return 2, nil }, at: time.Hour},
	} {
		if c.renewed == nil {
			c.renewed = never
		}
		cert := &lbCertificate{LBCertificate: pve.LBCertificate{NotBefore: start, NotAfter: start.Add(c.lifetime)}, UpdatedAt: &start, Window: c.window, RevokeUpTo: c.revoke, Generation: c.generation}
		if got, err := certDue(cert, start.Add(c.at), c.renewed); got != c.want || err != nil {
			t.Errorf("%s: %v %v", c.what, got, err)
		}
	}
}

// The alarms of a certificate: near its end the smallest number of days alone, none before a renewal is even due, a renewal that
// has not come through for three days, and a place that is behind.
func TestCertificateAlarmsOf(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { at := now.Add(-d); return &at }
	for _, c := range []struct {
		what           string
		managed        bool
		madeFor        string
		lifetime, left time.Duration
		order          *acme.Order
		places         []lbCertPlace
		want           string
	}{
		{what: "an upload with 31 days", lifetime: 90 * day, left: 31 * day},
		{what: "an upload with 30 days", lifetime: 90 * day, left: 30 * day, want: "ends/30"},
		{what: "an upload with 14 days", lifetime: 90 * day, left: 14 * day, want: "ends/14"},
		{what: "an upload with 2 days", lifetime: 90 * day, left: 2 * day, want: "ends/7"},
		{what: "an upload that ends in a minute", lifetime: 90 * day, left: time.Minute, want: "ends/1"},
		{what: "an upload that ended", lifetime: 90 * day, left: -time.Minute},
		{what: "an upload for 90 days less a second, with 29", lifetime: 90*day - time.Second, left: 29 * day, want: "ends/30"},
		{what: "an upload for 64 days, with 31", lifetime: 64 * day, left: 31 * day},
		{what: "an upload for 64 days, with 30", lifetime: 64 * day, left: 30 * day, want: "ends/30"},
		{what: "an upload for 45 days, with 31", lifetime: 45 * day, left: 31 * day},
		{what: "an upload for 45 days, with 29", lifetime: 45 * day, left: 29 * day, want: "ends/30"},
		{what: "one of the portal's that ended", managed: true, lifetime: 90 * day, left: -day, want: "ends/1"},
		{what: "one of the portal's with 14 days", managed: true, lifetime: 90 * day, left: 14 * day},
		{what: "one of the portal's with 7 days", managed: true, lifetime: 90 * day, left: 7 * day, want: "ends/7"},
		{what: "a test certificate of 3 hours", managed: true, lifetime: 3 * time.Hour, left: time.Hour},
		{what: "failing for two days", managed: true, lifetime: 90 * day, left: 28 * day, order: &acme.Order{Since: ago(2 * day), Message: "no"}},
		{what: "failing for three days", managed: true, lifetime: 90 * day, left: 27 * day, order: &acme.Order{Since: ago(3 * day), Message: "no"}, want: "renewal"},
		{what: "both", managed: true, lifetime: 90 * day, left: 3 * day, order: &acme.Order{Since: ago(20 * day)}, want: "ends/3 renewal"},
		{what: "places", lifetime: 90 * day, left: 80 * day, places: []lbCertPlace{{Kind: "a", Ref: "1", State: lbPlaceCurrent}, {Kind: "a", Ref: "2", State: lbPlacePartial}, {Kind: "a", Ref: "3", State: lbPlaceWaiting}}, want: "place/a/2"},
		{what: "function domain", madeFor: functionDomainCertOwner + "binding", managed: true, lifetime: 90 * day, left: 3 * day,
			order: &acme.Order{Since: ago(20 * day)}, places: []lbCertPlace{{Kind: functionDomainCertKind, Ref: "binding", State: lbPlaceBehind}}, want: "ends/3 renewal"},
	} {
		cert := &lbCertificate{ID: "c", Name: "web", Generation: 4, MadeFor: c.madeFor, LBCertificate: pve.LBCertificate{NotBefore: now.Add(c.left - c.lifetime), NotAfter: now.Add(c.left)}}
		if c.managed {
			cert.ACME = &lbCertACME{}
		}
		var got []string
		for _, a := range certAlarmsOf(cert, c.order, c.places, now) {
			got = append(got, strings.TrimPrefix(a.ID, "c/4/"))
			if strings.Contains(a.Message, "ertificate web") == (c.madeFor != "") {
				t.Errorf("%s: the certificate is named wrongly: %s", c.what, a.Message)
			}
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: %v, want %q", c.what, got, c.want)
		}
	}
	past := &lbCertificate{ID: "c", Name: "web", Generation: 1, ACME: &lbCertACME{}, LBCertificate: pve.LBCertificate{NotBefore: now.Add(-91 * day), NotAfter: now.Add(-day)}}
	if a := certAlarmsOf(past, nil, nil, now); len(a) != 1 || !strings.Contains(a[0].Message, "ended on 28 February 2027") {
		t.Errorf("one that has ended: %+v", a)
	}
	if a := certAlarmsOf(&lbCertificate{Status: lbCertIssuing}, &acme.Order{Since: ago(9 * day)}, nil, now); len(a) != 0 {
		t.Errorf("a certificate without content: %+v", a)
	}
}

// What the portal says of an order: a wait is no failure, and a failure is one of the renewal only where something is in use.
func TestCertificateStatus(t *testing.T) {
	h := &Handler{certOrders: &acme.Engine{Authorities: []acme.Authority{{ID: "le"}}}}
	ask := &lbCertACME{Names: []string{"example.org"}, Authority: "le"}
	first, renewed := &lbCertificate{ACME: ask}, &lbCertificate{ACME: ask, Issued: ask}
	for what, c := range map[string]struct {
		cert *lbCertificate
		o    *acme.Order
		want string
	}{
		"in use":                  {renewed, nil, lbCertActive},
		"not ordered yet":         {first, nil, lbCertIssuing},
		"on its way":              {first, &acme.Order{}, lbCertIssuing},
		"other names":             {&lbCertificate{ACME: &lbCertACME{Names: []string{"a.example.org"}, Authority: "le"}, Issued: ask}, nil, lbCertIssuing},
		"no door":                 {renewed, &acme.Order{Reason: acme.ReasonDoor, Message: "m"}, lbCertWaiting},
		"a limit":                 {first, &acme.Order{Reason: "domain_limit", Message: "m"}, lbCertWaiting},
		"the authority's limit":   {first, &acme.Order{Reason: "authority_limit", Message: "m"}, lbCertWaiting},
		"a renewal that failed":   {renewed, &acme.Order{Reason: acme.ReasonWrite, Message: "m"}, certRenewFailed},
		"a first one that failed": {first, &acme.Order{Reason: "not_proved", Message: "m"}, certActionNeeded},
		"an authority taken away": {&lbCertificate{ACME: &lbCertACME{Authority: "old"}}, nil, certActionNeeded},
	} {
		if got, why := h.certStatus(c.cert, c.o); got != c.want || (why == "") != (c.want == lbCertActive || c.want == lbCertIssuing) {
			t.Errorf("%s: %s %q, want %s", what, got, why, c.want)
		}
	}
}

func TestCertificateNamesOf(t *testing.T) {
	c := &lbCertificate{LBCertificate: pve.LBCertificate{DNSNames: []string{"*.example.org", "www.example.org", "example.org", "192.0.2.1", "a.b.example.org"}}}
	if got := certNamesOf(c); !slices.Equal(got, []string{"*.example.org", "example.org", "a.b.example.org"}) {
		t.Errorf("%v", got)
	}
}

// What is held, and why: only what the portal got, until it was looked at, and for ever once it ended.
func TestCertificateNotNow(t *testing.T) {
	now := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	before, after := now.Add(-time.Hour), now.Add(-time.Minute)
	w := certWatch{HeldSince: now.Add(-10 * time.Minute)}
	ask, valid := &lbCertACME{}, pve.LBCertificate{NotAfter: now.Add(time.Hour)}
	for what, c := range map[string]struct {
		cert lbCertificate
		held bool
	}{
		"an upload":           {lbCertificate{LBCertificate: valid}, false},
		"an upload, ended":    {lbCertificate{LBCertificate: pve.LBCertificate{NotAfter: before}}, false},
		"not looked at":       {lbCertificate{LBCertificate: valid, Issued: ask, CheckedAt: &before}, true},
		"never looked at":     {lbCertificate{LBCertificate: valid, Issued: ask}, true},
		"looked at":           {lbCertificate{LBCertificate: valid, Issued: ask, CheckedAt: &after}, false},
		"looked at and ended": {lbCertificate{LBCertificate: pve.LBCertificate{NotAfter: after}, Issued: ask, CheckedAt: &after}, true},

		"revoked":                              {lbCertificate{LBCertificate: valid, Issued: ask, CheckedAt: &after, Generation: 2, Revoked: 2}, true},
		"the one before was revoked":           {lbCertificate{LBCertificate: valid, Issued: ask, CheckedAt: &after, Generation: 2, Revoked: 1}, false},
		"an upload after one that was revoked": {lbCertificate{LBCertificate: valid, Generation: 2, Revoked: 1}, false},
	} {
		if why := w.refuses(&c.cert, now); (why != "") != c.held {
			t.Errorf("%s: %q", what, why)
		}
	}
	var later certNotNow
	if !errors.As(error(certNotNow("x")), &later) {
		t.Error("the reason is lost on its way")
	}
}
