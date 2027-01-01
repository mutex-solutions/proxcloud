package function

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"
)

func domainPEM(t *testing.T, names ...string) (chain, key string) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: names}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}))
}

// What the proxy takes of a snapshot and what it refuses whole; no refusal quotes what was read.
func TestParseDomainSnapshot(t *testing.T) {
	now := time.Now()
	entry := func(host string) DomainEntry {
		return DomainEntry{Hostname: host, BindingID: "b1", FunctionID: "fn-00000000000000aa", ProjectID: "p1", Label: "app-0a0a0a",
			ProofUntil: now.Add(time.Minute), Chain: "SECRET", Key: "SECRET"}
	}
	for name, tc := range map[string]struct {
		change func(*DomainSnapshot)
		ok     bool
	}{
		"good":                 {func(*DomainSnapshot) {}, true},
		"no entries":           {func(s *DomainSnapshot) { s.Entries = nil }, true},
		"an elapsed proof":     {func(s *DomainSnapshot) { s.Entries[0].ProofUntil = now.Add(-time.Hour) }, true},
		"the clocks apart":     {func(s *DomainSnapshot) { s.ExpiresAt = now.Add(DomainSnapshotTTL + DomainSnapshotSkew) }, true},
		"ends too late":        {func(s *DomainSnapshot) { s.ExpiresAt = now.Add(DomainSnapshotTTL + 2*DomainSnapshotSkew) }, false},
		"expired":              {func(s *DomainSnapshot) { s.ExpiresAt = now }, false},
		"no end":               {func(s *DomainSnapshot) { s.ExpiresAt = time.Time{} }, false},
		"another version":      {func(s *DomainSnapshot) { s.Version = 2 }, false},
		"the same host twice":  {func(s *DomainSnapshot) { s.Entries = append(s.Entries, s.Entries[0]) }, false},
		"upper case":           {func(s *DomainSnapshot) { s.Entries[0].Hostname = "API.shop.test" }, false},
		"a trailing dot":       {func(s *DomainSnapshot) { s.Entries[0].Hostname = "api.shop.test." }, false},
		"a wildcard":           {func(s *DomainSnapshot) { s.Entries[0].Hostname = "*.shop.test" }, false},
		"an address":           {func(s *DomainSnapshot) { s.Entries[0].Hostname = "192.0.2.1" }, false},
		"a port":               {func(s *DomainSnapshot) { s.Entries[0].Hostname = "api.shop.test:443" }, false},
		"the zone":             {func(s *DomainSnapshot) { s.Entries[0].Hostname = "pub.test" }, false},
		"a host of the zone":   {func(s *DomainSnapshot) { s.Entries[0].Hostname = "app-0a0a0a.pub.test" }, false},
		"beside the zone":      {func(s *DomainSnapshot) { s.Entries[0].Hostname = "xpub.test" }, true},
		"no binding":           {func(s *DomainSnapshot) { s.Entries[0].BindingID = "" }, false},
		"no function id":       {func(s *DomainSnapshot) { s.Entries[0].FunctionID = "fn-1" }, false},
		"no project":           {func(s *DomainSnapshot) { s.Entries[0].ProjectID = "" }, false},
		"no label":             {func(s *DomainSnapshot) { s.Entries[0].Label = "" }, false},
		"no proof":             {func(s *DomainSnapshot) { s.Entries[0].ProofUntil = time.Time{} }, false},
		"material at the cap":  {func(s *DomainSnapshot) { s.Entries[0].Chain = strings.Repeat("a", DomainEntryMaxMaterial-6) }, true},
		"material over it":     {func(s *DomainSnapshot) { s.Entries[0].Chain = strings.Repeat("a", DomainEntryMaxMaterial-5) }, false},
		"as many as allowed":   {func(s *DomainSnapshot) { fill(s, DomainSnapshotMaxEntries) }, true},
		"one more":             {func(s *DomainSnapshot) { fill(s, DomainSnapshotMaxEntries+1) }, false},
		"too large as a whole": {func(s *DomainSnapshot) { s.Entries[0].Label = strings.Repeat("a", DomainSnapshotMaxBytes) }, false},
	} {
		s := DomainSnapshot{Version: 1, ExpiresAt: now.Add(time.Minute), Entries: []DomainEntry{entry("api.shop.test")}}
		tc.change(&s)
		raw, _ := json.Marshal(s)
		got, err := ParseDomainSnapshot(raw, "pub.test", now)
		if (err == nil) != tc.ok || (err == nil && len(got.Entries) != len(s.Entries)) || (err != nil && got.Entries != nil) {
			t.Errorf("%s: %d entries, %v; want ok %v", name, len(got.Entries), err, tc.ok)
		}
	}
	for _, raw := range []string{"", "null", "[]", `{"version":"SECRET"}`, `{"version":1,"expiresAt":"SECRET"}`} {
		if _, err := ParseDomainSnapshot([]byte(raw), "pub.test", now); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%q: %v", raw, err)
		}
	}
}

func fill(s *DomainSnapshot, n int) {
	e := s.Entries[0]
	s.Entries = nil
	for i := range n {
		e.Hostname = fmt.Sprintf("a%d.shop.test", i)
		s.Entries = append(s.Entries, e)
	}
}

// A certificate is for its host name alone, and has its own key.
func TestDomainEntryCertificate(t *testing.T) {
	const host = "api.shop.test"
	chain, key := domainPEM(t, host)
	if c, err := (DomainEntry{Hostname: host, Chain: chain, Key: key}).Certificate(); err != nil || c.Leaf == nil {
		t.Fatalf("a good certificate: %v", err)
	}
	_, otherKey := domainPEM(t, host)
	wild, wildKey := domainPEM(t, "*.shop.test")
	two, twoKey := domainPEM(t, host, "other.shop.test")
	for name, e := range map[string]DomainEntry{
		"another key": {Chain: chain, Key: otherKey}, "a wildcard": {Chain: wild, Key: wildKey}, "two names": {Chain: two, Key: twoKey},
		"no key": {Chain: chain}, "nothing": {},
	} {
		e.Hostname = host
		if _, err := e.Certificate(); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}
