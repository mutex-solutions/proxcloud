package main

import (
	"os"
	"strings"
	"testing"
)

// The first recovery pass can check a staged ISO's Metal leases immediately.
func TestMediaRecoveryStartsAfterMetalWiring(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	before, _, started := strings.Cut(string(src), "go projectH.RunMediaRecovery(")
	if !started || !strings.Contains(before, "projectH.SetMetalNetwork(") {
		t.Fatal("start media recovery only after wiring the Metal store")
	}
}
