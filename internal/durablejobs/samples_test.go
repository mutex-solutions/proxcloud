package durablejobs_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/platform/chargefanout"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/internal/providerattach"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
)

func validateSample[T any](decode func([]byte) (T, error)) func(*durablejobs.Job) error {
	return func(j *durablejobs.Job) error {
		_, err := decode(j.Payload)
		return err
	}
}

func TestMalformedKnownFieldWithUnknownField(t *testing.T) {
	for _, raw := range []string{`{"a":true,"nonce":42,"version":1}`, `{"nonce":42,"a":true,"version":1}`} {
		j := &durablejobs.Job{Kind: durablejobs.Selftest, Payload: []byte(raw)}
		if err := chargefanout.Validate(j); err != durablejobs.ErrPayload {
			t.Errorf("%s: got %v, want invalid payload", raw, err)
		}
	}
}

// To check the next release, replace only testdata/payloads.json and run
// go test ./internal/durablejobs ./internal/platform/project ./internal/platform/metal -run TestDurableJobPayloads
// The project and metal workers check their private payload types in their own packages.
func TestDurableJobPayloads(t *testing.T) {
	raw, err := os.ReadFile("testdata/payloads.json")
	if err != nil {
		t.Fatal(err)
	}
	var samples map[string]struct {
		Key     string
		Payload json.RawMessage
	}
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatal(err)
	}
	for kind, validate := range map[string]func(*durablejobs.Job) error{
		durablejobs.Selftest:              chargefanout.Validate,
		durablejobs.Billing:               chargefanout.Validate,
		durablejobs.ProviderAttach:        validateSample(providerattach.DecodePayload),
		durablejobs.PlatformRun:           validateSample(platformlife.DecodePayload),
		durablejobs.TemplateUpdateVM:      validateSample(templateupdates.DecodeVMPayload),
		durablejobs.TemplateUpdateSmoke:   validateSample(templateupdates.DecodeSmokePayload),
		durablejobs.TemplateUpdateSandbox: validateSample(templateupdates.DecodeSandboxPayload),
		durablejobs.TemplateUpdateNvidia:  validateSample(templateupdates.DecodeNvidiaPayload),
		durablejobs.CertificateIssue: func(j *durablejobs.Job) error {
			return durablejobs.DecodePayload(j.Payload, &struct{}{}, 0)
		},
	} {
		t.Run(kind, func(t *testing.T) {
			s := samples[kind]
			j := &durablejobs.Job{Kind: kind, Key: s.Key, Payload: s.Payload}
			if err := validate(j); err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(s.Payload, &fields); err != nil {
				t.Fatal(err)
			}
			fields["futureField"] = json.RawMessage(`true`)
			j.Payload, _ = json.Marshal(fields)
			if err := validate(j); err != durablejobs.ErrNewerPayload {
				t.Fatalf("unknown field: %v", err)
			}
		})
	}
}
