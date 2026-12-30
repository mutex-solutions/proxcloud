package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"golang.org/x/sys/unix"
)

// draft opens local operator files only. It never opens a DB, signs, marks a
// period complete or overwrites an earlier draft. Publish atomically via link.
func draft(ctx context.Context, args []string, out io.Writer) error {
	f := flag.NewFlagSet("draft", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	provider := f.String("provider", "", "")
	month := f.String("month", "", "")
	counter := f.String("counters", "", "")
	owner := f.String("owners", "", "")
	dest := f.String("out", "", "")
	if err := f.Parse(args); err != nil || f.NArg() != 0 || *provider == "" || *month == "" || *counter == "" || *owner == "" || *dest == "" {
		return errors.New("usage: s3-meter draft -provider ID -month YYYY-MM -counters FILE -owners FILE -out NEW_FILE")
	}
	open := func(path string) (*os.File, os.FileInfo, error) {
		file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return nil, nil, err
		}
		st, err := file.Stat()
		if err != nil {
			file.Close()
			return nil, nil, err
		}
		if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 32<<20 {
			file.Close()
			return nil, nil, errors.New("archives must be private regular files of at most 32 MiB")
		}
		return file, st, nil
	}
	cf, cs, err := open(*counter)
	if err != nil {
		return err
	}
	defer cf.Close()
	of, ownerStat, err := open(*owner)
	if err != nil {
		return err
	}
	defer of.Close()
	if os.SameFile(cs, ownerStat) {
		return errors.New("archives must be different files")
	}
	dir := filepath.Dir(*dest)
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return errors.New("output requires an operator-private directory")
	}
	e, err := s3meter.DraftMonth(ctx, *provider, *month, time.Now().UTC(), cf, of)
	if err != nil {
		return err
	}
	for _, v := range []struct {
		f *os.File
		s os.FileInfo
	}{{cf, cs}, {of, ownerStat}} {
		s, err := v.f.Stat()
		if err != nil {
			return err
		}
		if s.Size() != v.s.Size() || !s.ModTime().Equal(v.s.ModTime()) {
			return errors.New("archive changed while reading")
		}
	}
	tmp, err := os.CreateTemp(dir, ".s3-draft-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := json.NewEncoder(tmp).Encode(e); err != nil {
		return err
	}
	// Leave space for the two signatures and their envelope in the seal reader.
	if st, err := tmp.Stat(); err != nil {
		return err
	} else if st.Size() > (32<<20)-1024 {
		return errors.New("draft exceeds the signed envelope size limit")
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), *dest); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		Count    int  `json:"matchedEvents"`
		Complete bool `json:"complete"`
	}{len(e.Events), false})
}
