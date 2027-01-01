package project

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func TestLBHTTPHostCovered(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	leaf := pve.LBCertificate{DNSNames: []string{"shop.example.org"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	wild := leaf
	wild.DNSNames = []string{"*.example.org"}
	certs := map[string]*lbCertificate{
		"shop":    {LBCertificate: leaf, Sealed: "present"},
		"wild":    {LBCertificate: wild, Sealed: "present"},
		"pending": {LBCertificate: leaf, Status: lbCertIssuing},
		"cluster": {LBCertificate: leaf, Sealed: "present", SecretHash: "cluster-only"},
		"empty":   {LBCertificate: leaf},
	}
	for _, tc := range []struct {
		host string
		ids  []string
		at   time.Time
		want bool
	}{
		{"shop.example.org", []string{"pending", "missing", "shop"}, now, true},
		{"shop.example.org", []string{"pending", "missing", "empty", "cluster"}, now, false},
		{"shop.example.org", []string{"shop"}, now.Add(-2 * time.Hour), false},
		{"shop.example.org", []string{"shop"}, now.Add(2 * time.Hour), false},
		{"api.example.org", []string{"shop"}, now, false},
		{"api.example.org", []string{"shop", "wild"}, now, true},
		{"v2.api.example.org", []string{"wild"}, now, false},
		{"example.org", []string{"wild"}, now, false},
	} {
		if got := lbHTTPHostCovered(tc.host, tc.ids, certs, tc.at); got != tc.want {
			t.Errorf("%s with %v at %v: covered = %v, want %v", tc.host, tc.ids, tc.at, got, tc.want)
		}
	}
}
