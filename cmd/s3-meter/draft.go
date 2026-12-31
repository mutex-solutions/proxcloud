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

// Only capture-owners connects to the primary. The two exports and draft
// consume private, independently retained files and cannot sign or seal.
func archiveCommand(ctx context.Context, command string, args []string, out io.Writer) error {
	f := flag.NewFlagSet(command, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	provider := f.String("provider", "", "")
	month := f.String("month", "", "")
	dest := f.String("out", "", "")
	var source, usage string
	var names []string
	switch command {
	case "draft":
		names = []string{"counters", "owners"}
	case "export-counters":
		f.StringVar(&source, "source", "", "")
		usage = " -source NAME"
		names = []string{"requests", "deliveries"}
	case "export-owners":
		names = []string{"counters", "before", "after"}
	case "capture-owners":
		if os.Getenv("PROXCLOUD_BILLING_PROVIDER") != "native" {
			return errors.New("capture-owners requires an explicit native billing provider")
		}
	}
	paths := make([]string, len(names))
	for i, name := range names {
		f.StringVar(&paths[i], name, "", "")
		usage += " -" + name + " FILE"
	}
	badArgs := errors.New("usage: s3-meter " + command + " -provider ID -month YYYY-MM" + usage + " -out NEW_FILE")
	if err := f.Parse(args); err != nil || f.NArg() != 0 || *provider == "" || *month == "" || *dest == "" || (command == "export-counters" && source == "") {
		return badArgs
	}
	files := make([]*os.File, len(paths))
	stats := make([]os.FileInfo, len(paths))
	for i, path := range paths {
		if path == "" {
			return badArgs
		}
		file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer file.Close()
		st, err := file.Stat()
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 32<<20 {
			return errors.New("archives must be private regular files of at most 32 MiB")
		}
		for _, other := range stats[:i] {
			if os.SameFile(st, other) {
				return errors.New("archives must be different files")
			}
		}
		files[i], stats[i] = file, st
	}
	dir := filepath.Dir(*dest)
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return errors.New("output requires an operator-private directory")
	}
	tmp, err := os.CreateTemp(dir, ".s3-draft-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	now := time.Now().UTC()
	limit := int64(32 << 20)
	type matchReport struct {
		Count    int  `json:"matchedEvents"`
		Complete bool `json:"complete"`
	}
	var report any
	switch command {
	case "capture-owners":
		db, err := openPrimary(ctx)
		if err != nil {
			return err
		}
		defer db.Close(ctx)
		l, err := s3meter.ForProvider(ctx, db, *provider)
		if err != nil {
			return err
		}
		observed, err := l.CaptureOwners(ctx, *month, tmp)
		if err != nil {
			return err
		}
		report = map[string]any{"observedAt": observed, "complete": false}
	case "export-counters":
		report, err = s3meter.ExportCounters(ctx, *provider, *month, source, now, files[0], files[1], tmp)
	case "export-owners":
		var count int
		count, err = s3meter.ExportOwners(ctx, *provider, *month, now, files[0], files[1], files[2], tmp)
		report = matchReport{Count: count}
	case "draft":
		e, err := s3meter.DraftMonth(ctx, *provider, *month, now, files[0], files[1])
		if err != nil {
			return err
		}
		if err := json.NewEncoder(tmp).Encode(e); err != nil {
			return err
		}
		limit -= 1024 // Leave space for the signatures and envelope.
		report = matchReport{Count: len(e.Events)}
	}
	if err != nil {
		return err
	}
	for i, file := range files {
		s, err := file.Stat()
		if err != nil {
			return err
		}
		if s.Size() != stats[i].Size() || !s.ModTime().Equal(stats[i].ModTime()) {
			return errors.New("archive changed while reading")
		}
	}
	if st, err := tmp.Stat(); err != nil {
		return err
	} else if st.Size() > limit {
		return errors.New("output exceeds archive size limit")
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
	return json.NewEncoder(out).Encode(report)
}
