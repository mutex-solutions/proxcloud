package githubapp

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io/fs"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Git hashes the object header as well as the raw file bytes.
func blobID(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return fmt.Sprintf("%x", h.Sum(nil))
}

type gitEntry struct{ Path, Mode, Type, SHA string }

type checkedTree struct {
	base    string
	blobs   map[string][]byte
	entries []map[string]any
}

func (f DraftFile) modeOnly() bool {
	return f.OldID == "" && f.NewID == "" && (f.OldMode == "100644" && f.NewMode == "100755" || f.OldMode == "100755" && f.NewMode == "100644")
}

func validSide(mode, id string) bool {
	if mode == "" {
		return id == "" || id == "0000000000000000000000000000000000000000"
	}
	return (mode == "100644" || mode == "100755") && commitID.MatchString(id)
}

func foldedName(s string) string { return cases.Fold().String(norm.NFC.String(s)) }

// Index the needed names in each directory. A trailing slash distinguishes a
// shared parent from a file; a second spelling of either is ambiguous.
func draftPaths(files []DraftFile) (map[string]map[string]string, error) {
	paths := make(map[string]map[string]string)
	for _, f := range files {
		if f.Path == "." || !fs.ValidPath(f.Path) || len(f.Path) > 1024 || strings.Contains(f.Path, `\`) || strings.IndexFunc(f.Path, unicode.IsControl) >= 0 ||
			!f.modeOnly() && (!validSide(f.OldMode, f.OldID) || !validSide(f.NewMode, f.NewID)) ||
			f.OldMode == "" && f.NewMode == "" || f.NewMode != "" && f.Apply == nil {
			return nil, ErrBaseDiffers
		}
		dir := ""
		for part := range strings.SplitAfterSeq(f.Path, "/") {
			if paths[dir] == nil {
				paths[dir] = make(map[string]string)
			}
			key := foldedName(strings.TrimSuffix(part, "/"))
			if old, seen := paths[dir][key]; key == ".git" || seen && (old != part || !strings.HasSuffix(part, "/")) {
				return nil, ErrBaseDiffers
			}
			paths[dir][key] = part
			dir = f.Path[:len(dir)+len(part)]
		}
	}
	return paths, nil
}

// Keep just the relevant entries from each non-recursive tree. Never fetch a
// blob from an unverified ID supplied by the patch.
func (a *Access) checkTree(ctx context.Context, d Draft) (checkedTree, error) {
	paths, err := draftPaths(d.Files)
	if err != nil {
		return checkedTree{}, err
	}
	var base struct {
		SHA  string
		Tree struct{ SHA string }
	}
	_, err = a.do(ctx, "/git/commits/"+d.BaseSHA, request{}, &base)
	if isStatus(err, 404) || isStatus(err, 422) {
		return checkedTree{}, ErrBaseDiffers
	}
	if err != nil {
		return checkedTree{}, err
	}
	if base.SHA != d.BaseSHA || !commitID.MatchString(base.Tree.SHA) {
		return checkedTree{}, ErrResponse
	}
	entries := make(map[string]gitEntry)
	dirs := []gitEntry{{SHA: base.Tree.SHA}}
	for i := 0; i < len(dirs); i++ {
		if i >= 400 {
			return checkedTree{}, ErrIncomplete
		}
		dir, id := dirs[i].Path, dirs[i].SHA
		var tree struct {
			SHA       string
			Truncated bool
			Tree      []gitEntry
		}
		if _, err := a.do(ctx, "/git/trees/"+id, request{}, &tree); err != nil {
			return checkedTree{}, err
		}
		if tree.Truncated {
			return checkedTree{}, ErrIncomplete
		}
		if tree.SHA != id || tree.Tree == nil {
			return checkedTree{}, ErrResponse
		}
		// A differently cased sibling blocks a new name, not an exact match.
		conflicts := make(map[string]bool)
		for _, e := range tree.Tree {
			if e.Path == "" || strings.Contains(e.Path, "/") {
				return checkedTree{}, ErrResponse
			}
			want, needed := paths[dir][foldedName(e.Path)]
			if !needed {
				continue
			}
			path := dir + e.Path
			if !commitID.MatchString(e.SHA) || entries[path].SHA != "" {
				return checkedTree{}, ErrResponse
			}
			name, parent := strings.CutSuffix(want, "/")
			if name != e.Path {
				conflicts[name] = true
				continue
			}
			if parent {
				if e.Type != "tree" || e.Mode != "040000" {
					return checkedTree{}, ErrBaseDiffers
				}
				dirs = append(dirs, gitEntry{Path: dir + want, SHA: e.SHA})
			}
			entries[path] = e
		}
		for name := range conflicts {
			if _, exact := entries[dir+name]; !exact {
				return checkedTree{}, ErrBaseDiffers
			}
		}
	}

	change := checkedTree{base: base.Tree.SHA, blobs: make(map[string][]byte)}
	remaining := 64 << 20 // Full files, including unchanged bytes outside the reviewed hunks.
	for _, f := range d.Files {
		e, exists := entries[f.Path]
		modeOnly := f.modeOnly()
		if modeOnly { // git omits the index line. Both sides must be the very same base blob.
			f.OldID, f.NewID = e.SHA, e.SHA
		}
		if exists != (f.OldMode != "") || exists && (e.Type != "blob" || e.Mode != f.OldMode || e.SHA != f.OldID) {
			return checkedTree{}, ErrBaseDiffers
		}
		var old []byte
		if exists {
			var raw string
			if _, err := a.do(ctx, "/git/blobs/"+e.SHA, request{accept: "application/vnd.github.raw+json"}, &raw); err != nil {
				return checkedTree{}, err
			}
			old = []byte(raw)
			if blobID(old) != f.OldID {
				return checkedTree{}, ErrBaseDiffers
			}
		}
		if f.Apply != nil {
			data, err := f.Apply(old)
			if err != nil || len(data) > maxResponse || f.NewMode == "" && data != nil || f.NewMode != "" && blobID(data) != f.NewID {
				return checkedTree{}, ErrBaseDiffers
			}
			if _, seen := change.blobs[f.NewID]; !seen && f.NewMode != "" && !modeOnly {
				remaining -= len(data)
				if remaining < 0 {
					return checkedTree{}, ErrIncomplete
				}
				change.blobs[f.NewID] = data
			}
		}
		entry := map[string]any{"path": f.Path, "type": "blob", "mode": f.NewMode, "sha": f.NewID}
		if f.NewMode == "" {
			entry["mode"], entry["sha"] = f.OldMode, nil
		}
		change.entries = append(change.entries, entry)
	}
	return change, nil
}

func (a *repositoryAccess) createCommit(ctx context.Context, d Draft, change checkedTree) (string, error) {
	for id, data := range change.blobs {
		body := map[string]string{"encoding": "base64", "content": base64.StdEncoding.EncodeToString(data)}
		var blob struct{ SHA string }
		if err := a.post(ctx, "/git/blobs", body, &blob); err != nil {
			return "", err
		}
		if blob.SHA != id {
			return "", ErrResponse
		}
	}
	var tree, commit struct{ SHA string }
	if err := a.post(ctx, "/git/trees", map[string]any{"base_tree": change.base, "tree": change.entries}, &tree); err != nil {
		return "", err
	}
	if !commitID.MatchString(tree.SHA) {
		return "", ErrResponse
	}
	person := map[string]string{"name": d.AuthorName, "email": d.AuthorEmail, "date": d.At.UTC().Format(time.RFC3339)}
	body := map[string]any{"message": d.Message, "tree": tree.SHA, "parents": []string{d.BaseSHA}, "author": person, "committer": person}
	if err := a.post(ctx, "/git/commits", body, &commit); err != nil {
		return "", err
	}
	if !commitID.MatchString(commit.SHA) {
		return "", ErrResponse
	}
	return commit.SHA, nil
}
