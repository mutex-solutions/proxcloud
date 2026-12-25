package main

import (
	"os"
	"strings"
	"testing"
)

// The guard of organization SSO judges registry tokens too. Nothing else shows that the line is missing: without it every token goes on, and
// no test can call run, so this reads it.
func TestRegistryTokensAreUnderTheGuard(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil || !strings.Contains(string(src), "projectH.SetTokenGuard(ssoSvc.GuardToken)") {
		t.Fatalf("main.go does not hand the guard to the registry's token service (%v)", err)
	}
}
