package vault

import (
	"context"
	"net/http"
	"strings"
)

const (
	keyType       = "aes256-gcm96"
	maxPlaintext  = 32 << 10
	maxCiphertext = 48 << 10
)

// ValidKey accepts one Transit key name, never a path or policy expression.
func ValidKey(name string) bool { return segment.MatchString(name) }

// Key is public metadata only. The package has no export, backup, deletion
// or arbitrary key-configuration operation.
type Key struct {
	Name          string `json:"name"`
	Latest        uint64 `json:"latestVersion"`
	MinDecryption uint64 `json:"minDecryptionVersion"`
}

func (n Namespace) Key(ctx context.Context, token, name string) (Key, error) {
	if !segment.MatchString(name) {
		return Key{}, ErrInvalid
	}
	var result struct {
		Data struct {
			Name            string `json:"name"`
			Type            string `json:"type"`
			Latest          uint64 `json:"latest_version"`
			MinDecryption   uint64 `json:"min_decryption_version"`
			Exportable      *bool  `json:"exportable"`
			PlaintextBackup *bool  `json:"allow_plaintext_backup"`
			DeletionAllowed *bool  `json:"deletion_allowed"`
			Derived         *bool  `json:"derived"`
		}
	}
	if err := n.client.call(ctx, http.MethodGet, "transit/keys/"+name, n.path, token, nil, &result); err != nil {
		return Key{}, err
	}
	d := result.Data
	if d.Name != name || d.Type != keyType || d.Latest == 0 || d.MinDecryption == 0 || d.MinDecryption > d.Latest {
		return Key{}, ErrConfiguration
	}
	for _, flag := range []*bool{d.Exportable, d.PlaintextBackup, d.DeletionAllowed, d.Derived} {
		if flag == nil || *flag {
			return Key{}, ErrConfiguration
		}
	}
	return Key{Name: name, Latest: d.Latest, MinDecryption: d.MinDecryption}, nil
}

// CreateKey runs after slot reservation. Never infer creation from a
// successful POST alone: OpenBao can return an existing key unchanged.
func (n Namespace) CreateKey(ctx context.Context, token, name string) (Key, error) {
	if _, err := n.Key(ctx, token, name); err != ErrNotFound {
		if err == nil {
			err = ErrConflict
		}
		return Key{}, err
	}
	body := map[string]any{"type": keyType, "exportable": false, "allow_plaintext_backup": false, "derived": false}
	if err := n.client.call(ctx, http.MethodPost, "transit/keys/"+name, n.path, token, body, nil); err != nil {
		return Key{}, err
	}
	key, err := n.Key(ctx, token, name)
	if err != nil {
		return Key{}, err
	}
	if key.Latest != 1 {
		return Key{}, ErrConflict
	}
	return key, nil
}

// RotateKey requires the caller to serialize updates. This is not server-side
// CAS. If the response is lost, reconcile with Key before another attempt.
func (n Namespace) RotateKey(ctx context.Context, token, name string, expected uint64) (Key, error) {
	if expected == 0 || expected == ^uint64(0) {
		return Key{}, ErrInvalid
	}
	before, err := n.Key(ctx, token, name)
	if err != nil {
		return Key{}, err
	}
	if before.Latest != expected {
		return Key{}, ErrConflict
	}
	if err := n.client.call(ctx, http.MethodPost, "transit/keys/"+name+"/rotate", n.path, token, nil, nil); err != nil {
		return Key{}, err
	}
	after, err := n.Key(ctx, token, name)
	if err != nil {
		return Key{}, err
	}
	if after.Latest != expected+1 || after.MinDecryption != before.MinDecryption {
		return Key{}, ErrConfiguration
	}
	return after, nil
}

// Ciphertext is opaque: OpenBao owns the versioned wire format. Do not
// interpret, log or serialize a response until the caller requests it.
type Ciphertext struct{ value string }

func (c Ciphertext) Value() string    { return c.value }
func (c Ciphertext) String() string   { return "[redacted]" }
func (c Ciphertext) GoString() string { return c.String() }

type Plaintext struct{ value []byte }

func (p Plaintext) Reveal() []byte   { return p.value }
func (p Plaintext) String() string   { return "[redacted]" }
func (p Plaintext) GoString() string { return p.String() }

func ValidCiphertext(s string) bool {
	return len(s) > 0 && len(s) <= maxCiphertext && strings.IndexFunc(s, func(r rune) bool { return r < '!' || r > '~' }) == -1
}

// Encrypt and Decrypt send only the named operation with the original scoped
// credential. encoding/json handles the base64 representation of []byte.
func (n Namespace) Encrypt(ctx context.Context, token, name string, plaintext []byte) (Ciphertext, error) {
	if !segment.MatchString(name) || len(plaintext) == 0 || len(plaintext) > maxPlaintext {
		return Ciphertext{}, ErrInvalid
	}
	var result struct{ Data struct{ Ciphertext string } }
	if err := n.client.call(ctx, http.MethodPost, "transit/encrypt/"+name, n.path, token, map[string][]byte{"plaintext": plaintext}, &result); err != nil {
		return Ciphertext{}, err
	}
	if !ValidCiphertext(result.Data.Ciphertext) {
		return Ciphertext{}, ErrUnavailable
	}
	return Ciphertext{result.Data.Ciphertext}, nil
}

func (n Namespace) Decrypt(ctx context.Context, token, name, ciphertext string) (Plaintext, error) {
	if !ValidKey(name) || !ValidCiphertext(ciphertext) {
		return Plaintext{}, ErrInvalid
	}
	var result struct{ Data struct{ Plaintext []byte } }
	if err := n.client.call(ctx, http.MethodPost, "transit/decrypt/"+name, n.path, token, map[string]string{"ciphertext": ciphertext}, &result); err != nil {
		return Plaintext{}, err
	}
	if len(result.Data.Plaintext) == 0 || len(result.Data.Plaintext) > maxPlaintext {
		return Plaintext{}, ErrUnavailable
	}
	return Plaintext{result.Data.Plaintext}, nil
}
