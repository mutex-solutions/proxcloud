package platformlife

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func vaultSealFixture(t *testing.T) (*Installation, *Secrets) {
	t.Helper()
	in := storeRunInstallation(t)
	in.ID = "pi-1234abcd"
	return in, &Secrets{ID: in.ID}
}

func TestVaultSealCheckpoint(t *testing.T) {
	in, sec := vaultSealFixture(t)
	keys := testCertKeys(t)
	run := &Run{InstallationID: in.ID, Kind: RunApply}
	before := vaultCheckpoint(in, sec)
	if err := in.PrepareVaultSeal(nil, sec, true); !errors.Is(err, textcrypt.ErrBlobKey) || sec.Vault != nil || in.Status.Vault != nil {
		t.Fatal("no blob key must leave both records empty")
	}
	if err := in.PrepareVaultSeal(keys, sec, false); err != ErrVaultPreserved {
		t.Fatal("inferred fresh installation")
	}
	if err := in.PrepareVaultSeal(keys, sec, true); err != nil {
		t.Fatal(err)
	}
	if err := before.check(keys, run, in, sec); err != nil {
		t.Fatal(err)
	}
	saved := *sec.Vault
	if err := in.PrepareVaultSeal(keys, sec, true); err != nil || saved != *sec.Vault {
		t.Fatal("retry replaced the seal")
	}
	if err := before.check(nil, run, in, sec); !errors.Is(err, textcrypt.ErrBlobKey) {
		t.Fatal("saved without authenticating")
	}
	run.Kind = RunRemove
	if err := before.check(keys, run, in, sec); err != ErrVaultPreserved {
		t.Fatal("remove minted a seal")
	}
	// The legacy text cipher must never process or open this field.
	disk := (&Store{}).seal(*sec, func(string) string { t.Fatal("seal passed to legacy cipher"); return "" })
	if disk.Vault == sec.Vault || *disk.Vault != saved {
		t.Fatal("aliased or modified blob")
	}
	raw, err := json.Marshal(disk)
	if err != nil {
		t.Fatal(err)
	}
	var read Secrets
	if json.Unmarshal(raw, &read) != nil || read.Vault == nil || *read.Vault != saved {
		t.Fatal("round-trip changed generation")
	}
	public, err := json.Marshal(in)
	if err != nil || bytes.Contains(public, []byte(saved.Sealed)) || strings.Contains(fmt.Sprintf("%#v", saved), saved.Sealed) {
		t.Fatal("seal in status or log formatting")
	}
	var borrowed []byte
	stop := errors.New("consumer stopped")
	err = read.Vault.withKey(keys, in.ID, in.Status.Vault.SealID, func(key []byte) error {
		borrowed = key
		if len(key) != 32 || bytes.Equal(key, make([]byte, 32)) || bytes.Contains(raw, key) || bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(key))) {
			t.Fatal("invalid or unsealed storage")
		}
		return stop
	})
	if err != stop || !bytes.Equal(borrowed, make([]byte, 32)) {
		t.Fatal("callback failure retained plaintext")
	}
}

func TestVaultSealNeverRegeneratesFromPartialState(t *testing.T) {
	keys := testCertKeys(t)
	for name, mutate := range map[string]func(*Installation, *Secrets){
		"lost blob":            func(_ *Installation, s *Secrets) { s.Vault = nil },
		"lost status":          func(in *Installation, _ *Secrets) { in.Status.Vault = nil },
		"changed bytes":        func(_ *Installation, s *Secrets) { s.Vault.Sealed = "AA==" },
		"unknown key":          func(_ *Installation, s *Secrets) { s.Vault.KeyID = "missing" },
		"another installation": func(in *Installation, s *Secrets) { in.ID = "pi-1234abce"; s.ID = in.ID },
		"another generation": func(in *Installation, s *Secrets) {
			in.Status.Vault.SealID = "different"
			s.Vault.Generation = "different"
		},
		"authenticated short key": func(in *Installation, s *Secrets) {
			_, blob, err := keys.Seal(make([]byte, 31), vaultAAD(in.ID, s.Vault.Generation))
			if err != nil {
				t.Fatal(err)
			}
			s.Vault.Sealed = base64.StdEncoding.EncodeToString(blob)
		},
		"wrong purpose": func(in *Installation, s *Secrets) {
			_, blob, err := keys.Seal(make([]byte, 32), certificateAAD(in.ID, "vault-seal", s.Vault.Generation))
			if err != nil {
				t.Fatal(err)
			}
			s.Vault.Sealed = base64.StdEncoding.EncodeToString(blob)
		},
	} {
		t.Run(name, func(t *testing.T) {
			in, sec := vaultSealFixture(t)
			if err := in.PrepareVaultSeal(keys, sec, true); err != nil {
				t.Fatal(err)
			}
			saved := vaultCheckpoint(in, sec)
			mutate(in, sec)
			if err := in.PrepareVaultSeal(keys, sec, true); err == nil {
				t.Fatal("accepted mismatched seal")
			}
			if err := saved.check(keys, &Run{Kind: RunApply, InstallationID: in.ID}, in, sec); err != ErrVaultPreserved {
				t.Fatal("checkpoint lost ownership")
			}
		})
	}
}

func TestVaultRecordedStateStopsLifecycle(t *testing.T) {
	for _, status := range []Status{
		{Vault: &VaultStatus{SealID: "existing"}},
		{Volumes: []Volume{{Component: FeatureVault}}},
		{Volumes: []Volume{{PVC: "vault/raft-other-0"}}},
		{Components: []ComponentStatus{{Name: FeatureVault}}},
	} {
		in, sec := vaultSealFixture(t)
		in.Status = status
		if err := in.PrepareVaultSeal(testCertKeys(t), sec, true); err == nil || sec.Vault != nil {
			t.Error("created a replacement key")
		}
		for _, kind := range []string{RunRemove, RunApply} {
			if err := in.dataRefusal(kind, true); err != ErrVaultPreserved || dataRefusalCode(err) != CodeVaultPreserved {
				t.Error("generic approval bypassed preservation")
			}
		}
	}
	if isStoreComponent(FeatureVault) || !asksForDeleteData(FeatureVault) {
		t.Error("Vault cannot follow store-off cleanup")
	}
	for _, claim := range []string{"raft-bao-pi-0123abcd-0", "raft-r2-bao-pi-0123abcd-0", "raft-bao-pi-0123abcd-ha-r2-bao-pi-0123abcd-peer-1-1"} {
		p := removal(t)
		p.mutate(func(r *Run, _ *Installation, _ *Secrets) { r.DeleteData = true })
		p.wl.put("/api/v1/persistentvolumes/pvc-vault", map[string]any{"spec": map[string]any{"claimRef": map[string]any{"namespace": "vault", "name": claim}}})
		if end := p.until(4); end != "fail:"+CodeVaultPreserved || p.disabled != 0 {
			t.Error("Remove ignored a discovered Vault claim", claim)
		}
	}
	for _, orphan := range []bool{false, true} {
		p := removal(t)
		p.mutate(func(r *Run, in *Installation, sec *Secrets) {
			r.DeleteData = true
			if orphan {
				sec.Vault = &VaultSeal{Generation: "existing"}
			} else {
				in.Status.Vault = &VaultStatus{SealID: "existing"}
			}
		})
		if end := p.once(); end != "fail:"+CodeVaultPreserved || p.disabled != 0 || len(p.pve.writes) != 0 || p.k8sWrites() != 0 {
			t.Error("queued Remove touched state before preservation")
		}
	}
}
