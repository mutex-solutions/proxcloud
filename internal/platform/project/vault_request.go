package project

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vaulteso"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
)

// Fixed operation names are also the only actions recorded in audit events.
const (
	vaultOverview      = "VAULT_OVERVIEW"
	vaultMetadata      = "VAULT_METADATA"
	vaultEnable        = "VAULT_ENABLE"
	vaultRemove        = "VAULT_REMOVE"
	vaultReviewShow    = "VAULT_REVIEW"
	vaultReviewEnd     = "VAULT_CONFIRM_REVIEW"
	vaultRelease       = "VAULT_RELEASE_QUARANTINED"
	vaultAppList       = "VAULT_APP_LIST"
	vaultAppPreview    = "VAULT_APP_PREVIEW"
	vaultAppCreate     = "VAULT_APP_CREATE"
	vaultToken         = "VAULT_TOKEN"
	vaultAppReplace    = "VAULT_APP_REPLACE"
	vaultAppRevoke     = "VAULT_APP_REVOKE"
	vaultSessionList   = "VAULT_SESSION_LIST"
	vaultSessionRevoke = "VAULT_SESSION_REVOKE"
	vaultPaths         = "VAULT_PATHS"
	vaultVersions      = "VAULT_VERSIONS"
	vaultReveal        = "VAULT_REVEAL"
	vaultWrite         = "VAULT_WRITE"
	vaultRestore       = "VAULT_RESTORE"
	vaultDelete        = "VAULT_DELETE_VERSION"
	vaultUndo          = "VAULT_UNDELETE_VERSION"
	vaultDestroy       = "VAULT_DESTROY_VERSION"
	vaultForget        = "VAULT_FORGET_ITEM"
	vaultKeys          = "VAULT_KEYS"
	vaultCreate        = "VAULT_CREATE_KEY"
	vaultRotate        = "VAULT_ROTATE_KEY"
	vaultKeyConfig     = "VAULT_CONFIGURE_KEY"
	vaultKeyDelete     = "VAULT_DELETE_KEY"
	vaultEncrypt       = "VAULT_ENCRYPT"
	vaultDecrypt       = "VAULT_DECRYPT"
	vaultNativeLogin   = "VAULT_APP_LOGIN"    // from here on: the native edge
	vaultNativeOIDC    = "VAULT_NATIVE_LOGIN" // a person; the start is VAULT_NATIVE_SIGN_IN
	vaultNativeRead    = "VAULT_NATIVE_READ"
	vaultNativeLookup  = "VAULT_NATIVE_LOOKUP"
	vaultNativeMeta    = "VAULT_NATIVE_METADATA"
	vaultNativeList    = "VAULT_NATIVE_LIST"
	vaultNativeCaps    = "VAULT_NATIVE_CAPABILITIES"
)

func (h *Handler) vaultRoutes(r chi.Router) {
	const base = "/project/{id}/vault"
	r.Get(base, h.vaultRoute(vaultOverview))
	r.Get(base+"/metadata", h.vaultRoute(vaultMetadata))
	r.Post(base+"/enable", h.vaultRoute(vaultEnable))
	r.Post(base+"/remove", h.vaultRoute(vaultRemove))
	r.Get(base+"/review", h.vaultRoute(vaultReviewShow))
	r.Post(base+"/review", h.vaultRoute(vaultReviewEnd))
	r.Post(base+"/quarantine/release", h.vaultRoute(vaultRelease))
	r.Get(base+"/approles", h.vaultRoute(vaultAppList))
	r.Post(base+"/approles/preview", h.vaultRoute(vaultAppPreview))
	r.Post(base+"/approles", h.vaultRoute(vaultAppCreate))
	r.Post(base+"/token", h.vaultRoute(vaultToken))
	r.Post(base+"/approles/{loginId}/replace", h.vaultRoute(vaultAppReplace))
	r.Post(base+"/approles/{loginId}/revoke", h.vaultRoute(vaultAppRevoke))
	r.Get(base+"/sessions", h.vaultRoute(vaultSessionList))
	r.Post(base+"/sessions/{sessionId}/revoke", h.vaultRoute(vaultSessionRevoke))
	r.Get(base+"/secrets", h.vaultRoute(vaultPaths))
	r.Get(base+"/versions", h.vaultRoute(vaultVersions))
	r.Post(base+"/reveal", h.vaultRoute(vaultReveal))
	r.Put(base+"/secrets", h.vaultRoute(vaultWrite))
	r.Post(base+"/versions/restore", h.vaultRoute(vaultRestore))
	r.Post(base+"/versions/delete", h.vaultRoute(vaultDelete))
	r.Post(base+"/versions/undelete", h.vaultRoute(vaultUndo))
	r.Post(base+"/destroy", h.vaultRoute(vaultDestroy))
	r.Post(base+"/forget", h.vaultRoute(vaultForget))
	r.Get(base+"/keys", h.vaultRoute(vaultKeys))
	r.Post(base+"/keys", h.vaultRoute(vaultCreate))
	r.Post(base+"/keys/{key}/rotate", h.vaultRoute(vaultRotate))
	r.Post(base+"/keys/{key}/config", h.vaultRoute(vaultKeyConfig))
	r.Post(base+"/keys/{key}/delete", h.vaultRoute(vaultKeyDelete))
	r.Post(base+"/keys/{key}/encrypt", h.vaultRoute(vaultEncrypt))
	r.Post(base+"/keys/{key}/decrypt", h.vaultRoute(vaultDecrypt))
}

