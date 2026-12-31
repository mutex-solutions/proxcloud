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

	// Internal identity evidence, not part of the version history API.
	ItemID           string    `json:"-"`
	CreatedAt        time.Time `json:"-"`
	HasOtherMetadata bool      `json:"-"`
}

// MatchesItem compares portal inventory against the identity stamped in Bao.
func (h History) MatchesItem(id string, createdAt time.Time) bool {
	return docID.MatchString(id) && !createdAt.IsZero() && h.ItemID == id && h.CreatedAt.Equal(createdAt)
}

type Version struct {
	Number    uint64 `json:"version"`
	Deleted   bool   `json:"deleted"`
	Destroyed bool   `json:"destroyed"`

	CreatedAt time.Time `json:"-"`
	DeletedAt time.Time `json:"-"`
}

type historyResponse struct {
	Data struct {
		Current        uint64            `json:"current_version"`
		CreatedAt      time.Time         `json:"created_time"`
		CustomMetadata map[string]string `json:"custom_metadata"`
		Versions       map[string]struct {
			CreatedAt time.Time `json:"created_time"`
			Deletion  *string   `json:"deletion_time"`
			Destroyed *bool     `json:"destroyed"`
		} `json:"versions"`
	} `json:"data"`
}

func (r historyResponse) history() (History, error) {
	d := r.Data
	if len(d.Versions) == 0 || len(d.Versions) > 10 || uint64(len(d.Versions)) > d.Current {
		return History{}, ErrUnavailable
	}
	id, stamped := d.CustomMetadata["pc_item"]
	if stamped && !docID.MatchString(id) {
		return History{}, ErrIdentity
	}
	h := History{Current: d.Current, ItemID: id, CreatedAt: d.CreatedAt, HasOtherMetadata: len(d.CustomMetadata) > 1 || (!stamped && len(d.CustomMetadata) != 0)}
	for i := range len(d.Versions) {
		n := d.Current - uint64(i)
		v := d.Versions[strconv.FormatUint(n, 10)]
		if v.Deletion == nil || v.Destroyed == nil {
			return History{}, ErrUnavailable
		}
		var deleted time.Time
		if *v.Deletion != "" {
			var err error
			if deleted, err = time.Parse(time.RFC3339Nano, *v.Deletion); err != nil {
				return History{}, ErrUnavailable
			}
		}
		h.Versions = append(h.Versions, Version{n, *v.Deletion != "", *v.Destroyed, v.CreatedAt, deleted})
	}
	return h, nil
}

// History reads retained version state and identity without reading any values.
// Only the retained version numbers and state flags are exposed in JSON.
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

// StampItem requires the service provisioner ACL. Call only for a verified
// new item under the project lock. Omit all CAS and retention settings.
func (n Namespace) StampItem(ctx context.Context, provisioner, path, id string) error {
	if !ValidPath(path) || !docID.MatchString(id) {
		return ErrInvalid
	}
	return n.client.call(ctx, http.MethodPost, "secret/metadata/"+path, n.path, provisioner,
		map[string]map[string]string{"custom_metadata": {"pc_item": id}}, nil)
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

// Destroy permanently removes one retained version of the identified item.
// The project lock must cover both reads and the mutation.
func (n Namespace) Destroy(ctx context.Context, token, path string, version uint64, id string, createdAt time.Time) error {
	if version == 0 || !ValidPath(path) || !docID.MatchString(id) || createdAt.IsZero() {
		return ErrInvalid
	}
	state := func() (bool, error) {
		h, err := n.History(ctx, token, path)
		if err != nil {
			return false, err
		}
		if !h.MatchesItem(id, createdAt) {
			return false, ErrIdentity
		}
		for _, v := range h.Versions {
			if v.Number == version {
				return v.Destroyed, nil
			}
		}
		return false, ErrConflict
	}
	if destroyed, err := state(); err != nil || destroyed {
		return err
	}
	if err := n.client.call(ctx, http.MethodPost, "secret/destroy/"+path, n.path, token, map[string][]uint64{"versions": {version}}, nil); err != nil {
		return err
	}
	destroyed, err := state()
	if err != nil {
		return err
	}
	if !destroyed {
		return ErrConflict
	}
	return nil
}

// ForgetItem needs the service provisioner, an existing journal receipt and
// the project lock. A confirmed absence makes reapplying that receipt safe.
func (n Namespace) ForgetItem(ctx context.Context, provisioner, path, id string, createdAt time.Time) error {
	if !ValidPath(path) || !docID.MatchString(id) || createdAt.IsZero() {
		return ErrInvalid
	}
	h, err := n.History(ctx, provisioner, path)
	if err == ErrNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if !h.MatchesItem(id, createdAt) {
		return ErrIdentity
	}
	if err := n.client.call(ctx, http.MethodDelete, "secret/metadata/"+path, n.path, provisioner, nil, nil); err != nil {
		return err
	}
	_, err = n.History(ctx, provisioner, path)
	if err == ErrNotFound {
		return nil
	}
	return ErrUnavailable
}
