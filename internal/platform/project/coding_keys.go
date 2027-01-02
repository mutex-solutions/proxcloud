package project

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/coding"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The model keys of a project: API keys of the vendors that bill the customer for the model. Everyone who manages the
// project can use them in a task. A value is in the request that saves it, and then only in the sandbox of a run.

func (h *Handler) codingKeyList(w http.ResponseWriter, r *http.Request, _ *user.User, p *Project) error {
	keys, err := h.coding.store.Keys(r.Context(), p.ID)
	if err != nil {
		return err
	}
	httpx.List(w, r, keys)
	return nil
}

func (h *Handler) codingKeyCreate(w http.ResponseWriter, r *http.Request, u *user.User, p *Project) error {
	var in struct {
		Name  string `json:"name"`
		Kind  string `json:"kind"`
		Value string `json:"value"`
	}
	if err := codingDecode(w, r, &in); err != nil {
		return err
	}
	name, err := httpx.Name(in.Name)
	if err != nil || utf8.RuneCountInString(name) > 60 {
		return httpx.BadRequest("name: one line of 1 to 60 characters, without control characters")
	}
	value := strings.TrimSpace(in.Value)
	if err := coding.ValidKey(in.Kind, value); err != nil {
		return httpx.BadRequest("The key was not accepted: " + err.Error())
	}
	var key coding.Key
	if err := h.codingAdd(r.Context(), p.ID, func(ctx context.Context) error {
		keys, err := h.coding.store.Keys(ctx, p.ID)
		if err != nil {
			return err
		}
		if len(keys) >= codingMaxKeys {
			return conflict(fmt.Sprintf("This project has %d keys, which is the limit. Delete one first", codingMaxKeys))
		}
		key, err = h.coding.store.AddKey(ctx, p.ID, name, in.Kind, value, u.Sub)
		return err
	}); err != nil {
		return err
	}
	h.codingAudit(u, p, "CODING_KEY_CREATE", map[string]any{"keyId": key.ID, "keyKind": key.Kind})
	httpx.OK(w, key)
	return nil
}

func (h *Handler) codingKeyDelete(w http.ResponseWriter, r *http.Request, u *user.User, p *Project) error {
	if err := codingNoBody(w, r); err != nil {
		return err
	}
	id := chi.URLParam(r, "key")
	var kind string
	err := h.codingLocked(r.Context(), p.ID, func(ctx context.Context, _ *Project) (err error) { // also of a suspended project
		kind, err = h.coding.store.RemoveKey(ctx, p.ID, id)
		return err
	})
	if errors.Is(err, coding.ErrNotFound) {
		return httpx.NotFound("The key was not found")
	}
	if errors.Is(err, coding.ErrKeyInUse) {
		return conflict("A run uses this key. Wait for it to end, or stop it, and delete the key then. To end the key at once, do it at your vendor")
	}
	if err != nil {
		return err
	}
	h.codingAudit(u, p, "CODING_KEY_DELETE", map[string]any{"keyId": id, "keyKind": kind})
	httpx.OK(w, map[string]string{"message": "The key is deleted here. End the key at your vendor too."})
	return nil
}