func vaultPermission(action string) string {
	switch action {
	case vaultOverview:
		return rbac.ProjectCloudResourceRead
	case vaultToken, vaultMetadata, vaultPaths, vaultVersions, vaultReveal, vaultKeys, vaultDecrypt:
		return rbac.VaultRead
	case vaultWrite, vaultRestore, vaultDelete, vaultUndo, vaultEncrypt:
		return rbac.VaultWrite
	case vaultEnable, vaultRemove, vaultReviewShow, vaultReviewEnd, vaultRelease, vaultCreate, vaultRotate, vaultKeyConfig, vaultKeyDelete, vaultAppList, vaultAppPreview, vaultAppCreate, vaultAppReplace, vaultAppRevoke, vaultSessionList, vaultSessionRevoke, vaultDestroy, vaultForget:
		return rbac.VaultAdmin
	}
	return ""
}

// errVaultRotatedLately is a 409. The console compares this text with a copy of its own.
var errVaultRotatedLately = errors.New("This key was rotated less than an hour ago. Wait until the hour is over, then rotate it again")

var errVaultESOFields = errors.New("kubernetes.fields requires a grant that reads one exact KV path")

type vaultRequest struct {
	action, project, service, location string
	path, key, itemID, confirm, digest string
	version, cas, minimum              uint64
	fields                             map[string]string
	plaintext                          []byte
	ciphertext                         string
	sessionID, loginID, appName        string
	appEpoch                           string
	grant                              vault.AppPolicy
	days, overlapHours                 int
	write                              bool
	removal                            *vaultCounts  // nil: detach a Vault that was never enabled
	workload                           vaultWorkload // of a Kubernetes login: only the three names, until readWorkload
	esoFields                          []string      // manifest projection, not policy; nil: no manifests
	readWorkload                       func(context.Context) (vaultWorkload, error)
	readMembers                        func(context.Context) ([]vaultReviewMember, error)
}

// Naming an account reads inside the cluster, which needs the same right as
// listing its namespaces.
func (q vaultRequest) rights(f rbac.Facts) error {
	if err := vaultRights(f, q.action); err != nil {
		return err
	}
	if !appGrantAllowed(f, q.grant) || q.workload != (vaultWorkload{}) && !rbac.Decide(f, rbac.ProjectCloudResourceManage).Allowed {
		return vault.ErrDenied
	}
	return nil
}

func (vaultRequest) String() string   { return "[redacted]" }
func (vaultRequest) GoString() string { return "[redacted]" }

var vaultSelector = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
var vaultObjectID = regexp.MustCompile(`^[a-f0-9]{24}$`)

// Decode a single object with exact, unique member names. In particular a
// missing/null CAS is not zero and a JSON null is not an empty secret string.
func vaultObject(data []byte, limit int) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, vault.ErrInvalid
	}
	obj := map[string]json.RawMessage{}
	for d.More() {
		t, err := d.Token()
		k, ok := t.(string)
		var v json.RawMessage
		if err != nil || !ok || obj[k] != nil || len(obj) >= limit || d.Decode(&v) != nil || string(v) == "null" {
			return nil, vault.ErrInvalid
		}
		obj[k] = v
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') || d.Decode(new(any)) != io.EOF {
		return nil, vault.ErrInvalid
	}
	return obj, nil
}

func vaultFields(raw json.RawMessage) (map[string]string, error) {
	values, err := vaultObject(raw, 64)
	if err != nil {
		return nil, err
	}
	fields := make(map[string]string, len(values))
	for k, v := range values {
		var s string
		if json.Unmarshal(v, &s) != nil {
			return nil, vault.ErrInvalid
		}
		fields[k] = s
	}
	if !vault.ValidFields(fields) {
		return nil, vault.ErrInvalid
	}
	return fields, nil
}

