package platformlife

import (
	"archive/tar"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type fakeJournal struct {
	*snapshotStoreFake
	rows         map[string][]byte
	loseResponse bool
}

func (j *fakeJournal) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.Contains(r.URL.Path, "/fence/") {
		return j.snapshotStoreFake.RoundTrip(r)
	}
	prefix := "/pc-vault-snapshots-" + cmp.Or(j.id, "pi-1234abcd") + "/fence/" + testVaultCluster + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) || r.URL.Host != "s3.example.invalid:9444" {
		j.t.Error("journal left the installation")
	}
	key := strings.TrimPrefix(r.URL.Path, prefix)
	resp := &http.Response{StatusCode: 200, Request: r, Header: make(http.Header)}
	resp.Header.Set("X-Amz-Version-Id", "nonempty-version")
	var data []byte
	switch r.Method {
	case "PUT":
		if r.Header.Get("If-None-Match") != "*" || !strings.Contains(r.Header.Get("Authorization"), "pc-vault-write-") {
			j.t.Error("unconditional append or wrong principal")
		}
		if j.rows[key] != nil {
			resp.StatusCode = 412
			data = []byte(`<Error><Code>PreconditionFailed</Code></Error>`)
			break
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || r.ContentLength != int64(len(body)) || len(body) > vaultJournalLimit {
			j.t.Error("bad journal body")
		}
		j.rows[key] = body
		if j.loseResponse {
			j.loseResponse = false
			return nil, errors.New("private diagnostic")
		}
	case "GET":
		if !strings.Contains(r.Header.Get("Authorization"), "pc-vault-read-") {
			j.t.Error("wrong journal reader")
		}
		data = j.rows[key]
		if data == nil {
			resp.StatusCode = 404
			data = []byte(`<Error><Code>NoSuchKey</Code></Error>`)
		}
	default:
		j.t.Error("unexpected journal operation")
		return nil, ErrVaultJournal
	}
	resp.ContentLength = int64(len(data))
	resp.Header.Set("Content-Length", strconv.Itoa(len(data)))
	resp.Body = io.NopCloser(bytes.NewReader(data))
	return resp, nil
}

func vaultJournalFixture(t *testing.T) (*VaultBackup, *fakeJournal, VaultSnapshot, VaultJournalHead) {
	t.Helper()
	b, store, m, _ := restoreFixture(t)
	j := &fakeJournal{snapshotStoreFake: store, rows: map[string][]byte{}}
	b.writer.Options().HTTPClient.(*http.Client).Transport = j
	b.reader.Options().HTTPClient.(*http.Client).Transport = j
	head, err := b.AppendFence(t.Context(), m.ClusterID, VaultJournalHead{}, VaultFenceEntry{Action: "genesis"})
	if err != nil || head.Sequence != 1 {
		t.Fatal("genesis failed", err)
	}
	return b, j, m, head
}

func deletionEntry() VaultFenceEntry {
	e, _ := ForgetReceipt(strings.Repeat("1", 24), "shop/db", strings.Repeat("2", 32), "2026-12-30T01:02:03.456Z")
	return e
}

