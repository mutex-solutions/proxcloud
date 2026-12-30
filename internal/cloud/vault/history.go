package vault

import (
	"context"
	"net/http"
	"strconv"
	"time"
)

type History struct {
	Current  uint64    `json:"currentVersion"`
	Versions []Version `json:"versions"`
}

type Version struct {
	Number    uint64 `json:"version"`
	Deleted   bool   `json:"deleted"`
	Destroyed bool   `json:"destroyed"`
}

type historyResponse struct {
	Data struct {
		Current  uint64 `json:"current_version"`
		Versions map[string]struct {
			Deletion  *string `json:"deletion_time"`
			Destroyed *bool   `json:"destroyed"`
		} `json:"versions"`
	} `json:"data"`
}

func (r historyResponse) history() (History, error) {
	d := r.Data
	if len(d.Versions) == 0 || len(d.Versions) > 10 || uint64(len(d.Versions)) > d.Current {
		return History{}, ErrUnavailable
	}
	h := History{Current: d.Current}
	for i := range len(d.Versions) {
		n := d.Current - uint64(i)
		v := d.Versions[strconv.FormatUint(n, 10)]
		if v.Deletion == nil || v.Destroyed == nil {
			return History{}, ErrUnavailable
		}
		if *v.Deletion != "" {
			if _, err := time.Parse(time.RFC3339Nano, *v.Deletion); err != nil {
				return History{}, ErrUnavailable
			}
		}
		h.Versions = append(h.Versions, Version{n, *v.Deletion != "", *v.Destroyed})
	}
	return h, nil
}

// History returns only the retained version numbers and state flags. Never
// forward custom metadata or accept a caller-controlled metadata write.
func (n Namespace) History(ctx context.Context, token, path string) (History, error) {
	if !ValidPath(path) {
		return History{}, ErrInvalid
	}
	var r historyResponse
	if err := n.client.call(ctx, http.MethodGet, "secret/metadata/"+path, n.path, token, nil, &r); err != nil {
		return History{}, err
	}
	return r.history()
}

// SetDeleted changes exactly one retained version. Destroyed or evicted
// versions cannot be recovered. Verify the result without a value read.
func (n Namespace) SetDeleted(ctx context.Context, token, path string, version uint64, deleted bool) error {
	if version == 0 || !ValidPath(path) {
		return ErrInvalid
	}
	endpoint := "secret/undelete/"
	if deleted {
		endpoint = "secret/delete/"
	}
	if err := n.client.call(ctx, http.MethodPost, endpoint+path, n.path, token, map[string][]uint64{"versions": {version}}, nil); err != nil {
		return err
	}
	h, err := n.History(ctx, token, path)
	if err != nil {
		return err
	}
	for _, v := range h.Versions {
		if v.Number == version && !v.Destroyed && v.Deleted == deleted {
			return nil
		}
	}
	return ErrConflict
}
