package user

import (
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestNormalEmail(t *testing.T) {
	for in, want := range map[string]string{
		" Kate@Example.COM ":         "kate@example.com",
		"k.a.t.e+x@example.com":      "k.a.t.e+x@example.com",  // no dot or plus rewriting
		"\u00c9mile@example.com":     "\u00c9mile@example.com", // non-ASCII kept byte for byte
		"\u212aate@example.com":      "\u212aate@example.com",  // the Kelvin sign is not a "k"
		"k\u0430te@example.com":      "k\u0430te@example.com",  // Cyrillic a
		"\u0130@example.com":         "\u0130@example.com",
		"\tkate@example.com\u00a0\n": "kate@example.com\u00a0", // ASCII white space only: a no-break space stays
		"\u3000kate@example.com":     "\u3000kate@example.com",
		"MIXED.case@SUB.Example.Io":  "mixed.case@sub.example.io",
	} {
		if got := NormalEmail(in); got != want {
			t.Errorf("NormalEmail(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsAddress(t *testing.T) {
	for in, want := range map[string]bool{
		"first.last+tag@example.com":   true,
		"Upper.Case@Example.COM":       true,
		"someone@example.photography":  true,
		"someone@bücher.example":       true,
		"jane@corp":                    true, // an internal mail domain has no dot
		"":                             false,
		"not-an-address":               false,
		"a@":                           false,
		"@b.c":                         false,
		"a b@example.com":              false,
		"a b@c.d":                      false,
		"Name <a@example.com>":         false,
		"Name <a@b.c>":                 false,
		"<a@b.c>":                      false,
		"a@b.c, d@e.f":                 false,
		"a@example.com, d@example.com": false,
		"a@exa\nmple.com":              false,
		" a@b.c":                       false,
		"a@b.c\n":                      false,
		"a\u00a0@b.c":                  false, // a no-break space parses as part of the local part
	} {
		if got := IsAddress(in); got != want {
			t.Errorf("IsAddress(%q) = %v, want %v", in, got, want)
		}
	}
}

// The limit is in bytes: an address of 255 bytes is one, of 256 is not, also when a character takes two bytes.
func TestIsAddressLength(t *testing.T) {
	domain := "@example.com"
	for in, want := range map[string]bool{
		strings.Repeat("a", 255-len(domain)) + domain:            true,
		strings.Repeat("a", 256-len(domain)) + domain:            false,
		"\u00e9" + strings.Repeat("a", 253-len(domain)) + domain: true,  // 254 characters, 255 bytes
		"\u00e9" + strings.Repeat("a", 254-len(domain)) + domain: false, // 255 characters, 256 bytes
	} {
		if got := IsAddress(in); got != want {
			t.Errorf("IsAddress(<%d bytes>) = %v, want %v", len(in), got, want)
		}
	}
}

// An account matches an invitation only through its proven address; the token alone never does.
func TestMayTakeInvitation(t *testing.T) {
	now := time.Now()
	proven := func(email string) *User { return &User{Email: email, EmailConfirmedAt: &now} }
	for _, tc := range []struct {
		name    string
		u       *User
		invited string
		ok      bool
	}{
		{"proven, same address", proven("kate@example.com"), "kate@example.com", true},
		{"proven, ASCII case differs", proven("Kate@Example.com"), "kate@example.com", true},
		{"claimed only", &User{Email: "kate@example.com"}, "kate@example.com", false},
		{"no address", &User{EmailConfirmedAt: &now}, "kate@example.com", false},
		{"other address", proven("bob@example.com"), "kate@example.com", false},
		{"Kelvin sign look-alike", proven("\u212aate@example.com"), "kate@example.com", false},
		{"Cyrillic look-alike", proven("k\u0430te@example.com"), "kate@example.com", false},
		{"non-ASCII case differs", proven("\u00c9mile@example.com"), "\u00e9mile@example.com", false},
		{"plus address", proven("kate+x@example.com"), "kate@example.com", false},
		{"dots", proven("k.ate@example.com"), "kate@example.com", false},
	} {
		err := tc.u.MayTakeInvitation(tc.invited, "org")
		if (err == nil) != tc.ok {
			t.Errorf("%s: MayTakeInvitation = %v, want ok=%v", tc.name, err, tc.ok)
		}
		if err != nil && strings.Contains(err.Error(), tc.invited) {
			t.Errorf("%s: the refusal shows the invited address: %v", tc.name, err)
		}
	}
	if (&User{}).ProvenEmail() != "" || (&User{Email: "a@b.c"}).ProvenEmail() != "" || proven("A@b.c").ProvenEmail() != "a@b.c" {
		t.Error("ProvenEmail")
	}
}

// An unproven account hears that it needs another address before it confirms its own, also when both have the same mask.
func TestMayTakeInvitationBeforeTheAddressIsProven(t *testing.T) {
	for _, tc := range []struct {
		email string
		other bool
	}{
		{"Kate@Example.com", false},
		{"kate+work@example.com", true},
		{"kim@example.com", true},
		{"bob@example.com", true},
		{"kate@example.org", true},
		{"", true},
	} {
		err, _ := (&User{Email: tc.email}).MayTakeInvitation("kate@example.com", "org").(*httpx.HTTPError)
		if err == nil || err.Status != 403 || strings.Contains(err.Msg, "kate@") ||
			(err.Details != nil) != tc.other || strings.Contains(err.Msg, "k***@example.com") != tc.other {
			t.Errorf("%q: %+v, want another address needed: %t", tc.email, err, tc.other)
		}
	}
}

func TestGuestInvitationEmail(t *testing.T) {
	now := time.Now()
	guest := &httpx.Guest{OrganizationID: "org", Email: "kate@example.org"}
	for _, tc := range []struct {
		name     string
		u        User
		verified bool
		email    string
	}{
		{"confirmed", User{Email: "Kate@Example.org", EmailConfirmedAt: &now}, true, guest.Email},
		{"unconfirmed", User{Email: guest.Email}, false, ""},
		{"guest", User{Email: "changed@example.org", Guest: guest}, false, guest.Email},
		{"guest with stale confirmation", User{Email: "changed@example.org", Guest: guest, EmailConfirmedAt: &now}, false, guest.Email},
	} {
		if tc.u.EmailVerified() != tc.verified || tc.u.InvitationEmail() != tc.email {
			t.Errorf("%s: verified %t, invitation email %q", tc.name, tc.u.EmailVerified(), tc.u.InvitationEmail())
		}
	}
	u := User{Guest: guest, Email: "changed@example.org", EmailConfirmedAt: &now}
	if u.ProvenEmail() != "" {
		t.Fatal("guest has a generally proven address")
	}
	for _, tc := range []struct{ org, invited, refusal string }{
		{"org", " Kate@EXAMPLE.org ", ""},
		{"org", u.Email, "c***@example.org"},
		{"org", "\u212aate@example.org", "\u212a***@example.org"},
		{"other", guest.Email, "invite another address"},
		{"", guest.Email, "invite another address"},
	} {
		err := u.MayTakeInvitation(tc.invited, tc.org)
		if tc.refusal == "" {
			if err != nil {
				t.Error(err)
			}
		} else if he, ok := err.(*httpx.HTTPError); !ok || he.Status != 403 || !strings.Contains(he.Error(), tc.refusal) || strings.Contains(he.Error(), tc.invited) {
			t.Errorf("%s, %q: want 403 with %q, got %v", tc.org, tc.invited, tc.refusal, err)
		}
	}
}

func TestGuestBindingIsOnlySetAtCreation(t *testing.T) {
	now := time.Now()
	guest := httpx.Guest{OrganizationID: "org", TenantID: "tenant", ObjectID: "object", HomeTenantID: "home", Email: "kate@example.org"}
	for _, c := range []Claims{
		{Email: guest.Email, EmailVerified: true},
		{Email: "changed@other.example", EmailVerified: true, IdP: "org-acme"},
		{Email: "kate@acme.example", EmailVerified: true, IdP: "org-acme"},
		{Email: guest.Email, EmailVerified: true, IdP: "org-other", Guest: &httpx.Guest{OrganizationID: "other"}},
	} {
		original := guest
		u := User{SSOAlias: "org-acme", Guest: &original, Email: guest.Email, EmailConfirmedAt: &now}
		set, unset := u.apply(c, now)
		if u.Guest == nil || *u.Guest != guest || u.SSOAlias != "org-acme" || u.Email != c.Email || u.EmailConfirmedAt != nil ||
			set["guest"] != nil || len(unset) != 1 || unset[0] != "emailConfirmedAt" {
			t.Errorf("through %q: binding or confirmation changed incorrectly: %+v, set %v, unset %v", c.IdP, u, set, unset)
		}
	}
	// A guest claim must neither mark an existing account nor confirm its address.
	u := User{Email: guest.Email}
	set, _ := u.apply(Claims{IdP: "org-acme", Guest: &guest, Email: guest.Email, EmailVerified: true}, now)
	if u.Guest != nil || set["guest"] != nil || u.EmailConfirmedAt != nil {
		t.Errorf("existing user: %+v, set %v", u, set)
	}
}

func TestMaskEmail(t *testing.T) {
	for in, want := range map[string]string{
		"kate@example.com":       "k***@example.com",
		"k@example.com":          "k***@example.com",
		"\u00e9mile@example.com": "\u00e9***@example.com",
		"no-at":                  "***",
		"@example.com":           "***",
	} {
		if got := MaskEmail(in); got != want {
			t.Errorf("MaskEmail(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSignInMethod(t *testing.T) {
	for _, tc := range []struct {
		rc   *httpx.RequestContext
		want string
	}{
		{nil, ""},
		{&httpx.RequestContext{Sub: "s"}, "local"},
		{&httpx.RequestContext{Sub: "s", IdP: "google"}, "google"},
		{&httpx.RequestContext{Sub: "s", IdP: "org-abc"}, "org-abc"},
		{&httpx.RequestContext{Sub: "s", PAT: true}, "token"},
	} {
		if got := SignInMethod(tc.rc); got != tc.want {
			t.Errorf("SignInMethod(%+v) = %q, want %q", tc.rc, got, tc.want)
		}
	}
}
