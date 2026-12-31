package project

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestMediaLimitsFollowProviderOfferWithoutLeakingStorage(t *testing.T) {
	h := &Handler{mediaDir: "/private/staging"}
	m := map[string]any{"storage": "private-iso", "stagingGiB": 30}
	es := &externalservice.ExternalService{ID: "pve-1", Config: map[string]any{"provider": "proxmox", "media": m}}
	if got := h.mediaLimits(es, 7); !reflect.DeepEqual(got, mediaLimits{ServiceID: "pve-1", MaxGiB: 8, MaxPerProject: 10, URLMaxHours: 6, ProjectCount: 7, UploadChunkBytes: media.UploadChunkSize}) {
		t.Fatalf("unexpected defaults: %+v", got)
	}
	m["offered"], m["maxGiB"], m["maxPerProject"], m["urlMaxHours"] = true, 12, 4, 24
	got := h.mediaLimits(es, 4)
	if !got.ImportEnabled || got.MaxGiB != 12 || got.MaxPerProject != 4 || got.URLMaxHours != 24 || got.ProjectCount != 4 {
		t.Fatalf("wrong offer or limits: %+v", got)
	}
	b, err := json.Marshal(got)
	if err != nil || strings.Contains(string(b), "private") || strings.Contains(string(b), "staging") {
		t.Fatalf("invalid public response: %s (%v)", b, err)
	}
	for field, bad := range map[string]any{"url": false, "stagingGiB": 0, "maxGiB": 1<<20 + 1, "urlMaxHours": 169, "storage": "local"} {
		prior := m[field]
		m[field] = bad
		if h.mediaLimits(es, 0).ImportEnabled {
			t.Errorf("accepted invalid %s", field)
		}
		m[field] = prior
	}
	es.Status = externalservice.StatusDisabled
	if h.mediaLimits(es, 1).ImportEnabled {
		t.Fatal("disabled provider")
	}
	es.Status = ""
	h.mediaDir = ""
	if h.mediaLimits(es, 1).ImportEnabled {
		t.Fatal("missing staging directory")
	}
}

func TestMediaDownloadOutlastsItsRequestButNotTheAPI(t *testing.T) {
	life, drain := context.WithCancel(t.Context())
	h := &Handler{mediaUploadLife: life}
	request, leave := context.WithCancel(t.Context())
	ctx, cancel := h.detachedMedia(request)
	defer cancel()
	leave()
	if ctx.Err() != nil {
		t.Fatal("a closed page or a gateway timeout stopped the download")
	}
	drain()
	<-ctx.Done()
}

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

func TestMediaCreateCompressionOnlyAcceptsExplicitURLFormats(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for _, c := range []struct {
		payload string
		format  media.URLCompression
		valid   bool
	}{
		{`"url":"https://example.test/iso"`, media.URLRaw, true},
		{`"url":"https://example.test/iso","compression":"gzip","packedSha256":"` + sum + `","sha256":"` + sum + `"`, media.URLGzip, true},
		{`"url":"https://example.test/iso","compression":"bzip2"`, media.URLBzip2, true},
		{`"sizeBytes":123`, media.URLRaw, true},
		{`"sizeBytes":123,"compression":"gzip"`, media.URLRaw, false},
		{`"sizeBytes":123,"packedSha256":"` + sum + `"`, media.URLRaw, false},
		{`"url":"https://example.test/iso","compression":"zip"`, media.URLRaw, false},
		{`"url":"https://example.test/iso","compression":"gzip","packedSha256":"not a digest"`, media.URLRaw, false},
		{`"url":"https://example.test/iso","packedSha256":"` + sum + `"`, media.URLRaw, false},
	} {
		body := `{"name":"Test ISO","acceptedLicence":true,` + c.payload + `}`
		got, err := readMediaCreate(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/media", strings.NewReader(body)))
		if (err == nil) != c.valid || c.valid && got.Compression != c.format {
			t.Errorf("%s: wanted valid=%t format=%q, got %+v; %v", c.payload, c.valid, c.format, got, err)
		}
	}
}

func TestMediaViewDoesNotExposeCatalogClaimsOrStorageDetails(t *testing.T) {
	for _, owner := range []string{"", "own-project"} {
		r := media.Row{ID: "id", ProjectID: owner, Name: "Test ISO", State: media.Ready, Volume: "private-store:iso/file", Node: "private-node",
			AcceptedBy: "private-operator", UsedBy: []string{"server-id"}, Attempts: []media.Attempt{{UPID: "private-task"}},
			PendingAttach: map[string]string{"different-server": "private-intent"}, CatalogLicence: &media.CatalogLicence{By: "catalog-operator"},
			CatalogProvenance: &media.CatalogProvenance{SourceURL: "private-source", PackedSHA256: "private-packed-sum"}}
		data, err := json.Marshal(showMedia(r))
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"private-store", "private-task", "private-node", "private-intent", "different-server", "catalog-operator", "private-source", "private-packed-sum"} {
			if strings.Contains(string(data), forbidden) {
				t.Fatalf("internal detail leaked: %s", data)
			}
		}
		if strings.Contains(string(data), "server-id") != (owner != "") || strings.Contains(string(data), "private-operator") != (owner != "") {
			t.Fatalf("incorrect claim/licence visibility: %s", data)
		}
	}
}

func TestMediaCatalogListDoesNotTreatOwnerlessReadyAsApproved(t *testing.T) {
	rows := []media.Row{
		{ServiceID: "site", ID: "old", State: media.Ready, Source: "url"},
		{ServiceID: "site", ID: "unverified", State: media.Ready, Source: media.CatalogSource},
		{ServiceID: "site", ID: "mine", ProjectID: "project", State: media.Ready},
		{ServiceID: "other-site", ID: "other", State: media.Ready},
	}
	if got := visibleMediaCatalog("site", rows); len(got) != 0 {
		t.Fatalf("unverified or out-of-scope catalog rows visible: %v", got)
	}
}
