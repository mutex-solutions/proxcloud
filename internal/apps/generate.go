package apps

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"slices"
)

type Secrets map[string]string

// Generate never changes the caller's copy or rotates an existing key implicitly.
func (m *Manifest) Generate(have Secrets, again []string) (Secrets, error) {
	out := Secrets{}
	maps.Copy(out, have)
	for _, key := range again {
		if !slices.ContainsFunc(m.Generated, func(g Generated) bool { return g.Key == key && !g.Fixed }) {
			return nil, errors.New("regenerate: unknown or fixed generated key")
		}
		delete(out, key)
	}
	for _, g := range m.Generated {
		if _, ok := out[g.Key]; ok {
			continue
		}
		switch g.Type {
		case "password", "token":
			out[g.Key] = rand.Text()
		case "key32":
			var key [32]byte
			rand.Read(key[:])
			out[g.Key] = base64.StdEncoding.EncodeToString(key[:])
		case "rsa2048":
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				return nil, fmt.Errorf("generated %s: could not create RSA key", g.Key)
			}
			out[g.Key] = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
		default:
			return nil, fmt.Errorf("generated %s: unknown type", g.Key)
		}
	}
	return out, nil
}

// The public half for DNS is a base64 SubjectPublicKeyInfo, without PEM headers.
func publicKey(private string) string {
	block, _ := pem.Decode([]byte(private))
	if block == nil || block.Type != "RSA PRIVATE KEY" {
		return ""
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil || key.N.BitLen() != 2048 {
		return ""
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(der)
}
