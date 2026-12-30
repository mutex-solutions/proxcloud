package csigw

import (
	"testing"
	"time"
)

func TestRegisteredClusterAdmission(t *testing.T) {
	c := Credential{ID: "cluster", ProjectID: "p", ComputeServiceID: "compute", Pool: "pool", SecretSHA256: "fixture"}
	if !admissionMatches(&c, &c) || admissionMatches(&c, nil) {
		t.Fatal("invalid admission decision")
	}
	for _, change := range []func(*Credential){func(x *Credential) { x.ProjectID = "other" }, func(x *Credential) { x.Pool = "another" }, func(x *Credential) { x.ComputeServiceID = "other" }, func(x *Credential) { x.SecretSHA256 = "new" }, func(x *Credential) { now := time.Now(); x.RevokedAt = &now }} {
		copy := c
		change(&copy)
		if admissionMatches(&c, &copy) {
			t.Fatal("stale grant admitted")
		}
	}
}
