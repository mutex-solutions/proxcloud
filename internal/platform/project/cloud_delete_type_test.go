package project

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// A delete that names no type is not held to one. A type that is given must be the name of a type: an empty one, one
// in lower case or anything else is a 400, so that it is never read as "no type" or as a type no row has.
func TestDeleteType(t *testing.T) {
	for query, want := range map[string]string{"": "", "deleteVolumes=true": "", "type=SERVER": "SERVER", "type=DNS_ZONE&deleteVolumes=true": "DNS_ZONE"} {
		q, _ := url.ParseQuery(query)
		if got, herr := deleteType(q); herr != nil || got != want {
			t.Errorf("%q: %q %v, want %q", query, got, herr, want)
		}
	}
	for _, query := range []string{"type=", "type", "type=server", "type=Server", "type=SERVER%20", "type=SERVER,VOLUME", "type=1"} {
		q, _ := url.ParseQuery(query)
		if got, herr := deleteType(q); herr == nil || herr.Status != http.StatusBadRequest || got != "" {
			t.Errorf("%q: %q %v, want a 400", query, got, herr)
		}
	}
}

func TestServerDeleteGuardRequiresExplicitServiceAndCanonicalUUID(t *testing.T) {
	const pinned = "type=SERVER&ifNoBackups=true&ifServerUUID="
	for _, tc := range []struct {
		query   string
		headers []string
		ok      bool
	}{
		{pinned + p8UUID, []string{"svc"}, true},
		{pinned + p8UUID + "&serviceId=svc&deleteVolumes=false", nil, true},
		{pinned + p8UUID + "&serviceId=svc", []string{"svc"}, true},
		{pinned + p8UUID, nil, false},
		{pinned + p8UUID, []string{"svc", "svc"}, false},
		{pinned + p8UUID + "&serviceId=other", []string{"svc"}, false},
		{pinned + p8UUID + "&serviceId=svc&serviceId=other", nil, false},
		{pinned + p8UUID + "&type=SERVER", []string{"svc"}, false},
		{pinned + p8UUID + "&deleteVolumes=false&deleteVolumes=true", []string{"svc"}, false},
		{pinned + "00000000-0000-0000-0000-000000000000", []string{"svc"}, false},
		{pinned + "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA", []string{"svc"}, false},
		{pinned + "11111111111141118111000000000101", []string{"svc"}, false},
		{pinned, []string{"svc"}, false},
	} {
		r := httptest.NewRequest(http.MethodDelete, "/?"+tc.query, nil)
		for _, header := range tc.headers {
			r.Header.Add("X-Service-Id", header)
		}
		guard, err := parseServerDeleteGuard(r)
		if tc.ok && (err != nil || !guard.noBackups || guard.service != "svc" || guard.uuid != p8UUID) || !tc.ok && (err == nil || err.Status != 400) {
			t.Errorf("query %q, headers %q: guard %+v, err %v", tc.query, tc.headers, guard, err)
		}
	}
}
