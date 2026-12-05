package project

import (
	"net/http"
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
