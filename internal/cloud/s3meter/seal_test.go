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

func TestS3IndependentSignatures(t *testing.T) {
	e, _, _ := fixtureEvidence()
	body, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	counter := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, 32))
	owner := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, 32))
	key := func(k ed25519.PrivateKey) string { return hex.EncodeToString(k.Public().(ed25519.PublicKey)) }
	sign := func(role string, k ed25519.PrivateKey) []byte {
		return ed25519.Sign(k, []byte(fmt.Sprintf("proxcloud:s3-period:v1:%s:%x", role, sha256.Sum256(body))))
	}
	good := signedEnvelope{body, sign("counters", counter), sign("ownership", owner)}
	for _, kind := range []string{"ok", "unsigned", "altered", "one-signer", "untrusted", "trailing", "role-swap"} {
		t.Run(kind, func(t *testing.T) {
			env := good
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
			if kind == "trailing" {
				b = append(b, []byte("{}")...)
			}
			got, err := ReadEvidence(bytes.NewReader(b), k1, k2)
			if (err == nil) != (kind == "ok") {
				t.Fatalf("read: %v", err)
			}
			if err == nil && got.Provider != e.Provider {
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
