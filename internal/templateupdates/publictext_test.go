package templateupdates

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

// A step that fails after an earlier one acted is told in the report, which is also audited: without the inner text.
func TestPublishAllReportHidesInternalErrors(t *testing.T) {
	const inner = "dial tcp 192.0.2.5:5432"
	for name, tc := range map[string]struct {
		err        error
		code, want string
	}{
		"database": {errors.New(inner), "next_step_failed", "API log"},
		"registry": {scrub(&url.Error{Op: "Get", URL: "https://ghcr.example/x", Err: errors.New(inner)}), "next_step_failed", "github: Get request failed"},
		"refused":  {ErrBlocklisted, "digest_withdrawn", "withdrawn"},
	} {
		r := &PublishAllReport{Actions: []string{"published pve1/9000"}}
		if err := r.stop(tc.err); err != nil || r.Error == nil {
			t.Fatalf("%s: %v, %+v", name, err, r.Error)
		}
		if r.Error.Code != tc.code || !strings.Contains(r.Error.Message, tc.want) || strings.Contains(r.Error.Message, "192.0.2.5") {
			t.Errorf("%s: %+v", name, r.Error)
		}
	}
}
