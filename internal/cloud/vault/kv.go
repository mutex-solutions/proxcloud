package vault

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var segment = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$`)

const maxPathComponents = 8

// ValidPath is shared by KV and grant generation. No escaping, normalization,
// policy wildcards or unbounded directory walks.
func ValidPath(path string) bool {
	if len(path) > 256 || strings.Count(path, "/") >= maxPathComponents {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if !segment.MatchString(part) {
			return false
		}
	}
	return true
}

// ListKV checks the workload token on a named directory's metadata endpoint.
func (n Namespace) ListKV(ctx context.Context, token, dir string) ([]string, error) {
	if n.path == "" || !ValidPath(dir) {
		return nil, ErrInvalid
	}
	var list struct{ Data struct{ Keys []string } }
	if err := n.client.call(ctx, http.MethodGet, "secret/metadata/"+dir+"?list=true", n.path, token, nil, &list); err != nil {
		return nil, err
	}
	if list.Data.Keys == nil {
		return nil, ErrUnavailable
	}
	return list.Data.Keys, nil
}

// ValidFields lets the portal reject invalid input before reserving a slot.
func ValidFields(fields map[string]string) bool {
	if len(fields) == 0 || len(fields) > 64 {
		return false
	}
	const maxSize = 32 << 10
	size := 0
	for name, value := range fields {
		size += len(value)
		if size > maxSize || !segment.MatchString(name) || !utf8.ValidString(value) {
			return false
		}
	}
	b, err := json.Marshal(fields)
	return err == nil && len(b) <= maxSize
}

// Write always sends CAS, including zero for creation. A timeout is ambiguous:
// callers must settle the version before another attempt.
func (n Namespace) Write(ctx context.Context, token, path string, cas uint64, fields map[string]string) (uint64, error) {
	if !ValidPath(path) || cas == ^uint64(0) || !ValidFields(fields) {
		return 0, ErrInvalid
	}
	body := struct {
		Options map[string]uint64 `json:"options"`
		Data    map[string]string `json:"data"`
	}{map[string]uint64{"cas": cas}, fields}
	var result struct{ Data struct{ Version uint64 } }
	if err := n.client.call(ctx, http.MethodPost, "secret/data/"+path, n.path, token, body, &result); err != nil {
		return 0, err
	}
	if result.Data.Version != cas+1 {
		return 0, ErrUnavailable
	}
	return result.Data.Version, nil
}

// Secret keeps values out of ordinary serialization and formatted logs. Reveal
// is explicit: the caller must authorize and durably record the operation.
type Secret struct {
	Version uint64 `json:"version"`
	fields  map[string]string
}

func (s Secret) Reveal() map[string]string { return s.fields }
func (s Secret) String() string            { return "[redacted]" }
func (s Secret) GoString() string          { return s.String() }

// Read requests the current version when version is zero. Never return a
// partial response, an unexpected version, or a null value coerced to "".
func (n Namespace) Read(ctx context.Context, token, path string, version uint64) (Secret, error) {
	if !ValidPath(path) {
		return Secret{}, ErrInvalid
	}
	endpoint := "secret/data/" + path
	if version != 0 {
		endpoint += "?version=" + strconv.FormatUint(version, 10)
	}
	var result struct {
		Data struct {
			Data     map[string]*string
			Metadata struct{ Version uint64 }
		}
	}
	if err := n.client.call(ctx, http.MethodGet, endpoint, n.path, token, nil, &result); err != nil {
		return Secret{}, err
	}
	current := result.Data.Metadata.Version
	if current == 0 || (version != 0 && current != version) {
		return Secret{}, ErrUnavailable
	}
	fields := make(map[string]string, len(result.Data.Data))
	for name, value := range result.Data.Data {
		if value == nil {
			return Secret{}, ErrUnavailable
		}
		fields[name] = *value
	}
	if !ValidFields(fields) {
		return Secret{}, ErrUnavailable
	}
	return Secret{Version: current, fields: fields}, nil
}

// Restore copies the selected live version into a new one, conditional on
// the caller's last observed current version, not the historical version.
func (n Namespace) Restore(ctx context.Context, token, path string, from, current uint64) (uint64, error) {
	if from == 0 || from >= current {
		return 0, ErrInvalid
	}
	old, err := n.Read(ctx, token, path, from)
	if err != nil {
		return 0, err
	}
	return n.Write(ctx, token, path, current, old.fields)
}
