package project

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

func TestMediaCreateRequiresLicenceAndIgnoresNoUnknownFields(t *testing.T) {
	for _, body := range []string{
		`{"name":"Test ISO","url":"https://example.test/installer.iso"}`,
		`{"name":"Test ISO","url":"https://example.test/installer.iso","acceptedLicence":true,"volid":"foreign:iso/foo.iso"}`,
		`{"name":"Test ISO","url":"https://example.test/installer.iso","acceptedLicence":true} {}`,
	} {
		if _, err := readMediaCreate(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/media", strings.NewReader(body))); err == nil {
			t.Fatalf("accepted invalid request %s", body)
		}
	}
	if m, err := readMediaCreate(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/media", strings.NewReader(`{"name":"Test ISO","url":"https://example.test/installer.iso","acceptedLicence":true}`))); err != nil || m.Name != "Test ISO" {
		t.Fatalf("valid request rejected: %+v, %v", m, err)
	}
}

func TestMediaViewDoesNotExposeCatalogClaimsOrStorageDetails(t *testing.T) {
	for _, owner := range []string{"", "own-project"} {
		r := media.Row{ID: "id", ProjectID: owner, Name: "Test ISO", State: media.Ready, Volume: "private-store:iso/file", Node: "private-node",
			AcceptedBy: "private-operator", UsedBy: []string{"server-id"}, Attempts: []media.Attempt{{UPID: "private-task"}}}
		data, err := json.Marshal(showMedia(r))
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"private-store", "private-task", "private-node"} {
			if strings.Contains(string(data), forbidden) {
				t.Fatalf("internal detail leaked: %s", data)
			}
		}
		if strings.Contains(string(data), "server-id") != (owner != "") || strings.Contains(string(data), "private-operator") != (owner != "") {
			t.Fatalf("incorrect claim/licence visibility: %s", data)
		}
	}
}
