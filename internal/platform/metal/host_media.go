package metal

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// HostMedia is the prepared Proxmox installer of the site. It is one file for all servers: the answer file in it is a
// placeholder, and who reads the image for a server gets that server's answer in its place.
type HostMedia struct {
	site HostSite
	key  []byte
	busy chan struct{} // held while the file is checked, and for what follows
	good hostImage
}

// hostImage is a checked file.
type hostImage struct {
	file   os.FileInfo
	marker string // first line of the placeholder
	at     int64  // where the placeholder starts
}

func (i hostImage) is(file os.FileInfo) bool {
	return i.file != nil && os.SameFile(i.file, file) && i.file.Size() == file.Size() && i.file.ModTime().Equal(file.ModTime())
}

func NewHostMedia(site HostSite, platformKey string) (*HostMedia, error) {
	if platformKey == "" {
		return nil, errors.New("the installation of new Proxmox servers needs an encryption key")
	}
	// The longest answer: a site whose keys do not fit must not find out in the middle of an installation.
	if _, err := hostAnswer(site, HostInstall{Node: strings.Repeat("n", 63), Address: site.Gateway, MAC: "02:00:00:00:00:01", Disk: strings.Repeat("0", 128),
		RootHash: "$2a$10$" + strings.Repeat(".", 53)}, "# proxcloud-answer-v1 "+strings.Repeat("0", 32)+"\n"); err != nil {
		return nil, err
	}
	return &HostMedia{site: site, key: urlKey(platformKey, "proxcloud/metal-host-iso/v1"), busy: make(chan struct{}, 1)}, nil
}

// Ready checks the image: its SHA-256 and that it has exactly one placeholder. That reads the whole file, once.
func (m *HostMedia) Ready(ctx context.Context) error {
	f, _, err := m.open(ctx)
	if err != nil {
		return err
	}
	return f.Close()
}

// Answer is the answer file of one server, for Open.
func (m *HostMedia) Answer(ctx context.Context, in HostInstall) ([]byte, error) {
	f, image, err := m.open(ctx)
	if err != nil {
		return nil, err
	}
	f.Close()
	return hostAnswer(m.site, in, image.marker)
}

// Open is the image with the answer in it. A check that it has to start goes on when its reader leaves: the next one
// needs it too.
func (m *HostMedia) Open(answer []byte) (io.ReadSeekCloser, error) {
	if len(answer) != hostAnswerSize {
		return nil, fmt.Errorf("%w: an answer file of %d bytes", ErrInvalid, len(answer))
	}
	f, image, err := m.open(context.Background())
	if err != nil {
		return nil, err
	}
	return hostReader{io.NewSectionReader(answered{f, image.at, answer}, 0, image.file.Size()), f}, nil
}

// URL is where the engine gets the image for one installation. It ends like a file name, as mediaURL.
func (m *HostMedia) URL(machineID string, generation int64) string {
	return m.site.BaseURL + isoPath + m.token(machineID, generation) + ".iso"
}

// Match: the token, without ".iso", is the one of this installation.
func (m *HostMedia) Match(token, machineID string, generation int64) bool {
	return hmac.Equal([]byte(token), []byte(m.token(machineID, generation)))
}

func (m *HostMedia) token(machineID string, generation int64) string {
	return urlToken(m.key, machineID, strconv.FormatInt(generation, 10))
}

// open answers the open file that was checked, not only its name: make server-media may put another one there.
func (m *HostMedia) open(ctx context.Context) (_ *os.File, _ hostImage, err error) {
	select {
	case m.busy <- struct{}{}:
		defer func() { <-m.busy }()
	case <-ctx.Done():
		return nil, hostImage{}, ctx.Err()
	}
	f, err := os.Open(m.site.ISO)
	if err != nil {
		return nil, hostImage{}, fmt.Errorf("the install image cannot be read: run make server-media: %w", err)
	}
	defer func() {
		if err != nil {
			f.Close()
		}
	}()
	before, err := f.Stat()
	if err != nil {
		return nil, hostImage{}, err
	}
	if !before.Mode().IsRegular() {
		return nil, hostImage{}, fmt.Errorf("the install image %s is not a file: run make server-media", m.site.ISO)
	}
	if m.good.is(before) {
		return f, m.good, nil
	}
	sum, marker, starts, err := scanHostImage(ctx, f)
	if err != nil {
		return nil, hostImage{}, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, hostImage{}, err
	}
	image := hostImage{file: after, marker: marker}
	switch {
	case !image.is(before):
		return nil, hostImage{}, fmt.Errorf("the install image %s changed while it was read: try again", m.site.ISO)
	case sum != m.site.ISOSHA256:
		return nil, hostImage{}, fmt.Errorf("the install image %s has the SHA-256 %s and not hosts.isoSHA256 of the site file: run make server-media and set the value that it prints", m.site.ISO, sum)
	case len(starts) != 1 || starts[0]+hostAnswerSize > after.Size():
		return nil, hostImage{}, fmt.Errorf("the install image %s does not have exactly one place for the answer file: run make server-media", m.site.ISO)
	}
	image.at = starts[0]
	m.good = image
	return f, image, nil
}

// scanHostImage reads the file once, for its SHA-256 and every start of a placeholder.
func scanHostImage(ctx context.Context, f io.Reader) (sum, marker string, starts []int64, err error) {
	h := sha256.New()
	buf := make([]byte, 1<<20)
	var at int64 // of buf in the file
	kept := 0    // bytes of the last round, one less than a marker has: it may lie over the border
	for {
		if err := ctx.Err(); err != nil {
			return "", "", nil, err
		}
		n, err := io.ReadFull(f, buf[kept:])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return "", "", nil, fmt.Errorf("the install image cannot be read: %w", err)
		}
		h.Write(buf[kept : kept+n])
		data := buf[:kept+n]
		for _, i := range hostMarker.FindAllIndex(data, -1) {
			marker = string(data[i[0]:i[1]])
			starts = append(starts, at+int64(i[0]))
		}
		if err != nil {
			return hex.EncodeToString(h.Sum(nil)), marker, starts, nil
		}
		kept = hostMarkerLen - 1
		at += int64(len(data) - kept)
		copy(buf, data[len(data)-kept:])
	}
}

// answered is the image with the answer over the placeholder.
type answered struct {
	io.ReaderAt
	at     int64
	answer []byte
}

func (a answered) ReadAt(p []byte, off int64) (int, error) {
	n, err := a.ReaderAt.ReadAt(p, off)
	from, to := max(off, a.at), min(off+int64(n), a.at+int64(len(a.answer)))
	if from < to {
		copy(p[from-off:to-off], a.answer[from-a.at:])
	}
	return n, err
}

type hostReader struct {
	*io.SectionReader
	io.Closer
}
