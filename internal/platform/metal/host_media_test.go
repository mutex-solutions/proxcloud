package metal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	testMarker   = "# proxcloud-answer-v1 0123456789abcdef0123456789abcdef\n"
	testRootHash = "$2a$10$......................................................"
	testSSHKey   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f ops@example"
)

func testHostSite() HostSite {
	return HostSite{BaseURL: "http://192.0.2.10:3000", CIDR: "198.51.100.0/24", Gateway: "198.51.100.1", DNS: "192.0.2.53", Domain: "pve.example",
		Filesystem: "ext4", SSHKeys: []string{testSSHKey}, Mailto: "ops@example.com", Country: "de", Keyboard: "en-us", Timezone: "Europe/Berlin"}
}

func testHostInstall() HostInstall {
	return HostInstall{Node: "pve-4", Address: "198.51.100.14", MAC: "02:00:00:AB:00:01", Disk: "S5GXNX0T", RootHash: testRootHash}
}

func TestHostAnswer(t *testing.T) {
	for _, fs := range []string{"ext4", "xfs", "zfs"} {
		site := testHostSite()
		site.Filesystem = fs
		got, err := hostAnswer(site, testHostInstall(), testMarker)
		if err != nil || len(got) != hostAnswerSize {
			t.Fatalf("%s: %d bytes, %v", fs, len(got), err)
		}
		if again, _ := hostAnswer(site, testHostInstall(), testMarker); !bytes.Equal(got, again) {
			t.Errorf("%s: the same server got another answer", fs)
		}
		text := strings.TrimRight(string(got), "#\n") + "\n" // the padding
		file := "testdata/host_answer_" + fs + ".toml"
		if *update {
			if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if want, err := os.ReadFile(file); err != nil || string(want) != text {
			t.Errorf("%s:\n%s\n%v", fs, text, err)
		}
		if pad := strings.TrimPrefix(string(got), text); strings.Trim(pad, "#") != "\n" {
			t.Errorf("%s: the padding is not one comment line", fs)
		}
	}
}

func TestHostAnswerValues(t *testing.T) {
	site := testHostSite()
	site.SSHKeys = []string{testSSHKey + ` "on" C:\x`}
	got, err := hostAnswer(site, testHostInstall(), testMarker)
	if err != nil || !strings.Contains(string(got), `ops@example \"on\" C:\\x",`) {
		t.Errorf("quoted key: %v", err)
	}
	site.SSHKeys = nil
	for range 20 {
		site.SSHKeys = append(site.SSHKeys, testSSHKey)
	}
	if got, err = hostAnswer(site, testHostInstall(), testMarker); err != nil || len(got) != hostAnswerSize || strings.Count(string(got), testSSHKey) != 20 {
		t.Errorf("twenty keys: %d bytes, %v", len(got), err)
	}
	// Up to the last byte, and never cut.
	used := len(strings.TrimRight(string(got), "#\n")) + 1
	site.SSHKeys[0] += strings.Repeat("x", hostAnswerSize-used)
	if got, err = hostAnswer(site, testHostInstall(), testMarker); err != nil || len(got) != hostAnswerSize || got[hostAnswerSize-2] == '#' {
		t.Errorf("full: %d bytes, %v", len(got), err)
	}
	site.SSHKeys[0] += "x"
	if _, err = hostAnswer(site, testHostInstall(), testMarker); err == nil || !strings.Contains(err.Error(), "1 bytes too long") {
		t.Errorf("one byte too long: %v", err)
	}
	if _, err := NewHostMedia(site, "key"); !errors.Is(err, ErrInvalid) {
		t.Errorf("a site whose keys do not fit: %v", err)
	}

	for name, change := range map[string]func(*HostSite, *HostInstall, *string){
		"no serial":             func(_ *HostSite, in *HostInstall, _ *string) { in.Disk = "" },
		"no name":               func(_ *HostSite, in *HostInstall, _ *string) { in.Node = "" },
		"two labels":            func(_ *HostSite, in *HostInstall, _ *string) { in.Node = "pve.4" },
		"hyphen at the end":     func(_ *HostSite, in *HostInstall, _ *string) { in.Node = "pve-" },
		"digits alone":          func(_ *HostSite, in *HostInstall, _ *string) { in.Node = "1234" },
		"64 characters":         func(_ *HostSite, in *HostInstall, _ *string) { in.Node = strings.Repeat("n", 64) },
		"address elsewhere":     func(_ *HostSite, in *HostInstall, _ *string) { in.Address = "192.0.2.14" },
		"MAC":                   func(_ *HostSite, in *HostInstall, _ *string) { in.MAC = "02:00" },
		"no root hash":          func(_ *HostSite, in *HostInstall, _ *string) { in.RootHash = "" },
		"marker":                func(_ *HostSite, _ *HostInstall, m *string) { *m = "# proxcloud-answer-v1\n" },
		"newline in the site":   func(s *HostSite, _ *HostInstall, _ *string) { s.Mailto = "a@example.com\"\n[x]" },
		"newline in an SSH key": func(s *HostSite, _ *HostInstall, _ *string) { s.SSHKeys = []string{testSSHKey + "\n"} },
	} {
		site, in, marker := testHostSite(), testHostInstall(), testMarker
		change(&site, &in, &marker)
		if got, err := hostAnswer(site, in, marker); !errors.Is(err, ErrInvalid) || got != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, c := range "*?[]{}\\\"'\n\t\x00\x7f" {
		in := testHostInstall()
		in.Disk = "S5" + string(c) + "GX"
		if _, err := hostAnswer(testHostSite(), in, testMarker); !errors.Is(err, ErrInvalid) {
			t.Errorf("serial with %q: %v", c, err)
		}
	}
}

func TestRootHash(t *testing.T) {
	a, err := NewRootHash()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewRootHash()
	if _, err := bcrypt.Cost([]byte(a)); err != nil || a == b {
		t.Errorf("%q %q: %v", a, b, err)
	}
}

// image is an installer whose placeholder starts at each of the given offsets.
func image(size int, at ...int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i*7 + i>>8)
	}
	for _, o := range at {
		n := copy(b[o:], testMarker)
		for i := o + n; i < min(o+hostAnswerSize, size); i++ {
			b[i] = '#'
		}
	}
	return b
}

