package vault

import (
	"context"
	"net/http"
	"slices"
	"strings"
)

// MatchInventory compares a complete, bounded metadata-only walk with the
// explicit project ledger. Secret/key labels stay in memory, never in metering
// evidence or errors. A partial, unsupported or contradictory reply proves
// nothing; the original inventory is never modified.
func (n Namespace) MatchInventory(ctx context.Context, provisioner string, expectedPaths, expectedKeys []string) error {
	return matchInventory(expectedPaths, expectedKeys, func(path string) ([]string, error) { return n.list(ctx, provisioner, path) })
}

func (n Namespace) list(ctx context.Context, provisioner, path string) ([]string, error) {
	var result struct {
		Data struct {
			Keys      []string `json:"keys"`
			Next      string   `json:"next"`
			NextToken string   `json:"next_token"`
			Truncated bool     `json:"truncated"`
		} `json:"data"`
	}
	err := n.client.call(ctx, http.MethodGet, path+"?list=true", n.path, provisioner, nil, &result)
	if err == ErrNotFound && (path == "secret/metadata" || path == "transit/keys") {
		return []string{}, nil // Client.call validates the exact empty Bao reply for these routes.
	}
	if err != nil || result.Data.Keys == nil || result.Data.Next != "" || result.Data.NextToken != "" || result.Data.Truncated {
		return nil, ErrUnavailable
	}
	return result.Data.Keys, nil
}

// Inventory reads the names in a restored namespace, which can differ from the
// ledger: metadata only, with room for a project's paths plus forgotten paths.
// An exhausted directory walk does not prove an inventory mismatch.
func (n Namespace) Inventory(ctx context.Context, provisioner string) (paths, keys []string, err error) {
	return walkInventory(func(path string) ([]string, error) { return n.list(ctx, provisioner, path) })
}

func walkInventory(list func(string) ([]string, error)) (paths, keys []string, err error) {
	const maxPaths = 200
	const maxDirs = 1 + maxPaths*(maxPathComponents-1)
	dirs := []string{""}
	for i := 0; i < len(dirs); i++ {
		names, err := list(strings.TrimSuffix("secret/metadata/"+dirs[i], "/"))
		if err != nil {
			return nil, nil, err
		}
		for _, name := range names {
			path := dirs[i] + name
			if dir, ok := strings.CutSuffix(path, "/"); ok && ValidPath(dir) {
				dirs = append(dirs, path)
			} else if ValidPath(path) {
				paths = append(paths, path)
			} else {
				return nil, nil, ErrIdentity
			}
		}
		if len(paths) > maxPaths {
			return nil, nil, ErrIdentity
		}
		if len(dirs) > maxDirs {
			return nil, nil, ErrUnavailable
		}
	}
	if keys, err = list("transit/keys"); err != nil {
		return nil, nil, err
	}
	if len(keys) > 10 || slices.ContainsFunc(keys, func(k string) bool { return !ValidKey(k) }) {
		return nil, nil, ErrIdentity
	}
	slices.Sort(paths)
	slices.Sort(keys)
	return paths, keys, nil
}

func matchInventory(paths, keys []string, list func(string) ([]string, error)) error {
	if len(paths) > 100 || len(keys) > 10 {
		return ErrIdentity
	}
	// Plan the exact directory reads from the trusted ledger. A foreign entry
	// aborts at its parent instead of traversing an arbitrarily large tree.
	dirs := map[string][]string{"": {}}
	for _, path := range paths {
		if !ValidPath(path) {
			return ErrIdentity
		}
		dir := ""
		components := strings.Split(path, "/")
		for i, part := range components {
			if i == len(components)-1 {
				dirs[dir] = append(dirs[dir], part)
				break
			}
			child := dir + part + "/"
			if _, exists := dirs[child]; !exists {
				dirs[dir] = append(dirs[dir], part+"/")
				dirs[child] = nil
			}
			dir = child
		}
	}
	// Room for the root and one folder for each of 100 paths. Wider hierarchies
	// remain unmetered rather than exceeding the maximum request budget under
	// the shared project lock.
	if len(dirs) > 101 {
		return ErrUnavailable
	}
	for _, k := range keys {
		if !ValidKey(k) {
			return ErrIdentity
		}
	}
	dirNames := make([]string, 0, len(dirs))
	for dir := range dirs {
		dirNames = append(dirNames, dir)
	}
	slices.Sort(dirNames)
	for _, dir := range dirNames {
		path := "secret/metadata"
		if dir != "" {
			path += "/" + strings.TrimSuffix(dir, "/")
		}
		if !matchesInventoryList(list, path, dirs[dir]) {
			return ErrIdentity
		}
	}
	if !matchesInventoryList(list, "transit/keys", slices.Clone(keys)) {
		return ErrIdentity
	}
	return nil
}

func matchesInventoryList(list func(string) ([]string, error), path string, want []string) bool {
	got, err := list(path)
	if err != nil || got == nil || len(got) != len(want) {
		return false
	}
	slices.Sort(got)
	slices.Sort(want)
	for i := 1; i < len(want); i++ {
		if want[i-1] == want[i] {
			return false
		}
	}
	return slices.Equal(got, want)
}
