package platformlife

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVaultExportRestoreWithoutStore(t *testing.T) {
	ctx := t.Context()
	b, store, m, first := vaultJournalFixture(t)
	m.Control.Version = 1
	m.Control.Ciphertext = "vault:v1:" + base64.StdEncoding.EncodeToString(make([]byte, 32))
	head, err := b.AppendFence(ctx, m.ClusterID, first, deletionEntry())
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	receipt, err := b.export(ctx, m, head, first, 1<<20, &buf)
	if err != nil {
		t.Fatal(err)
	}
	reads := store.reads
	store.mode = "wrong version"
	clear(store.rows)
	b.recoveryDir = t.TempDir()
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(b.recoveryDir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	_, _, _, proof := restoreFixture(t)
	original := buf.Bytes()
	for _, tc := range []string{"valid", "no receipt", "wrong checksum", "wrong version", "wrong snapshot", "wrong prefix", "fork", "truncated", "extra data", "corrupt snapshot", "changed after permit"} {
		t.Run(tc, func(t *testing.T) {
			data, r, selected := bytes.Clone(original), receipt, m
			switch tc {
			case "wrong version":
				r.SnapshotVersion = "other"
			case "wrong snapshot":
				selected.SHA256 = strings.Repeat("1", 64)
			case "wrong prefix":
				data = bytes.Replace(data, []byte(first.SHA256), bytes.Repeat([]byte("0"), 64), -1)
			case "fork":
				data = bytes.Replace(data, []byte(deletionEntry().SubjectID), bytes.Repeat([]byte("3"), 32), 1)
			case "truncated":
				data = data[:len(data)-512]
			case "extra data":
				data = append(data, make([]byte, 512)...)
			case "corrupt snapshot":
				data[bytes.Index(data, store.buf.Bytes())+4] ^= 1
			}
			// Even an updated outer digest cannot replace the protected source
			// or make an inconsistent manifest, snapshot or history acceptable.
			sum := sha256.Sum256(data)
			r.Bytes, r.SHA256 = int64(len(data)), hex.EncodeToString(sum[:])
			if tc == "wrong checksum" {
				r.SHA256 = strings.Repeat("0", 64)
			}
			raw, _ := json.Marshal(r)
			if tc == "no receipt" {
				raw = nil
			}
			write("receipt.json", raw)
			write("export.tar", data)
			target, permits := &isolatedTarget{}, 0
			err := b.restoreIsolated(ctx, selected, proof, target, "temporary", func(context.Context) error {
				permits++
				if tc == "changed after permit" {
					data[bytes.Index(data, store.buf.Bytes())+4] ^= 1
					write("export.tar", data)
				}
				return nil
			})
			switch tc {
			case "valid":
				if err != nil || permits != 1 || target.calls != 1 || !bytes.Equal(target.data.Bytes(), store.buf.Bytes()) {
					t.Fatal("did not restore the exact sealed member once", err)
				}
			case "changed after permit":
				if err != ErrVaultRestoreUncertain || permits != 1 || target.calls != 1 || int64(target.data.Len()) >= m.Size {
					t.Fatal("sent a changed snapshot or lost the spent permit", err)
				}
			default:
				if err != ErrVaultRestore || permits != 0 || target.calls != 0 {
					t.Fatal("dispatched an unverified export", err)
				}
			}
			if store.reads != reads {
				t.Fatal("archive recovery contacted the old bucket")
			}
		})
	}
}

// The script keeps only a download that matches the receipt of the portal.
func TestVaultExportScript(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil && os.Getenv("CI") == "" {
		t.Skip("jq is not installed")
	}
	const curl = `#!/usr/bin/env bash
[[ $(cat) == "Authorization: Bearer test-token" && $* != *test-token* ]] || exit 1
case ${!#} in */export) cat "$FAKE/body" ;; *) cat "$FAKE/status" ;; esac
`
	b, _, m, head := vaultJournalFixture(t)
	var archive bytes.Buffer
	receipt, err := b.export(t.Context(), m, head, head, 1<<20, &archive)
	if err != nil {
		t.Fatal(err)
	}
	fake := t.TempDir()
	status, _ := json.Marshal(map[string]any{"data": VaultSiteStatus{LastExport: &receipt}})
	if os.WriteFile(filepath.Join(fake, "curl"), []byte(curl), 0700) != nil || os.WriteFile(filepath.Join(fake, "status"), status, 0600) != nil {
		t.Fatal("fixture")
	}
	changed := bytes.Clone(archive.Bytes())
	changed[len(changed)/2] ^= 1
	for name, body := range map[string][]byte{"whole": archive.Bytes(), "cut off": archive.Bytes()[:archive.Len()-512], "changed": changed} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(fake, "body"), body, 0600); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(t.TempDir(), "copy")
			cmd := exec.CommandContext(t.Context(), "bash", "../../deploy/scripts/vault-export.sh",
				"https://portal.example.invalid/api/v1/admin/platform/installations/pi-1234abcd/vault", dir)
			cmd.Env = append(os.Environ(), "PATH="+fake+":"+os.Getenv("PATH"), "FAKE="+fake, "OPERATOR_TOKEN=test-token")
			out, err := cmd.CombinedOutput()
			if name != "whole" {
				if _, stat := os.Stat(dir); err == nil || !os.IsNotExist(stat) {
					t.Fatalf("kept a bad download: %s", out)
				}
				return
			}
			got, readErr := os.ReadFile(filepath.Join(dir, "export.tar"))
			raw, _ := os.ReadFile(filepath.Join(dir, "receipt.json"))
			var saved VaultExportReceipt
			if err != nil || readErr != nil || !bytes.Equal(got, body) || json.Unmarshal(raw, &saved) != nil || saved != receipt {
				t.Fatalf("no verified copy: %v: %s", err, out)
			}
		})
	}
}
