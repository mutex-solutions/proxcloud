package s3meter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"golang.org/x/sys/unix"
)

// A source is a stable operator-defined sequence (not a pod name that can be
// reused). Publish bounded immutable segments by rename, starting at 1.
var sourcePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

const segmentLimit = 16 << 20
const lastSequence = 999999999999

type Checkpoint struct {
	Source   string `json:"source"`
	Sequence int64  `json:"sequence"`
	SHA256   string `json:"sha256"`
	ReplayResult
}

func (l *Ledger) checkpoint(ctx context.Context, source string) (Checkpoint, error) {
	c := Checkpoint{Source: source}
	err := l.db.Pool.QueryRow(ctx, `INSERT INTO s3_gateway_cursor(service_id,source) VALUES ($1,$2)
		ON CONFLICT (service_id,source) DO UPDATE SET source=EXCLUDED.source
		RETURNING seq,digest,inserted,duplicates,unattributed,skipped`, l.serviceID, source).Scan(&c.Sequence, &c.SHA256, &c.Inserted, &c.Duplicates, &c.Unattributed, &c.Skipped)
	return c, err
}

func (l *Ledger) advance(ctx context.Context, c Checkpoint) error {
	tag, err := l.db.Pool.Exec(ctx, `UPDATE s3_gateway_cursor SET seq=$3,digest=$4,inserted=$5,duplicates=$6,unattributed=$7,skipped=$8
		WHERE service_id=$1 AND source=$2 AND seq=$3::bigint-1`, l.serviceID, c.Source, c.Sequence, c.SHA256, c.Inserted, c.Duplicates, c.Unattributed, c.Skipped)
	if err == nil && tag.RowsAffected() != 1 {
		return errors.New("source checkpoint changed: use one collector per source")
	}
	return err
}

// Collect waits for the next complete segment. Event commits precede the
// sequence CAS; after any crash before CAS, replay the same segment from zero.
func (l *Ledger) Collect(ctx context.Context, source, dir string, emit func(Checkpoint) error) error {
	if !sourcePattern.MatchString(source) {
		return errors.New("invalid source identifier")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return errors.New("spool must be a trusted directory not writable by group or others")
	}
	c, err := l.checkpoint(ctx, source)
	if err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		next, ok, err := collectNext(ctx, dir, c, l.Replay, l.advance)
		if err != nil {
			return err
		}
		if ok {
			c = next
			if err := emit(c); err != nil {
				return err
			}
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func collectNext(ctx context.Context, dir string, previous Checkpoint, replay func(context.Context, io.Reader) (ReplayResult, error), advance func(context.Context, Checkpoint) error) (Checkpoint, bool, error) {
	if previous.Sequence < 0 || previous.Sequence >= lastSequence {
		return previous, false, errors.New("source sequence out of range")
	}
	seq := previous.Sequence + 1
	name := fmt.Sprintf("%012d.ndjson", seq)
	// Reject symlinks, FIFOs and devices without following or blocking on them.
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		// No skipping gaps. Detect later ready segments, including out-of-order delivery.
		entries, err := os.ReadDir(dir)
		if err != nil {
			return previous, false, err
		}
		for _, e := range entries {
			if len(e.Name()) == len(name) && segmentName.MatchString(e.Name()) && e.Name() > name {
				return previous, false, fmt.Errorf("missing segment %s before %s", name, e.Name())
			}
		}
		return previous, false, nil
	}
	if err != nil {
		return previous, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return previous, false, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Size() > segmentLimit {
		return previous, false, fmt.Errorf("segment %s must be a trusted regular file at most 16 MiB", name)
	}
	if info.Size() > 0 {
		var b [1]byte
		if _, err := f.ReadAt(b[:], info.Size()-1); err != nil {
			return previous, false, err
		}
		if b[0] != '\n' {
			return previous, false, fmt.Errorf("segment %s has an incomplete final line", name)
		}
	}
	h := sha256.New()
	r := &io.LimitedReader{R: f, N: info.Size() + 1}
	result, err := replay(ctx, io.TeeReader(r, h))
	if err != nil {
		return previous, false, fmt.Errorf("segment %s: %w", name, err)
	}
	if r.N != 1 {
		return previous, false, fmt.Errorf("segment %s changed during replay", name)
	}
	c := Checkpoint{Source: previous.Source, Sequence: seq, SHA256: hex.EncodeToString(h.Sum(nil)), ReplayResult: result}
	if err := advance(ctx, c); err != nil {
		return previous, false, err
	}
	return c, true, nil
}

var segmentName = regexp.MustCompile(`^[0-9]{12}\.ndjson$`)
