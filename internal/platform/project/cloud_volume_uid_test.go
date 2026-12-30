package project

import (
	"net/http/httptest"
	"testing"
)

func TestVolumeUIDQuery(t *testing.T) {
	const id = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	const query = "type=VOLUME&uid=" + id
	p := &Project{Services: []any{map[string]any{"serviceId": "a"}, map[string]any{"serviceId": "b"}}}
	for _, tc := range []struct {
		query, service string
		ok             bool
	}{
		{query + "&limit=1", "a", true}, {query + "&serviceId=b", "b", true},
		{query, "", false}, {query, "other", false}, {query + "&location=x", "a", false},
		{query + "&serviceId=b", "a", false}, {query + "&uid=" + id, "a", false},
		{query + "&type=VOLUME_BACKUP", "a", false}, {"type=VOLUME&uid=bad", "a", false},
		{"type=VOLUME_SNAPSHOT&uid=" + id, "a", false}, {"type=VOLUME&uid=", "a", false},
	} {
		r := httptest.NewRequest("POST", "/resource?"+tc.query, nil)
		if tc.service != "" {
			r.Header.Set("x-service-id", tc.service)
		}
		service, uid, err := volumeUIDQuery(r, p)
		if (err == nil) != tc.ok || tc.ok && (uid != id || service != tc.service) {
			t.Errorf("%+v: %q %q %v", tc, service, uid, err)
		}
	}
}
