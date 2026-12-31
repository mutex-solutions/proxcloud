package platformlife

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	pgp "github.com/ProtonMail/go-crypto/openpgp/v2"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

var ErrVaultCustody = errors.New("vault: recovery kit could not be issued or confirmed")

// VaultCustodyChallenge is for protected server-side persistence, not a
// request or status DTO. The challenge itself exists only in the encrypted
// kit. Its hash binds the exact artifact, recipient, installation and seal.
type VaultCustodyChallenge struct {
	InstallationID  string `json:"installationId"`
	SealID          string `json:"sealId"`
	Recipient       string `json:"recipient"`
	KitSHA256       string `json:"kitSha256"`
	ChallengeSHA256 string `json:"challengeSha256"`
}

type VaultCustodyReceipt struct {
	InstallationID string    `json:"installationId"`
	SealID         string    `json:"sealId"`
	Recipient      string    `json:"recipient"`
	KitSHA256      string    `json:"kitSha256"`
	ConfirmedAt    time.Time `json:"confirmedAt"`
	// ChallengeSHA256 lets a recovery ask for the same answer again.
	ChallengeSHA256 string `json:"challengeSha256,omitempty"`
}

// opened says that answer came out of the confirmed kit: whoever sent it could
// open the file now, not only on the day of the receipt.
func (r *VaultCustodyReceipt) opened(answer string) bool {
	if r == nil || len(answer) != 32 || !sha256Hex.MatchString(r.ChallengeSHA256) {
		return false
	}
	p := VaultCustodyChallenge{InstallationID: r.InstallationID, SealID: r.SealID, Recipient: r.Recipient, KitSHA256: r.KitSHA256}
	return subtle.ConstantTimeCompare([]byte(p.digest(answer)), []byte(r.ChallengeSHA256)) == 1
}

func (p VaultCustodyChallenge) digest(answer string) string {
	h := sha256.Sum256([]byte(strings.Join([]string{"vault-custody-v1", p.InstallationID, p.SealID, p.Recipient, p.KitSHA256, answer}, "\x00")))
	return hex.EncodeToString(h[:])
}

// confirmVaultCustody consumes the pending challenge only when the operator
// supplies its answer. The lifecycle owner must load it under lock and commit
// the consumed record and receipt together, never take it from a request.
func (in *Installation) confirmVaultCustody(p *VaultCustodyChallenge, answer string) (VaultCustodyReceipt, error) {
	if in == nil || p == nil || in.Status.Vault == nil || p.InstallationID != in.ID || !vaultInstallationID.MatchString(in.ID) || p.SealID != in.Status.Vault.SealID || !vaultSealID.MatchString(p.SealID) ||
		!sha256Hex.MatchString(p.KitSHA256) || !sha256Hex.MatchString(p.ChallengeSHA256) || len(answer) != 32 || subtle.ConstantTimeCompare([]byte(p.digest(answer)), []byte(p.ChallengeSHA256)) != 1 {
		return VaultCustodyReceipt{}, ErrVaultCustody
	}
	r := VaultCustodyReceipt{InstallationID: in.ID, SealID: p.SealID, Recipient: p.Recipient, KitSHA256: p.KitSHA256, ConfirmedAt: time.Now().UTC(), ChallengeSHA256: p.ChallengeSHA256}
	*p = VaultCustodyChallenge{}
	return r, nil
}

// sealCustodyKit is internal until the lifecycle owner verifies the fixed
// break-glass AppRole, authenticates the operator and durably audits issuance.
// No route accepts secret material, and no caller can use a receipt to bypass
// backup or authorize registration. The file is an ordinary binary OpenPGP
// message containing JSON (staticKey is the base64 of 32 binary bytes).
func (in *Installation) sealCustodyKit(keys *textcrypt.BlobKeys, sec *Secrets, recipient []byte, expectedFingerprint, roleID, secretID string) ([]byte, VaultCustodyChallenge, error) {
	fail := func() ([]byte, VaultCustodyChallenge, error) { return nil, VaultCustodyChallenge{}, ErrVaultCustody }
	if in == nil || sec == nil || sec.ID != in.ID || in.Status.Vault == nil || !vaultClusterID.MatchString(roleID) || !vaultClusterID.MatchString(secretID) || roleID == secretID || len(recipient) > 64<<10 {
		return fail()
	}
	const begin = "-----BEGIN PGP PUBLIC KEY BLOCK-----"
	const end = "-----END PGP PUBLIC KEY BLOCK-----"
	pub := bytes.TrimSpace(recipient)
	if !bytes.HasPrefix(pub, []byte(begin)) || !bytes.HasSuffix(pub, []byte(end)) || bytes.Count(pub, []byte("-----BEGIN ")) != 1 || bytes.Count(pub, []byte("-----END ")) != 1 {
		return fail()
	}
	block, err := armor.Decode(bytes.NewReader(pub))
	if err != nil || block.Type != pgp.PublicKeyType {
		return fail()
	}
	packets := packet.NewReader(block.Body)
	to, err := pgp.ReadEntity(packets)
	if err != nil || to == nil || to.PrimaryKey == nil || to.PrivateKey != nil {
		return fail()
	}
	// Compare the whole fingerprint confirmed through an independent channel,
	// not a short key ID or a user ID asserted by the submitted key.
	fingerprint := hex.EncodeToString(to.PrimaryKey.Fingerprint)
	if len(fingerprint) != 40 && len(fingerprint) != 64 || !strings.EqualFold(expectedFingerprint, fingerprint) {
		return fail()
	}
	if _, err := packets.Next(); err != io.EOF {
		return fail()
	}
	for _, s := range to.Subkeys {
		if s.PrivateKey != nil {
			return fail()
		}
	}
	var challenge [16]byte
	rand.Read(challenge[:])
	defer clear(challenge[:])
	answer := hex.EncodeToString(challenge[:])
	p := VaultCustodyChallenge{InstallationID: in.ID, SealID: in.Status.Vault.SealID, Recipient: fingerprint}
	var encrypted bytes.Buffer
	err = sec.Vault.withKey(keys, in.ID, p.SealID, func(k []byte) error {
		w, err := pgp.Encrypt(&encrypted, []*pgp.Entity{to}, nil, nil, nil, nil)
		if err != nil {
			return ErrVaultCustody
		}
		data, err := json.Marshal(struct {
			Version        int    `json:"version"`
			InstallationID string `json:"installationId"`
			SealID         string `json:"sealId"`
			StaticKey      []byte `json:"staticKey"`
			RoleID         string `json:"breakGlassRoleId"`
			SecretID       string `json:"breakGlassSecretId"`
			Challenge      string `json:"challenge"`
		}{1, in.ID, p.SealID, k, roleID, secretID, answer})
		defer clear(data)
		if err != nil {
			return ErrVaultCustody
		}
		if _, err := w.Write(data); err != nil {
			return ErrVaultCustody
		}
		return w.Close()
	})
	if err != nil {
		return fail()
	}
	h := sha256.Sum256(encrypted.Bytes())
	p.KitSHA256 = hex.EncodeToString(h[:])
	p.ChallengeSHA256 = p.digest(answer)
	return encrypted.Bytes(), p, nil
}