func vaultPlaintext(raw json.RawMessage) ([]byte, error) {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return nil, vault.ErrInvalid
	}
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(b) == 0 || len(b) > 32<<10 || strings.ContainsAny(s, "\r\n") {
		return nil, vault.ErrInvalid
	}
	return b, nil
}

func (q *vaultRequest) parse(r *http.Request) error {
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || !vaultObjectID.MatchString(q.project) || r.Header.Values("X-Service-Id") != nil {
		return vault.ErrInvalid
	}
	for k := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-vault-") {
			return vault.ErrInvalid
		}
	}
	for k, vs := range params {
		if len(vs) != 1 || (k != "serviceId" && k != "location" && !(q.action == vaultVersions && k == "path")) {
			return vault.ErrInvalid
		}
	}
	q.service, q.location = params.Get("serviceId"), params.Get("location")
	if !vaultSelector.MatchString(q.service) || !vaultSelector.MatchString(q.location) || q.service == q.location {
		return vault.ErrInvalid
	}
	if r.Method == http.MethodGet {
		if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			return vault.ErrInvalid
		}
		if q.action == vaultVersions {
			q.path = params.Get("path")
			if !vault.ValidPath(q.path) {
				return vault.ErrInvalid
			}
		}
		return nil
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || r.Header.Get("Content-Encoding") != "" {
		return vault.ErrInvalid
	}
	const max = 64 << 10
	data, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil || len(data) > max || !utf8.Valid(data) {
		return vault.ErrInvalid
	}
	limit := 4
	if q.action == vaultAppCreate || q.action == vaultAppPreview {
		limit = 5
	}
	obj, err := vaultObject(data, limit)
	if err != nil {
		return err
	}
	read := func(k string, dst any) bool { raw := obj[k]; delete(obj, k); return json.Unmarshal(raw, dst) == nil }
	switch q.action {
	case vaultEnable: // empty object only; all binding and installation details are server-derived
	case vaultRemove:
		if !read("confirm", &q.confirm) || q.confirm == "" {
			return vault.ErrInvalid
		}
		if len(obj) != 0 {
			q.removal = new(vaultCounts)
			if !read("secretCount", &q.removal.Secrets) || !read("keyCount", &q.removal.Keys) {
				return vault.ErrInvalid
			}
		}
	case vaultReviewEnd:
		if !read("confirm", &q.confirm) || q.confirm == "" || !read("digest", &q.digest) || q.digest == "" {
			return vault.ErrInvalid
		}
	case vaultRelease:
		var confirmation string
		if _, ok := obj["key"]; ok {
			if !read("key", &q.key) || !vault.ValidKey(q.key) {
				return vault.ErrInvalid
			}
		} else if !read("path", &q.path) || !vault.ValidPath(q.path) {
			return vault.ErrInvalid
		}
		if !read("confirmation", &confirmation) || confirmation != q.path+q.key {
			return vault.ErrInvalid
		}
	case vaultAppCreate, vaultAppPreview:
		q.days = 90
		if !read("path", &q.path) || !read("name", &q.appName) || !vault.ValidKey(q.appName) {
			return vault.ErrInvalid
		}
		if _, ok := obj["days"]; ok && (!read("days", &q.days) || q.days < 1 || q.days > 365) {
			return vault.ErrInvalid
		}
		if raw, ok := obj["grant"]; ok {
			delete(obj, "grant")
			grant, err := vaultObject(raw, 6)
			if err != nil || json.Unmarshal(grant["kind"], &q.grant.Kind) != nil || q.grant.Kind == "" {
				return vault.ErrInvalid
			}
			delete(grant, "kind")
			for k, dst := range map[string]*bool{"read": &q.grant.Read, "list": &q.grant.List, "update": &q.grant.Update, "encrypt": &q.grant.Encrypt, "decrypt": &q.grant.Decrypt} {
				if value, ok := grant[k]; ok {
					if json.Unmarshal(value, dst) != nil {
						return vault.ErrInvalid
					}
					delete(grant, k)
				}
			}
			if len(grant) != 0 {
				return vault.ErrInvalid
			}
		}
		if !q.grant.Valid(q.path) {
			return vault.ErrInvalid
		}
		if raw, ok := obj["kubernetes"]; ok {
			delete(obj, "kubernetes")
			account, err := vaultObject(raw, 4)
			if err != nil {
				return vault.ErrInvalid
			}
			if fields, ok := account["fields"]; ok {
				if json.Unmarshal(fields, &q.esoFields) != nil || !vaulteso.ValidFields(q.esoFields) {
					return vault.ErrInvalid
				}
				if !q.grant.ReadsExactPath() {
					return errVaultESOFields
				}
				delete(account, "fields")
			} else if q.grant.ReadsExactPath() {
				q.esoFields = []string{"value"}
			}
			if len(account) != 3 {
				return vault.ErrInvalid
			}
			w := &q.workload
			for k, dst := range map[string]*string{"clusterId": &w.ClusterID, "namespace": &w.Namespace, "serviceAccount": &w.ServiceAccount} {
				if json.Unmarshal(account[k], dst) != nil {
					return vault.ErrInvalid
				}
			}
			if !vaultSelector.MatchString(w.ClusterID) || !namespaceRe.MatchString(w.Namespace) || !namespaceRe.MatchString(w.ServiceAccount) {
				return vault.ErrInvalid
			}
		}
	case vaultToken:
		if _, ok := obj["write"]; ok && !read("write", &q.write) {
			return vault.ErrInvalid
		}
	case vaultSessionRevoke:
		q.sessionID = chi.URLParam(r, "sessionId")
		if !vaultObjectID.MatchString(q.sessionID) {
			return vault.ErrInvalid
		}
	case vaultAppRevoke, vaultAppReplace:
		if q.action == vaultAppReplace && (!read("overlapHours", &q.overlapHours) || q.overlapHours < 0 || q.overlapHours > 24) {
			return vault.ErrInvalid
		}
		q.loginID = chi.URLParam(r, "loginId")
		if !vaultObjectID.MatchString(q.loginID) {
			return vault.ErrInvalid
		}
	case vaultDestroy, vaultForget:
		var confirmation string
		if !read("path", &q.path) || !vault.ValidPath(q.path) || !read("confirmation", &confirmation) ||
			!read("itemId", &q.itemID) || !vaultObjectID.MatchString(q.itemID) {
			return vault.ErrInvalid
		}
		expected := q.path
		if q.action == vaultDestroy {
			if !read("version", &q.version) || q.version == 0 {
				return vault.ErrInvalid
			}
			expected += " " + strconv.FormatUint(q.version, 10)
		}
		if confirmation != expected {
			return vault.ErrInvalid
		}
	case vaultWrite, vaultRestore, vaultReveal, vaultDelete, vaultUndo:
		if !read("path", &q.path) || !vault.ValidPath(q.path) {
			return vault.ErrInvalid
		}
		if q.action != vaultWrite && (!read("version", &q.version) || q.version == 0) {
			return vault.ErrInvalid
		}
		if q.action == vaultRestore || q.action == vaultWrite {
			if !read("cas", &q.cas) || q.cas == ^uint64(0) || (q.action == vaultRestore && q.cas <= q.version) {
				return vault.ErrInvalid
			}
		}
		if q.action == vaultWrite {
			if q.fields, err = vaultFields(obj["fields"]); err != nil {
				return err
			}
			delete(obj, "fields")
		}
	case vaultCreate:
		if !read("name", &q.key) || !vault.RoutableKey(q.key) {
			return vault.ErrInvalid
		}
	case vaultRotate, vaultKeyConfig, vaultKeyDelete, vaultEncrypt, vaultDecrypt:
		q.key = chi.URLParam(r, "key")
		if !vault.ValidKey(q.key) {
			return vault.ErrInvalid
		}
		switch q.action {
		case vaultRotate, vaultKeyConfig, vaultKeyDelete:
			if !read("expectedVersion", &q.version) || q.version == 0 {
				return vault.ErrInvalid
			}
			if q.action == vaultKeyConfig && (!read("minDecryptionVersion", &q.minimum) || q.minimum == 0 || q.minimum > q.version) {
				return vault.ErrInvalid
			}
			if q.action == vaultKeyDelete && (!read("confirm", &q.confirm) || q.confirm != q.key) {
				return vault.ErrInvalid
			}
		case vaultEncrypt:
			if q.plaintext, err = vaultPlaintext(obj["plaintext"]); err != nil {
				return err
			}
			delete(obj, "plaintext")
		case vaultDecrypt:
			if !read("ciphertext", &q.ciphertext) || !vault.ValidCiphertext(q.ciphertext) {
				return vault.ErrInvalid
			}
		}
	default:
		return vault.ErrInvalid
	}
	if len(obj) != 0 {
		return vault.ErrInvalid
	}
	return nil
}