func testMedia(t *testing.T, content []byte) *HostMedia {
	t.Helper()
	site := testHostSite()
	site.ISO = filepath.Join(t.TempDir(), "proxmox.iso")
	if err := os.WriteFile(site.ISO, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	site.ISOSHA256 = hex.EncodeToString(sum[:])
	m, err := NewHostMedia(site, "platform-key")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// HostMediaForTest uses the same image and site fixtures for the machine job tests.
func HostMediaForTest(t *testing.T, marked bool) (*HostMedia, HostSite) {
	t.Helper()
	content := image(2*hostAnswerSize, 1024)
	if !marked {
		clear(content)
	}
	m := testMedia(t, content)
	return m, m.site
}

func TestHostMediaReady(t *testing.T) {
	const block = 1 << 20
	size := 2*block + 5*hostAnswerSize
	for name, tc := range map[string]struct {
		content []byte
		want    string
	}{
		"one":                      {image(size, 4096), ""},
		"at the start":             {image(size, 0), ""},
		"at the end":               {image(size, size-hostAnswerSize), ""},
		"small file":               {image(hostAnswerSize, 0), ""},
		"none":                     {image(size), "exactly one place"},
		"empty":                    {nil, "exactly one place"},
		"two":                      {image(size, 4096, 2*block), "exactly one place"},
		"end is cut":               {image(size, size-hostAnswerSize+1), "exactly one place"},
		"marker at the very end":   {image(size, size-hostMarkerLen), "exactly one place"},
		"half a marker at the end": {image(size, size-10), "exactly one place"},
	} {
		if err := testMedia(t, tc.content).Ready(t.Context()); (err == nil) != (tc.want == "") || err != nil && (!strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "run make server-media")) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Over the border of the read buffer, which moves by the kept bytes in each round.
	for _, border := range []int{block, 2*block - hostMarkerLen + 1} {
		for _, o := range []int{border - hostMarkerLen, border - hostMarkerLen + 1, border - hostMarkerLen + 2, border - 20, border - 1, border} {
			m := testMedia(t, image(size, o))
			if err := m.Ready(t.Context()); err != nil || m.good.at != int64(o) || m.good.marker != testMarker {
				t.Errorf("marker at %d: at %d, %v", o, m.good.at, err)
			}
		}
	}
}

func TestHostMediaChecksAgainAnotherFile(t *testing.T) {
	m := testMedia(t, image(3*hostAnswerSize, 100))
	if err := m.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	checked := m.good.file
	if err := m.Ready(t.Context()); err != nil || m.good.file != checked {
		t.Errorf("the same file was read twice: %v", err)
	}
	// One changed byte, the same size and time, under the same name.
	content := image(3*hostAnswerSize, 100)
	content[7]++
	other := m.site.ISO + ".new"
	if err := os.WriteFile(other, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(other, checked.ModTime(), checked.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, m.site.ISO); err != nil {
		t.Fatal(err)
	}
	if err := m.Ready(t.Context()); err == nil || !strings.Contains(err.Error(), "hosts.isoSHA256") {
		t.Errorf("replaced file: %v", err)
	}
	if _, err := m.Open(make([]byte, hostAnswerSize)); err == nil {
		t.Error("a file with the wrong SHA-256 is served")
	}
	// The right content again, as a new file with a later time.
	if err := os.WriteFile(m.site.ISO, image(3*hostAnswerSize, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(m.site.ISO, time.Time{}, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := m.Ready(t.Context()); err != nil {
		t.Errorf("repaired file: %v", err)
	}
	if err := os.Remove(m.site.ISO); err != nil {
		t.Fatal(err)
	}
	if err := m.Ready(t.Context()); err == nil || !strings.Contains(err.Error(), "run make server-media") {
		t.Errorf("no file: %v", err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	m = testMedia(t, image(3*hostAnswerSize, 100))
	if err := m.Ready(gone); !errors.Is(err, context.Canceled) {
		t.Errorf("the check goes on for a caller that left: %v", err)
	}
	if err := m.Ready(t.Context()); err != nil {
		t.Errorf("after a check that was cut off: %v", err)
	}
}

func TestHostMediaServesTheAnswer(t *testing.T) {
	const at = 5000
	content := image(3*hostAnswerSize, at)
	m := testMedia(t, content)
	for name, answer := range map[string][]byte{"short": make([]byte, hostAnswerSize-1), "long": make([]byte, hostAnswerSize+1), "none": nil} {
		if _, err := m.Open(answer); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s answer: %v", name, err)
		}
	}
	// Two servers at once, from the same file.
	var wg sync.WaitGroup
	for _, node := range []string{"pve-4", "pve-5"} {
		wg.Go(func() {
			in := testHostInstall()
			in.Node = node
			answer, err := m.Answer(t.Context(), in)
			if err != nil || !bytes.HasPrefix(answer, []byte(testMarker)) || !bytes.Contains(answer, []byte(`"`+node+`.pve.example"`)) {
				t.Errorf("%s: %v", node, err)
				return
			}
			want := bytes.Clone(content)
			copy(want[at:], answer)
			f, err := m.Open(answer)
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			// WriteTo of the file itself would go past the answer.
			if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s: the whole image differs: %v", node, err)
			}
			var copied bytes.Buffer
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				t.Error(err)
			}
			if _, err := io.Copy(&copied, f); err != nil || !bytes.Equal(copied.Bytes(), want) {
				t.Errorf("%s: the copied image differs: %v", node, err)
			}
			const end = at + hostAnswerSize
			for _, r := range [][2]int{{0, 10}, {at - 10, at}, {at - 10, at + 10}, {at, at + 1}, {at + 100, at + 900}, {end - 10, end + 10}, {end, end + 10}, {at - 1, end + 1}, {at, end}, {len(want) - 5, len(want)}} {
				q := httptest.NewRequest("GET", "/", nil)
				q.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", r[0], r[1]-1))
				w := httptest.NewRecorder()
				http.ServeContent(w, q, "", time.Time{}, f)
				if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), want[r[0]:r[1]]) {
					t.Errorf("%s: range %v: status %d, %d bytes", node, r, w.Code, w.Body.Len())
				}
			}
		})
	}
	wg.Wait()
	if disk, err := os.ReadFile(m.site.ISO); err != nil || !bytes.Equal(disk, content) {
		t.Errorf("the image on disk changed: %v", err)
	}
}

func TestHostMediaToken(t *testing.T) {
	if _, err := NewHostMedia(testHostSite(), ""); err == nil {
		t.Error("a token without a key")
	}
	m, err := NewHostMedia(testHostSite(), "platform-key")
	if err != nil {
		t.Fatal(err)
	}
	replica, _ := NewHostMedia(testHostSite(), "platform-key")
	token, ok := strings.CutPrefix(m.URL("machine-1", 3), "http://192.0.2.10:3000/api/v1/metal/iso/")
	token, iso := strings.CutSuffix(token, ".iso")
	if !ok || !iso || len(token) != 43 || !m.Match(token, "machine-1", 3) || !replica.Match(token, "machine-1", 3) {
		t.Fatalf("URL %s", m.URL("machine-1", 3))
	}
	rental, err := NewISO("http://192.0.2.10:3000", "https://api.example", "platform-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, _ := NewHostMedia(testHostSite(), "other-key")
	if m.Match(token, "machine-2", 3) || m.Match(token, "machine-1", 4) || m.Match(token, "machine-13", 0) || m.Match("", "machine-1", 3) ||
		otherKey.Match(token, "machine-1", 3) || m.Match(rental.token("media", "3"), "media", 3) || m.Match(rental.token("machine-1", "3"), "machine-1", 3) {
		t.Error("the token opens another installation")
	}
}