func TestVaultJournalConditionalRecovery(t *testing.T) {
	b, j, m, first := vaultJournalFixture(t)
	ctx := t.Context()
	e := deletionEntry()
	j.loseResponse = true
	second, err := b.AppendFence(ctx, m.ClusterID, first, e)
	if err != nil || second.Sequence != 2 {
		t.Fatal("could not settle lost write", err)
	}
	if retry, err := b.AppendFence(ctx, m.ClusterID, first, e); err != nil || retry != second || len(j.rows) != 2 {
		t.Fatal("retry changed existing entry")
	}
	other := e
	other.SubjectID = strings.Repeat("3", 32)
	if _, err := b.AppendFence(ctx, m.ClusterID, first, other); err != ErrVaultJournal {
		t.Error("overwrote another decision")
	}
	if !e.MatchesDeletion(e.ProjectID, "shop/db", e.SubjectID, e.CreatedTime) || e.MatchesDeletion(e.ProjectID, "shop/db", other.SubjectID, e.CreatedTime) ||
		e.MatchesDeletion(e.ProjectID, "shop/db", e.SubjectID, "2026-12-31T01:02:03Z") || e.MatchesDeletion(e.ProjectID, "shop/other", e.SubjectID, e.CreatedTime) {
		t.Error("re-created secret was not quarantined")
	}
	visit := func(uint64, VaultFenceEntry) error { return nil }
	if err := b.WalkFence(ctx, m.ClusterID, first, visit); err != ErrVaultJournal {
		t.Error("accepted stale head")
	}
	if err := b.WalkFence(ctx, m.ClusterID, second, visit); err != nil {
		t.Fatal(err)
	}
	// A later check in one process starts at the head it verified before.
	third, err := b.AppendFence(ctx, m.ClusterID, second, other)
	if err != nil {
		t.Fatal(err)
	}
	var seen []uint64
	suffix := func(walked, prefix VaultJournalHead) error {
		seen = nil
		return b.walkFenceFrom(ctx, m.ClusterID, walked, third, prefix, func(n uint64, _ VaultFenceEntry) error { seen = append(seen, n); return nil })
	}
	if err := suffix(second, first); err != nil || !slices.Equal(seen, []uint64{3}) {
		t.Fatal("did not read just the new entries", seen, err)
	}
	if err := suffix(third, third); err != nil || len(seen) != 0 {
		t.Fatal("unchanged journal", seen, err)
	}
	if suffix(VaultJournalHead{2, third.SHA256}, first) == nil || suffix(second, VaultJournalHead{2, third.SHA256}) == nil || suffix(VaultJournalHead{4, third.SHA256}, first) == nil {
		t.Fatal("accepted another history before the new entries")
	}
	delete(j.rows, fmt.Sprintf("%020d.json", 3))
	if suffix(second, first) == nil {
		t.Fatal("accepted a missing new entry")
	}
	key := fmt.Sprintf("%020d.json", 2)
	j.rows[key] = bytes.ReplaceAll(j.rows[key], []byte(e.SubjectID), []byte(other.SubjectID))
	if err := b.WalkFence(ctx, m.ClusterID, second, visit); err != ErrVaultJournal {
		t.Error("accepted modified history")
	}
	delete(j.rows, fmt.Sprintf("%020d.json", 1))
	if err := b.WalkFence(ctx, m.ClusterID, second, visit); err != ErrVaultJournal {
		t.Error("accepted gap")
	}
}

func TestVaultExportSealedBundle(t *testing.T) {
	b, j, m, first := vaultJournalFixture(t)
	head, err := b.AppendFence(t.Context(), m.ClusterID, first, deletionEntry())
	if err != nil {
		t.Fatal(err)
	}
	var dst bytes.Buffer
	receipt, err := b.export(t.Context(), m, head, first, 1<<20, &dst)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(dst.Bytes())
	if receipt.Bytes != int64(dst.Len()) || receipt.SHA256 != hex.EncodeToString(sum[:]) || receipt.Journal != head || receipt.SnapshotVersion != m.Version {
		t.Error("bad export receipt")
	}
	tr := tar.NewReader(&dst)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil || h.Mode != 0600 {
			t.Fatal("unexpected export file")
		}
		names = append(names, h.Name)
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		switch h.Name {
		case "sealed.snap":
			if !bytes.Equal(data, j.buf.Bytes()) {
				t.Error("snapshot bytes changed")
			}
		case "manifest.json":
			var result vaultExportManifest
			if json.Unmarshal(data, &result) != nil || result.Snapshot != m || result.SnapshotJournal != first || result.Journal != head {
				t.Error("incomplete manifest")
			}
		default:
			if !bytes.Equal(data, j.rows[strings.TrimPrefix(h.Name, "journal/")]) {
				t.Error("changed journal entry")
			}
		}
	}
	if !slices.Equal(names, []string{"journal/00000000000000000001.json", "journal/00000000000000000002.json", "sealed.snap", "manifest.json"}) {
		t.Error("unexpected export contents")
	}
}

type interruptedExport struct{}

func (interruptedExport) Write([]byte) (int, error) { return 0, errors.New("private diagnostic") }

func TestVaultExportNoPartialReceipt(t *testing.T) {
	b, j, m, head := vaultJournalFixture(t)
	if r, err := b.export(t.Context(), m, head, head, 1<<20, interruptedExport{}); err != ErrVaultExport || r != (VaultExportReceipt{}) {
		t.Error("receipt on disconnect")
	}
	clear(j.rows)
	if r, err := b.export(t.Context(), m, head, head, 1<<20, io.Discard); err != ErrVaultExport || r != (VaultExportReceipt{}) {
		t.Error("receipt on missing journal")
	}
}
