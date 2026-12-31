package main

import (
	"io"
	"strings"
	"testing"
)

func TestS3MeterFlagsBeforeConnect(t *testing.T) {
	t.Setenv("S3_METER_POSTGRES_DSN", "")
	t.Setenv("PROXCLOUD_BILLING_PROVIDER", "external")
	for _, tc := range []struct{ args, want string }{
		{"collect -provider p -source a", "usage:"},
		{"collect -provider p -source a -spool /unused", "DSN is required"},
		{"post -provider p -month 2027-01 -seal h -plan plan -payer payer", "explicit native"},
		{"authorize -provider p -month 2027-01 -plan plan -payer payer", "explicit native"},
		{"reconcile -provider p -month 2027-00 -requests-a 1", "month must be"},
		{"approve -provider p -month 2027-01 -plan plan -payer payer", "confirmed seal"},
		{"approve -provider p -month 2027-01 -plan plan -payer payer -seal h", "DSN is required"},
		{"no-charge -provider p -month 2027-01 -payer payer", "a reason"},
		{"no-charge -provider p -month 2027-01 -payer payer -reason unused", "DSN is required"},
		{"settlements -provider p -month 2027-01", "usage:"},
		{"settlements -provider p", "DSN is required"},
		{"check-draft -provider p -month 2027-00", "month must be"},
		{"check-draft -provider p -month 2026-01", "DSN is required"},
		{"reconcile -provider p -month 2027-01 -requests-a 0 -requests-b 1", "all three"},
		{"reconcile -provider p -month 2027-01 -requests-a -1 -requests-b 1 -gateway-response-bytes 0", "all three"},
		{"reconcile -provider p -month 2027-01 -requests-a 0 -requests-b 0 -gateway-response-bytes 0", "DSN is required"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			err := run(t.Context(), strings.Fields(tc.args), nil, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}
