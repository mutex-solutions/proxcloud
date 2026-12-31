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
