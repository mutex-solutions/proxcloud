package s3meter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

var archiveName = regexp.MustCompile(`^([0-9]{12})-([0-9]{19})-([0-9]{19})-([A-Za-z0-9._-]+)\.ndjson$`)

// Publish turns kcat's JSON export of one dedicated Kafka partition into
// collector segments. Archive names are the checkpoint: first record through
// next offset (exclusive). The original payloads are never re-encoded.
// A nil input only recovers the latest segment and returns the resume offset.
func Publish(ctx context.Context, topic, archive, spool string, in io.Reader) (next int64, err error) {
	if !sourcePattern.MatchString(topic) {
		return 0, errors.New("invalid meter topic")
	}
	var archiveInfo os.FileInfo
	for _, dir := range []string{archive, spool} {
		info, err := os.Lstat(dir)
		if err != nil {
			return 0, err
		}
		if !info.IsDir() || info.Mode().Perm()&0077 != 0 || (archiveInfo != nil && os.SameFile(archiveInfo, info)) {
			return 0, errors.New("publisher requires two distinct operator-private directories")
		}
		archiveInfo = info
	}
	a, err := os.Open(archive)
	if err != nil {
		return 0, err
	}
	defer a.Close()
	if err := unix.Flock(int(a.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return 0, fmt.Errorf("lock publisher archive: %w", err)
	}
	s, err := os.Open(spool)
	if err != nil {
		return 0, err
	}
	defer s.Close()

	// Re-link only the newest archive: older acknowledged segments may have
	// been retired, and an older missing pending segment must remain visible.
	link := func(name string, seq int64) error {
		from := filepath.Join(archive, name)
		to := filepath.Join(spool, fmt.Sprintf("%012d.ndjson", seq))
		info, err := os.Lstat(from)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0400 || info.Size() == 0 || info.Size() > segmentLimit {
			return errors.New("unsafe publisher archive segment")
		}
		if err := os.Link(from, to); err != nil {
			if old, statErr := os.Lstat(to); statErr != nil || !os.SameFile(info, old) {
				return err
			}
		}
		return s.Sync()
	}
	// ponytail: scan archive names; index them only if history makes restart slow.
	files, err := os.ReadDir(archive)
	if err != nil {
		return 0, err
	}
	var seq int64
	var last string
	for _, f := range files {
		if strings.HasPrefix(f.Name(), ".s3-publish-") {
			continue // uncommitted temporary left by an interrupted publisher
		}
		m := archiveName.FindStringSubmatch(f.Name())
		if m == nil || m[4] != topic || m[1] != fmt.Sprintf("%012d", seq+1) || m[2] != fmt.Sprintf("%019d", next) {
			return next, errors.New("unexpected file, wrong topic or gap in publisher archive")
		}
		end, err := strconv.ParseInt(m[3], 10, 64)
		if err != nil || end <= next {
			return next, errors.New("invalid publisher archive offset")
		}
		seq, next, last = seq+1, end, f.Name()
	}
	ready, err := os.ReadDir(spool)
	if err != nil {
		return next, err
	}
	for _, f := range ready {
		if segmentName.MatchString(f.Name()) && f.Name() > fmt.Sprintf("%012d.ndjson", seq) {
			return next, errors.New("spool is ahead of the publisher archive; restore the archive before resuming")
		}
	}
	if last != "" {
		// A crash after linking the archive but before syncing its directory
		// must not let a collector see a segment ahead of the durable cursor.
		if err := a.Sync(); err != nil {
			return next, err
		}
		if err := link(last, seq); err != nil {
			return next, err
		}
	}
	if in == nil {
		return next, nil
	}

	var data bytes.Buffer
	offset := next
	flush := func() error {
		if data.Len() == 0 {
			return nil
		}
		if seq >= lastSequence {
			return errors.New("publisher sequence exhausted")
		}
		name := fmt.Sprintf("%012d-%019d-%019d-%s.ndjson", seq+1, next, offset, topic)
		if err := archiveSegment(a, name, data.Bytes()); err != nil {
			return err
		}
		if err := link(name, seq+1); err != nil {
			return err
		}
		seq, next = seq+1, offset
		data.Reset()
		return nil
	}
	r := bufio.NewReaderSize(in, 512<<10) // allows the JSON envelope's escaping overhead
	for {
		if err := ctx.Err(); err != nil {
			return next, err
		}
		line, err := r.ReadSlice('\n')
		if errors.Is(err, io.EOF) && len(line) == 0 {
			err := flush()
			return next, err
		}
		if err != nil {
			return next, errors.New("incomplete or oversized broker export row")
		}
		var row struct {
			Topic     string `json:"topic"`
			Partition *int   `json:"partition"`
			Offset    *int64 `json:"offset"`
			Payload   string `json:"payload"`
		}
		if json.Unmarshal(line, &row) != nil || row.Topic != topic || row.Partition == nil || *row.Partition != 0 || row.Offset == nil {
			return next, errors.New("invalid row for the selected meter topic and partition")
		}
		if *row.Offset != offset || offset == math.MaxInt64 {
			return next, fmt.Errorf("meter offset gap: expected %d, got %d", offset, *row.Offset)
		}
		if len(row.Payload) >= 64<<10-1 || !strings.HasPrefix(row.Payload, `{"record":"s3_usage",`) || strings.ContainsAny(row.Payload, "\r\n") || !json.Valid([]byte(row.Payload)) {
			return next, fmt.Errorf("invalid metering payload at offset %d", offset)
		}
		if data.Len()+len(row.Payload)+1 > segmentLimit {
			if err := flush(); err != nil {
				return next, err
			}
		}
		data.WriteString(row.Payload)
		data.WriteByte('\n')
		offset++
	}
}

func archiveSegment(dir *os.File, name string, data []byte) error {
	f, err := os.CreateTemp(dir.Name(), ".s3-publish-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chmod(0400); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Link(f.Name(), filepath.Join(dir.Name(), name)); err != nil {
		return err
	}
	return dir.Sync()
}
