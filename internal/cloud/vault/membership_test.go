package vault

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestRaftServers(t *testing.T) {
	status := http.StatusOK
	c := &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: evidenceTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.String() != "https://fixture.invalid/v1/sys/storage/raft/configuration" || req.Header.Get("X-Vault-Token") != "evidence" || req.Header.Get("X-Vault-Namespace") != "" {
			t.Fatal("wrong request")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"data":{"config":{"index":0,"servers":[
			{"address":"a:8201","leader":false,"node_id":"bao-a-0","protocol_version":"3","voter":true},
			{"address":"b:8201","leader":true,"node_id":"bao-a-peer-1-1","protocol_version":"3","voter":true},
			{"address":"c:8201","leader":false,"node_id":"bao-a-peer-2-2","protocol_version":"3","voter":false}]}}}`))}, nil
	})}}
	want := []RaftServer{{"bao-a-0", false, true}, {"bao-a-peer-1-1", true, true}, {"bao-a-peer-2-2", false, false}}
	if got, err := c.RaftServers(t.Context(), "evidence"); err != nil || !slices.Equal(got, want) {
		t.Fatal(got, err)
	}
	status = http.StatusForbidden
	if got, err := c.RaftServers(t.Context(), "evidence"); err != ErrDenied || got != nil {
		t.Fatal("refused read gave members", got, err)
	}
}

func TestRaftHealthAndStepDown(t *testing.T) {
	status, body := http.StatusOK, `{"data":{"healthy":false,"leader":"bao-a-0","servers":{
		"bao-a-0":{"id":"bao-a-0","last_contact":"0s","last_index":87,"healthy":true,"status":"leader"},
		"bao-a-peer-1-1":{"id":"bao-a-peer-1-1","last_contact":"12.2s","last_index":87,"healthy":false,"status":"voter"}}}}`
	var sent string
	c := &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: evidenceTransport(func(req *http.Request) (*http.Response, error) {
		sent = req.Method + " " + req.URL.Path + " " + req.Header.Get("X-Vault-Token")
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	got, err := c.RaftHealth(t.Context(), "evidence")
	if err != nil || len(got) != 2 || !got["bao-a-0"] || got["bao-a-peer-1-1"] || sent != "GET /v1/sys/storage/raft/autopilot/state evidence" {
		t.Fatal(got, err, sent)
	}
	// A voter that has just become active has no state yet.
	for _, body = range []string{"", `{"data":{}}`} {
		if got, err := c.RaftHealth(t.Context(), "evidence"); err != ErrUnavailable || got != nil {
			t.Fatal("no state read as health", got, err)
		}
	}
	status, body = http.StatusNoContent, ""
	if err := c.StepDown(t.Context(), "evidence"); err != nil || sent != "POST /v1/sys/step-down evidence" {
		t.Fatal(err, sent)
	}
	status = http.StatusForbidden
	if err := c.StepDown(t.Context(), "evidence"); err != ErrDenied {
		t.Fatal(err)
	}
}
