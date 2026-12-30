package platformlife

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	pgp "github.com/ProtonMail/go-crypto/openpgp/v2"
)

func TestVaultCustodyKit(t *testing.T) {
	const roleID = "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"
	const secretID = "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb"
	in, sec := vaultSealFixture(t)
	keys := testCertKeys(t)
	if err := in.PrepareVaultSeal(keys, sec, true); err != nil {
		t.Fatal(err)
	}
	entity, err := pgp.NewEntity("unit fixture", "", "fixture@example.invalid", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}
	encode := func(private bool) []byte {
		t.Helper()
		var b bytes.Buffer
		w, err := armor.Encode(&b, pgp.PublicKeyType, nil)
		if err != nil {
			t.Fatal(err)
		}
		if private {
			err = entity.SerializePrivate(w, nil)
		} else {
			err = entity.Serialize(w)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	pub := encode(false)
	fingerprint := hex.EncodeToString(entity.PrimaryKey.Fingerprint)
	kit, pending, err := in.sealCustodyKit(keys, sec, pub, fingerprint, roleID, secretID)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := pgp.ReadMessage(bytes.NewReader(kit), pgp.EntityList{entity}, nil, nil)
	if err != nil || !opened.IsEncrypted {
		t.Fatal("not an OpenPGP encrypted message")
	}
	b, err := io.ReadAll(opened.UnverifiedBody)
	if err != nil {
		t.Fatal("could not authenticate and finish reading")
	}
	defer clear(b)
	var payload struct {
		Version                                                                 int
		InstallationID, SealID, BreakGlassRoleID, BreakGlassSecretID, Challenge string
		StaticKey                                                               []byte
	}
	if err = json.Unmarshal(b, &payload); err != nil || payload.Version != 1 || payload.InstallationID != in.ID || payload.SealID != in.Status.Vault.SealID || payload.BreakGlassRoleID != roleID || payload.BreakGlassSecretID != secretID {
		t.Fatal("wrong custody kit payload")
	}
	if err := sec.Vault.withKey(keys, in.ID, payload.SealID, func(k []byte) error {
		if !bytes.Equal(k, payload.StaticKey) {
			return ErrVaultCustody
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	consumed := pending
	receipt, err := in.confirmVaultCustody(&consumed, payload.Challenge)
	if err != nil || receipt.KitSHA256 != pending.KitSHA256 || receipt.Recipient != pending.Recipient || receipt.ConfirmedAt.IsZero() {
		t.Fatal("valid offline challenge refused")
	}
	if _, err := in.confirmVaultCustody(&consumed, payload.Challenge); err != ErrVaultCustody || consumed != (VaultCustodyChallenge{}) {
		t.Fatal("confirmation can be replayed against consumed record")
	}
	stored, _ := json.Marshal([]any{pending, receipt})
	for _, raw := range [][]byte{[]byte(payload.Challenge), []byte(secretID), []byte(roleID), payload.StaticKey} {
		if bytes.Contains(stored, raw) || bytes.Contains(kit, raw) {
			t.Fatal("custody secret outside encrypted payload")
		}
	}
	for _, alter := range []func(*VaultCustodyChallenge){func(p *VaultCustodyChallenge) { p.InstallationID = "pi-00000000" }, func(p *VaultCustodyChallenge) { p.SealID = "other" }, func(p *VaultCustodyChallenge) { p.KitSHA256 = strings.Repeat("a", 64) }, func(p *VaultCustodyChallenge) { p.Recipient = "other" }, func(p *VaultCustodyChallenge) { p.ChallengeSHA256 = strings.Repeat("b", 64) }} {
		bad := pending
		alter(&bad)
		if _, err := in.confirmVaultCustody(&bad, payload.Challenge); err != ErrVaultCustody {
			t.Fatal("accepted unrelated challenge")
		}
	}
	if _, err := in.confirmVaultCustody(&pending, strings.Repeat("f", 32)); err != ErrVaultCustody {
		t.Fatal("accepted incorrect answer")
	}
	for _, bad := range [][]byte{nil, []byte("not a public key"), append(bytes.Clone(pub), pub...), encode(true), bytes.Repeat([]byte{'x'}, 65537)} {
		if kit, _, err := in.sealCustodyKit(keys, sec, bad, fingerprint, roleID, secretID); err != ErrVaultCustody || len(kit) != 0 {
			t.Fatal("accepted invalid recipient")
		}
	}
	if kit, _, err := in.sealCustodyKit(nil, sec, pub, fingerprint, roleID, secretID); err != ErrVaultCustody || kit != nil {
		t.Fatal("released kit without authenticated seal")
	}
	if kit, _, err := in.sealCustodyKit(keys, sec, pub, "wrong-fingerprint", roleID, secretID); err != ErrVaultCustody || kit != nil {
		t.Fatal("wrong recipient fingerprint accepted")
	}
}
