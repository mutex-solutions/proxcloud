package externalservice

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"testing"
)

// The control planes of a site reach its sign-in service only where that has an address the fence refuses.
func TestSignInAddresses(t *testing.T) {
	old := lookupHost
	t.Cleanup(func() { lookupHost = old })
	lookupHost = func(_ context.Context, host string) ([]netip.Addr, error) {
		if host != "id.example.com" {
			return nil, errors.New("no such host")
		}
		var out []netip.Addr
		for _, a := range []string{"10.0.0.8", "8.8.8.8", "9.9.9.9", "100.64.0.8", "127.0.0.1", "169.254.169.254", "fd00::8"} {
			out = append(out, netip.MustParseAddr(a))
		}
		return out, nil
	}
	for issuer, want := range map[string]string{
		"https://id.example.com/realms/main":      "[9.9.9.9:443 10.0.0.8:443 100.64.0.8:443]",
		"https://id.example.com:8443/realms/main": "[9.9.9.9:8443 10.0.0.8:8443 100.64.0.8:8443]",
		"http://id.example.com":                   "[]", // no API server takes it
		"https://gone.example.com":                "[]",
		"":                                        "[]",
	} {
		if got := fmt.Sprint(signInAddresses(t.Context(), issuer, []string{"9.9.9.0/24"})); got != want {
			t.Errorf("%q: %s, want %s", issuer, got, want)
		}
	}
}
