package vault

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	keyType       = "aes256-gcm96"
	maxPlaintext  = 32 << 10
	maxCiphertext = 48 << 10
)

// ValidKey accepts one Transit key name, never a path or policy expression.
// It is wider than what OpenBao serves, see RoutableKey: saved names must stay readable.
func ValidKey(name string) bool { return segment.MatchString(name) }

var routableKey = regexp.MustCompile(`^\w([\w.-]{0,62}\w)?$`)

// RoutableKey reports whether OpenBao has a route for a key of this name. It has none
// for a name that starts or ends with a hyphen or a dot, so no such key can exist.
func RoutableKey(name string) bool { return routableKey.MatchString(name) }

// Key is public metadata only. No export, backup or trim operation.
type Key struct {
	Name          string `json:"name"`
	Latest        uint64 `json:"latestVersion"`
	MinDecryption uint64 `json:"minDecryptionVersion"`
}

func (n Namespace) Key(ctx context.Context, token, name string) (Key, error) {
	k, allowed, err := n.readKey(ctx, token, name)
	if allowed {
		return Key{}, ErrConfiguration
	}
	return k, err
}

// Only the delete and recovery paths may inspect a key with deletion enabled.
func (n Namespace) readKey(ctx context.Context, token, name string) (Key, bool, error) {
	if !segment.MatchString(name) {
		return Key{}, false, ErrInvalid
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
		return Key{}, false, err
	}
	d := result.Data
	if d.DeletionAllowed == nil || d.Name != name || d.Type != keyType || d.Latest == 0 || d.MinDecryption == 0 || d.MinDecryption > d.Latest {
		return Key{}, false, ErrConfiguration
	}
	for _, flag := range []*bool{d.Exportable, d.PlaintextBackup, d.Derived} {
		if flag == nil || *flag {
			return Key{}, false, ErrConfiguration
		}
	}
	return Key{Name: name, Latest: d.Latest, MinDecryption: d.MinDecryption}, *d.DeletionAllowed, nil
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

func (n Namespace) expectedKey(ctx context.Context, token, name string, expected uint64) (Key, error) {
	if expected == 0 || expected == ^uint64(0) {
		return Key{}, ErrInvalid
	}
	k, err := n.Key(ctx, token, name)
	if err == nil && k.Latest != expected {
		return Key{}, ErrConflict
	}
	return k, err
}

// RotateKey requires the caller to serialize updates. This is not server-side
// CAS. If the response is lost, reconcile with Key before another attempt.
func (n Namespace) RotateKey(ctx context.Context, token, name string, expected uint64) (Key, error) {
	before, err := n.expectedKey(ctx, token, name, expected)
	if err != nil {
		return Key{}, err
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

// SetMinDecryption changes use of retained versions, never the material itself.
func (n Namespace) SetMinDecryption(ctx context.Context, token, name string, expected, minimum uint64) (Key, error) {
	if minimum == 0 || minimum > expected {
		return Key{}, ErrInvalid
	}
	if _, err := n.expectedKey(ctx, token, name, expected); err != nil {
		return Key{}, err
	}
	body := map[string]uint64{"min_decryption_version": minimum}
	if err := n.client.call(ctx, http.MethodPost, "transit/keys/"+name+"/config", n.path, token, body, nil); err != nil {
		return Key{}, err
	}
	after, err := n.expectedKey(ctx, token, name, expected)
	if err == nil && after.MinDecryption != minimum {
		return Key{}, ErrConfiguration
	}
	return after, err
}

func (n Namespace) setDeletionAllowed(ctx context.Context, token, name string, allowed bool) error {
	return n.client.call(ctx, http.MethodPost, "transit/keys/"+name+"/config", n.path, token, map[string]bool{"deletion_allowed": allowed}, nil)
}

// protectKey never retries deletion. Only a verified missing key is gone.
func (n Namespace) protectKey(ctx context.Context, token, name string, expected uint64) (gone bool, err error) {
	k, allowed, err := n.readKey(ctx, token, name)
	if err == ErrNotFound {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if k.Latest != expected {
		return false, ErrConflict
	}
	if allowed {
		if err := n.setDeletionAllowed(ctx, token, name, false); err != nil {
			return false, err
		}
		_, err = n.expectedKey(ctx, token, name, expected)
	}
	return false, err
}

// DeleteKey requires a durable pending slot under the project lock. Even a
// lost enable response can leave the key deletable. Check on a fresh deadline
// before releasing the child token, including when the caller disconnected.
func (n Namespace) DeleteKey(ctx context.Context, token, name, confirm string, expected uint64) error {
	if confirm != name {
		return ErrInvalid
	}
	before, err := n.expectedKey(ctx, token, name, expected)
	if err != nil {
		return err
	}
	if err = n.setDeletionAllowed(ctx, token, name, true); err == nil {
		k, allowed, readErr := n.readKey(ctx, token, name)
		if readErr == nil && allowed && k == before {
			err = n.client.call(ctx, http.MethodDelete, "transit/keys/"+name, n.path, token, nil, nil)
		} else {
			err = ErrConfiguration
		}
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	gone, checkErr := n.protectKey(cleanup, token, name, expected)
	if err != nil || checkErr != nil || !gone {
		return ErrUnavailable
	}
	return nil
}

// RecoverKeyDelete obtains a new scoped token after an interruption. The
// provisioner itself has no permission to change key configuration.
func (n Namespace) RecoverKeyDelete(ctx context.Context, provisioner, name string, expected uint64) (bool, error) {
	if err := n.VerifyProjectPolicy(ctx, provisioner, ProjectTransitManage); err != nil {
		return false, err
	}
	var gone bool
	err := n.WithProjectToken(ctx, provisioner, ProjectTransitManage, func(child string) error {
		var err error
		gone, err = n.protectKey(ctx, child, name, expected)
		return err
	})
	return gone, err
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
