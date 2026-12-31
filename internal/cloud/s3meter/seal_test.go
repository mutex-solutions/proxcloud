package s3meter

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
)

func readSigned(b []byte, counterKey, ownerKey string) (MonthEvidence, error) {
	var got MonthEvidence
	err := readEnvelope(bytes.NewReader(b), counterKey, ownerKey, func(e MonthEvidence) error {
		got = e
		return nil
	}, func(v IndependentEvent) error {
		got.Events = append(got.Events, v)
		return nil
	})
	return got, err
}

func TestS3IndependentSignatures(t *testing.T) {
	e, _, _ := fixtureEvidence()
	body, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	counter := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, 32))
	owner := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, 32))
	key := func(k ed25519.PrivateKey) string { return hex.EncodeToString(k.Public().(ed25519.PublicKey)) }
	type envelope struct {
		Evidence           json.RawMessage `json:"evidence"`
		CountersSignature  []byte          `json:"countersSignature"`
		OwnershipSignature []byte          `json:"ownershipSignature"`
	}
	for _, kind := range []string{"ok", "signatures-first", "spaced", "unsorted", "duplicate", "events-first", "twice", "no-evidence", "unsigned", "altered", "one-signer", "untrusted", "trailing", "role-swap"} {
		t.Run(kind, func(t *testing.T) {
			e, body := e, body
			switch kind {
			case "spaced": // the signature is over the bytes as they stand in the file
				body = bytes.ReplaceAll(body, []byte(`,"`), []byte(" ,\n \""))
			case "unsorted":
				e.Events = []IndependentEvent{e.Events[0], e.Events[0]}
				e.Events[1].ID = "00000000-0000-4000-8000-000000000001"
				body, _ = json.Marshal(e)
			case "duplicate":
				e.Events = []IndependentEvent{e.Events[0], e.Events[0]}
				body, _ = json.Marshal(e)
			case "events-first":
				body = append(append([]byte(`{"events":[],`), body[1:bytes.Index(body, []byte(`,"events"`))]...), '}')
			}
			sign := func(role string, k ed25519.PrivateKey) []byte {
				return ed25519.Sign(k, fmt.Appendf(nil, "proxcloud:s3-period:v1:%s:%x", role, sha256.Sum256(body)))
			}
			env := envelope{body, sign("counters", counter), sign("ownership", owner)}
			k1, k2 := key(counter), key(owner)
			switch kind {
			case "unsigned":
				env.CountersSignature = nil
			case "altered":
				env.Evidence = bytes.Replace(body, []byte("sample-bucket"), []byte("sample-other"), 1)
			case "one-signer":
				env.OwnershipSignature = sign("ownership", counter)
				k2 = k1
			case "untrusted":
				k1 = k2
			case "role-swap":
				env.OwnershipSignature = sign("counters", owner)
			}
			b, err := json.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			signatures := string(b[bytes.LastIndex(b, []byte(`"countersSignature"`)) : len(b)-1])
			switch kind {
			case "trailing":
				b = append(b, []byte("{}")...)
			case "signatures-first":
				b = fmt.Appendf(nil, `{%s,"evidence": %s }`, signatures, body)
			case "spaced":
				b = fmt.Appendf(nil, "{ \"evidence\" :\n%s , %s }\n", body, signatures)
			case "twice":
				b = fmt.Appendf(nil, `{"evidence":%s,"evidence":%s,%s}`, body, body, signatures)
			case "no-evidence":
				b = fmt.Appendf(nil, `{%s}`, signatures)
			}
			got, err := readSigned(b, k1, k2)
			if (err == nil) != (kind == "ok" || kind == "signatures-first" || kind == "spaced") {
				t.Fatalf("read: %v", err)
			}
			if err == nil && (got.Provider != e.Provider || len(got.Events) != 1 || got.Events[0].ID != e.Events[0].ID) {
				t.Fatal(got)
			}
		})
	}
}

func TestS3EvidenceRejectsAmbiguousFields(t *testing.T) {
	for _, s := range []string{`{"month":"2026-11","month":"2026-12"}`, `{"events":[{"payloadGETBytes":"1","payloadGetBytes":"2"}]}`} {
		if err := unambiguousJSON(json.NewDecoder(bytes.NewBufferString(s)), 0); err == nil {
			t.Fatalf("accepted %s", s)
		}
	}
}
