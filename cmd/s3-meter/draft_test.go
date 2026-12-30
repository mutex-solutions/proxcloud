package main

import (
	"bytes"
	"encoding/json"
	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"os"
	"path/filepath"
	"testing"
)

func TestDraftCommandPrivateAndNoClobber(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := func(name string) string { return filepath.Join(dir, name) }
	c, o, d := file("c"), file("o"), file("draft")
	common := `"provider":"site","eventId":"01234567-1234-4000-8000-123456789012","startedAt":"2020-01-31T23:59:59Z","bucket":"sample"`
	put := func(path, fields string) {
		if err := os.WriteFile(path, []byte("{"+common+","+fields+"}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(c, `"method":"HEAD","status":200,"scope":"object","payloadGETBytes":"0","gatewayGETBytes":"0"`)
	put(o, `"projectId":"pr","billingProfileId":"bp","bucketResourceId":"gen"`)
	var out bytes.Buffer
	t.Setenv("S3_METER_POSTGRES_DSN", "")
	args := []string{"draft", "-provider", "site", "-month", "2020-01", "-counters", c, "-owners", o, "-out", d}
	runDraft := func() error { return run(t.Context(), args, nil, &out) }
	if err := runDraft(); err != nil {
		t.Fatal(err)
	}
	s, err := os.Stat(d)
	if err != nil || s.Mode().Perm() != 0600 {
		t.Fatal(s, err)
	}
	first, err := os.ReadFile(d)
	if err != nil {
		t.Fatal(err)
	}
	var e s3meter.MonthEvidence
	if err = json.Unmarshal(first, &e); err != nil || e.Complete || len(e.Events) != 1 {
		t.Fatal(e, err)
	}
	if err := runDraft(); err == nil {
		t.Fatal("overwrote existing output")
	}
	after, err := os.ReadFile(d)
	if err != nil || !bytes.Equal(first, after) {
		t.Fatal("changed existing draft", err)
	}
	args[len(args)-1] = file("absent")
	if err := os.Chmod(c, 0644); err != nil {
		t.Fatal(err)
	}
	if err := runDraft(); err == nil {
		t.Fatal("read unprotected counters")
	}
	if _, err := os.Stat(file("absent")); !os.IsNotExist(err) {
		t.Fatal("failed draft published", err)
	}
}
