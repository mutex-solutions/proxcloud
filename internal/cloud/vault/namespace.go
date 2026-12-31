package vault

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"regexp"
)

// Intent is saved under the project lock BEFORE creation. Never reuse a
// generation after removal or generate a fresh one for a retry.
type Intent struct {
	ProjectID string `json:"projectId"`
	ServiceID string `json:"serviceId"`
	Path      string `json:"path"`
}

// Binding contains only non-secret ownership metadata.
type Binding struct {
	Intent
	ID string `json:"id"`
}

var (
	docID       = regexp.MustCompile(`^[0-9a-f]{24}$`)
	namespaceID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	serviceID   = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

func NewIntent(project, service string) (Intent, error) {
	if !docID.MatchString(project) || !serviceID.MatchString(service) {
		return Intent{}, ErrInvalid
	}
	var generation [12]byte
	rand.Read(generation[:])
	return Intent{ProjectID: project, ServiceID: service, Path: "p-" + project + "-" + hex.EncodeToString(generation[:])}, nil
}

// Valid checks the shape of a namespace creation intent, not live ownership.
func (i Intent) Valid() bool {
	prefix := "p-" + i.ProjectID + "-"
	return docID.MatchString(i.ProjectID) && serviceID.MatchString(i.ServiceID) &&
		len(i.Path) == len(prefix)+24 && i.Path[:len(prefix)] == prefix && docID.MatchString(i.Path[len(prefix):])
}

type identity struct {
	ID       string            `json:"id"`
	Path     string            `json:"path"`
	Metadata map[string]string `json:"custom_metadata"`
	Locked   bool              `json:"locked"`
	Tainted  bool              `json:"tainted"`
}

// System responses can expose fields at the top level, under data, or
// both. Do not accept a contradictory identity.
type namespaceResponse struct {
	identity
	Data *identity `json:"data"`
}

func (result namespaceResponse) binding(intent Intent) (Binding, error) {
	check := func(id identity) bool {
		return !id.Locked && !id.Tainted && namespaceID.MatchString(id.ID) && id.ID != "root" && id.Path == intent.Path+"/" &&
			id.Metadata["pc_project"] == intent.ProjectID && id.Metadata["pc_service"] == intent.ServiceID
	}
	id := result.identity
	if result.Data != nil {
		if (id.ID != "" || id.Path != "" || id.Metadata != nil || id.Locked || id.Tainted) && (!check(id) || id.ID != result.Data.ID) {
			return Binding{}, ErrIdentity
		}
		id = *result.Data
	}
	if !check(id) {
		return Binding{}, ErrIdentity
	}
	return Binding{Intent: intent, ID: id.ID}, nil
}

func (c *Client) lookup(ctx context.Context, provisioner string, intent Intent) (Binding, error) {
	var result namespaceResponse
	if err := c.call(ctx, http.MethodGet, "sys/namespaces/"+intent.Path, "", provisioner, nil, &result); err != nil {
		return Binding{}, err
	}
	return result.binding(intent)
}

// ReconcileNamespace resolves a durable, ID-less creation intent under the
// installation and project fences. Only a matching namespace at its random
// path counts; an authenticated not-found permits a POST to that same path.
// A validated POST acknowledgement can accompany a readback error. Persist
// its ID but do not proceed on error; engine setup must recheck that exact ID.
func (c *Client) ReconcileNamespace(ctx context.Context, provisioner string, intent Intent) (Binding, error) {
	if !intent.Valid() {
		return Binding{}, ErrInvalid
	}
	if found, err := c.lookup(ctx, provisioner, intent); err != ErrNotFound {
		return found, err
	}
	metadata := map[string]string{"pc_project": intent.ProjectID, "pc_service": intent.ServiceID}
	var created namespaceResponse
	if err := c.call(ctx, http.MethodPost, "sys/namespaces/"+intent.Path, "", provisioner,
		map[string]any{"custom_metadata": metadata}, &created); err != nil {
		return Binding{}, err
	}
	expected, err := created.binding(intent)
	if err != nil {
		return Binding{}, err
	}
	// Keep the acknowledged ID even when readback fails, so the caller can
	// pin the pending record to that ID and still stop provisioning.
	if _, err := c.VerifyNamespace(ctx, provisioner, expected); err != nil {
		return expected, err
	}
	return expected, nil
}

// Namespace is scoped to one verified binding on this client. Obtain a fresh
// handle under the project lock at each reconciliation/cutover. The provisioner
// token is never retained on it; data calls require their own child token.
type Namespace struct {
	client *Client
	path   string
}

// Valid checks only the persisted shape, never live ownership.
func (b Binding) Valid() bool {
	return b.Intent.Valid() && namespaceID.MatchString(b.ID) && b.ID != "root"
}

func (c *Client) VerifyNamespace(ctx context.Context, provisioner string, b Binding) (Namespace, error) {
	if !b.Valid() {
		return Namespace{}, ErrInvalid
	}
	got, err := c.lookup(ctx, provisioner, b.Intent)
	if err != nil {
		return Namespace{}, err
	}
	if got != b {
		return Namespace{}, ErrIdentity
	}
	return Namespace{client: c, path: b.Path}, nil
}
