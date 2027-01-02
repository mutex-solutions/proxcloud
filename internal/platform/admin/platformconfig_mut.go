package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// platformconfig_mut.go serves the platform-configuration mutations (create / update /
// delete / update-regions). Pure datastore CRUD on the platformConfiguration table via the
// id-aware crud.go helpers. All gate ADMIN_PLATFORM_CONFIG_UPDATE.

const pcfgCollection = "platformConfiguration"
const pcfgUpdatePerm = "admin:platform_config:update"

// routePlatformConfigMut registers the platform-configuration mutation routes (reads stay in
// handler.go: GET list/current/login-config/{id}).
func (h *Handler) routePlatformConfigMut(r chi.Router) {
	r.Post("/platform-configuration", h.platformConfigCreate)
	r.Put("/platform-configuration/{id}", h.platformConfigUpdate)
	r.Delete("/platform-configuration/{id}", h.platformConfigDelete)
	r.Put("/platform-configuration/{id}/regions", h.platformConfigRegions)
}

// platformConfigNotFound mirrors getConfiguration's RuntimeException → HTTP 500.
func platformConfigNotFound(id string) *httpx.HTTPError {
	return httpx.NewError(http.StatusInternalServerError, http.StatusInternalServerError,
		fmt.Sprintf("No configuration found with id %s", id))
}

// platformConfigCreate handles create(body): save → single(saved).
func (h *Handler) platformConfigCreate(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, pcfgUpdatePerm) {
		return
	}
	body, err := configBody(r)
	if httpx.WriteError(w, err) {
		return
	}
	if httpx.WriteError(w, keepConfigSwitches(nil, body)) {
		return
	}
	saved, err := h.repo.InsertDoc(r.Context(), pcfgCollection, body)
	if httpx.WriteError(w, err) {
		return
	}
	httpx.OK(w, shapeDoc(saved))
}

// configReadable refuses a document that the typed readers could not read back: the console and /init would fail on it.
func configReadable(body any, into any) error {
	raw, err := json.Marshal(body)
	if err == nil {
		err = json.Unmarshal(raw, into)
	}
	if wrong, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return httpx.BadRequest(strings.TrimSpace(wrong.Field + " has a value of the wrong type: " + wrong.Value))
	} else if err != nil {
		return httpx.BadRequest("Invalid request body")
	}
	return nil
}

// configBody reads the document of a save. Its quota limits are checked as they were sent: read as a float64, a fraction can become a whole
// number, and null would count as 0. 53 bits are the whole numbers that a float64 and the console keep exactly.
func configBody(r *http.Request) (pgdoc.M, error) {
	var raw json.RawMessage
	var body pgdoc.M
	if json.NewDecoder(r.Body).Decode(&raw) != nil || json.Unmarshal(raw, &body) != nil || body == nil {
		return nil, httpx.BadRequest("Invalid request body")
	}
	type quota struct {
		Limit json.RawMessage `json:"limit"`
	}
	var sent struct {
		Project      quota `json:"projectProvisioningQuota"`
		Organization quota `json:"organizationProvisioningQuota"`
	}
	if err := configReadable(raw, &sent); err != nil {
		return nil, err
	}
	for name, limit := range map[string]json.RawMessage{"projectProvisioningQuota": sent.Project.Limit, "organizationProvisioningQuota": sent.Organization.Limit} {
		if _, err := strconv.ParseUint(string(limit), 10, 53); limit != nil && err != nil {
			return nil, httpx.BadRequest(name + ".limit must be a whole number, 0 or more")
		}
	}
	return body, nil
}

// keepConfigSwitches validates the document and preserves each omitted switch when it is replaced.
func keepConfigSwitches(stored, body pgdoc.M) error {
	if v, present := body["access"]; present {
		if _, ok := v.(pgdoc.M); !ok {
			return httpx.BadRequest("access must be an object")
		}
	}
	if err := keepBooleanFields(stored, body, "branding", "showVersion"); err != nil {
		return err
	}
	if err := keepBooleanFields(stored, body, "access", "grants", "workloadIdentity"); err != nil {
		return err
	}
	return configReadable(body, new(platformconfig.PlatformConfiguration))
}

func keepBooleanFields(stored, body pgdoc.M, section string, keys ...string) error {
	next, _ := body[section].(pgdoc.M)
	was, _ := stored[section].(pgdoc.M)
	for _, key := range keys {
		if v, present := next[key]; present {
			if _, ok := v.(bool); !ok {
				return httpx.BadRequest(section + "." + key + " must be true or false")
			}
		} else if v, present := was[key]; present {
			if next == nil {
				next = pgdoc.M{}
				body[section] = next
			}
			next[key] = v
		}
	}
	return nil
}

// platformConfigUpdate handles update(id, body): getConfiguration(id)-or-500 → save(body, id-preserved) → single.
func (h *Handler) platformConfigUpdate(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, pcfgUpdatePerm) {
		return
	}
	id := chi.URLParam(r, "id")
	body, err := configBody(r)
	if httpx.WriteError(w, err) {
		return
	}
	var existing, doc pgdoc.M
	err = h.repo.db.WithTx(r.Context(), func(ctx context.Context) error {
		found, err := h.repo.c(pcfgCollection).GetForUpdate(ctx, id, &existing)
		if err != nil {
			return err
		}
		if !found {
			return platformConfigNotFound(id)
		}
		if err := keepConfigSwitches(existing, body); err != nil {
			return err
		}
		if err := h.repo.ReplaceDoc(ctx, pcfgCollection, id, body); err != nil {
			return err
		}
		doc, err = h.repo.FindDoc(ctx, pcfgCollection, id)
		return err
	})
	if httpx.WriteError(w, err) {
		return
	}
	// UPDATE PLATFORM_CONFIGURATION: field-level diff (middleware computes diffSnapshots(before, after)).
	audit.RecordSnapshots(r.Context(), existing, doc)
	httpx.OK(w, shapeDoc(doc))
}

// platformConfigDelete handles deleteConfiguration(id) → success().
func (h *Handler) platformConfigDelete(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, pcfgUpdatePerm) {
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := h.repo.DeleteDoc(r.Context(), pcfgCollection, id); httpx.WriteError(w, err) {
		return
	}
	httpx.OK(w, "Successful operation")
}

// platformConfigRegions handles updateRegions(id, regions): getConfiguration(id)-or-500 → set
// config.regions = body (a list of RegionDisplayConfig) → save → single.
func (h *Handler) platformConfigRegions(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, pcfgUpdatePerm) {
		return
	}
	id := chi.URLParam(r, "id")
	var regions any
	if err := json.NewDecoder(r.Body).Decode(&regions); err != nil {
		httpx.WriteError(w, httpx.BadRequest("Invalid request body"))
		return
	}
	if httpx.WriteError(w, configReadable(regions, new([]platformconfig.RegionDisplayConfig))) {
		return
	}
	existing, err := h.repo.FindDoc(r.Context(), pcfgCollection, id)
	if httpx.WriteError(w, err) {
		return
	}
	if existing == nil {
		httpx.WriteError(w, platformConfigNotFound(id))
		return
	}
	if _, err := h.repo.SetFields(r.Context(), pcfgCollection, id, pgdoc.M{"regions": regions}); httpx.WriteError(w, err) {
		return
	}
	doc, _ := h.repo.FindDoc(r.Context(), pcfgCollection, id)
	httpx.OK(w, shapeDoc(doc))
}
