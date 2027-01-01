package project

import (
	"testing"
	"time"
)

// The status follows the clock and the offer as they are now, and the record only where neither decides.
func TestFunctionDomainState(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	claimed := func(reason string, good, until, cert *time.Time) functionDomain {
		return functionDomain{Claim: "api.example.org", ReasonCode: reason, LastGoodAt: good, PublishedUntil: until, CertificateNotAfter: cert}
	}
	good, until, cert := at(-time.Minute), at(10*time.Minute), at(time.Hour)
	removing := claimed("", good, until, cert)
	removing.DeletingAt = at(-time.Second)
	for name, c := range map[string]struct {
		d              functionDomain
		ineligible     bool
		status, reason string
	}{
		"not looked at yet":           {functionDomain{}, false, "PENDING_DNS", ""},
		"draft without its record":    {functionDomain{ReasonCode: "DNS_MISSING"}, false, "PENDING_DNS", "DNS_MISSING"},
		"draft without an answer":     {functionDomain{ReasonCode: "DNS_UNAVAILABLE"}, false, "PENDING_DNS", "DNS_UNAVAILABLE"},
		"name in use":                 {functionDomain{ReasonCode: "IN_USE"}, false, "BLOCKED", "IN_USE"},
		"edge full":                   {functionDomain{ReasonCode: "EDGE_FULL"}, false, "BLOCKED", "EDGE_FULL"},
		"draft not eligible":          {functionDomain{ReasonCode: "DNS_MISSING"}, true, "BLOCKED", "NOT_ELIGIBLE"},
		"claimed a moment ago":        {claimed("", good, nil, nil), false, "ISSUING", "CERT_PENDING"},
		"waits for DNS-01":            {claimed("CERT_DNS", good, nil, nil), false, "ISSUING", "CERT_DNS"},
		"authority tries again":       {claimed("CA_RETRY", good, nil, nil), false, "ISSUING", "CA_RETRY"},
		"first delivery failed":       {claimed("DELIVERY", good, nil, nil), false, "ISSUING", "DELIVERY"},
		"certificate quota":           {claimed("CERT_QUOTA", good, nil, nil), false, "BLOCKED", "CERT_QUOTA"},
		"certificate refused":         {claimed("CERT_UNAVAILABLE", good, nil, cert), false, "BLOCKED", "CERT_UNAVAILABLE"},
		"served":                      {claimed("", good, until, cert), false, "ACTIVE", ""},
		"served, no DNS answer":       {claimed("DNS_UNAVAILABLE", good, until, cert), false, "ACTIVE", "DNS_UNAVAILABLE"},
		"served, renewal tries again": {claimed("CA_RETRY", good, until, cert), false, "ACTIVE", "CA_RETRY"},
		"served from the last write":  {claimed("DELIVERY", good, until, cert), false, "ACTIVE", ""},
		"suspended since":             {claimed("", good, until, cert), true, "BLOCKED", "NOT_ELIGIBLE"},
		"proof lost":                  {claimed("DNS_LOST", nil, until, cert), false, "BLOCKED", "DNS_LOST"},
		"proof ran out":               {claimed("", at(-functionDomainProofTTL), until, cert), false, "PENDING_DNS", "DNS_UNAVAILABLE"},
		"publication ran out":         {claimed("", good, at(0), cert), false, "BLOCKED", "DELIVERY"},
		"delivery failed too long":    {claimed("DELIVERY", good, at(0), cert), false, "BLOCKED", "DELIVERY"},
		"certificate ran out":         {claimed("", good, until, at(0)), false, "BLOCKED", "DELIVERY"},
		"removal wins":                {removing, true, "REMOVING", ""},
	} {
		if status, reason := c.d.state(!c.ineligible, now); status != c.status || reason != c.reason {
			t.Errorf("%s: %s %q, want %s %q", name, status, reason, c.status, c.reason)
		}
	}
}
