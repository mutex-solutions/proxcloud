package project

// cloud_dbaas_create.go — the create-time pieces of Managed Databases. On Proxmox the DB cluster
// exposes a database through a MetalLB-assigned address in a routable services subnet that
// tenants reach over their normal egress, and isolation is loadBalancerSourceRanges — so create
// has no tenant-network leg: nothing is resolved, shared or placed before the Application is
// applied.

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The external ID on the wire has no service qualifier. Do not resolve a
// collision by list order, even if only one of the rows has backups enabled.
func restoreRow(rows []cloud.CloudResource, serviceID, region string, spec dbaas.DatabaseSpec) *cloud.CloudResource {
	var source *cloud.CloudResource
	for i := range rows {
		if rows[i].ExternalID != spec.RestoreFrom.SourceID {
			continue
		}
		if source != nil {
			return nil
		}
		source = &rows[i]
	}
	if source == nil || source.ID == "" || source.Type != cloud.TypeDatabaseCluster || source.ProjectID != spec.ProjectID ||
		source.ServiceID != serviceID || source.Region != region || source.ExternalID == spec.ID {
		return nil
	}
	d, _ := source.Data["database"].(map[string]any)
	backup, _ := d["backup"].(map[string]any)
	if created, present := d["created_at"]; present {
		if _, ok := created.(string); !ok {
			return nil
		}
	}
	if d["id"] != source.ExternalID || d["engine"] != spec.Engine || d["version"] != spec.Version || backup["enabled"] != true {
		return nil
	}
	return source
}

func hasRestoreRow(rows []cloud.CloudResource, spec dbaas.DatabaseSpec) bool {
	return slices.ContainsFunc(rows, func(r cloud.CloudResource) bool { return r.ExternalID == spec.RestoreFrom.SourceID })
}

// archivedRestoreRow is the row a deleted database had last, as restoreRow takes it, none without one.
func archivedRestoreRow(archived []cloud.History, spec dbaas.DatabaseSpec) []cloud.CloudResource {
	var last *cloud.History
	for i := range archived {
		h := &archived[i]
		if h.ExternalID == spec.RestoreFrom.SourceID && h.DeletedAt != nil && (last == nil || h.DeletedAt.After(*last.DeletedAt)) {
			last = h
		}
	}
	if last == nil {
		return nil
	}
	return []cloud.CloudResource{{ID: last.CloudResourceID, Type: last.Type, ExternalID: last.ExternalID, ProjectID: last.ProjectID,
		ServiceID: last.ServiceID, Region: last.Region, Data: last.Data}}
}

// noRestoreRow is why restoreRow found none. A deleted database has no row any more.
func noRestoreRow(rows []cloud.CloudResource, spec dbaas.DatabaseSpec) string {
	if !hasRestoreRow(rows, spec) {
		return "restore: the source database is not in this project, or was deleted. A backup can be restored only while the database it was taken from exists"
	}
	return fmt.Sprintf("restore: select one %s source with backups in this location and the same version", spec.Engine)
}

func restoreLocation(r *http.Request, proj *Project, es *externalservice.ExternalService, region, configured string) bool {
	if !es.IsDbaas() || es.IsDisabled() || es.ID == "" || strings.TrimSpace(region) == "" ||
		!es.ServiceEnabledInRegion("database", region) || (configured != "" && configured != region) {
		return false
	}
	bindings := 0
	for _, binding := range proj.Services {
		if svcField(binding, "serviceId") == es.ID {
			bindings++
		}
	}
	if provider := proj.ServiceProvider(es.ID); bindings != 1 || (provider != "" && provider != "dbaas") {
		return false
	}
	for _, requested := range r.Header.Values("x-region-id") {
		if requested != region {
			return false
		}
	}
	return true
}

// checkRestore proves the restore source belongs to THIS project and location and matches the
// engine and version being created. Cross-project recovery would be a data breach with a friendly
// UI, and a cross-engine or cross-version one is a corrupt datadir. For MariaDB it also writes the file the restore will
// read into spec.RestoreFrom, with its time.
func (h *Handler) checkRestore(r *http.Request, proj *Project, es *externalservice.ExternalService, ds *dbaas.Service, region string, spec dbaas.DatabaseSpec) error {
	if proj.ID != spec.ProjectID || !restoreLocation(r, proj, es, region, ds.Config().Region) {
		return httpx.BadRequest("restore: select the source database's service and region")
	}
	rows, err := h.cloud.FindByProjectAndType(r.Context(), proj.ID, cloud.TypeDatabaseCluster)
	if err != nil {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "restore: could not read the database list")
	}
	// A MariaDB database that was just deleted is a source until the sweep has taken its password (dbaas.restoreSource).
	deleted := spec.Engine == dbaas.EngineMariaDB && !hasRestoreRow(rows, spec)
	if deleted {
		archived, err := h.cloud.FindArchivedSince(r.Context(), proj.ID, es.ID, time.Unix(0, 0).UTC())
		if err != nil {
			return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "restore: could not read the database list")
		}
		rows = archivedRestoreRow(archived, spec)
	}
	source := restoreRow(rows, es.ID, region, spec)
	if source == nil {
		return httpx.BadRequest(noRestoreRow(rows, spec))
	}
	db := source.Data["database"].(map[string]any)
	created, _ := db["created_at"].(string)
	ok, err := ds.CheckRestoreSource(r.Context(), es.ID, spec, created)
	if refusal := new(httpx.HTTPError); errors.As(err, &refusal) {
		return refusal
	}
	if err != nil {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "restore: could not read the source database")
	}
	if !ok && deleted {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "restore: the source database was deleted, and the password its backups work with was removed with it, so nothing was created")
	}
	if !ok {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "restore: source database, its backup settings or the chosen backup changed; refresh and review the source")
	}
	if spec.Engine == dbaas.EngineMariaDB {
		name, at, err := ds.MariaDBRestorePoint(r.Context(), proj.ID, *spec.RestoreFrom)
		if err != nil {
			return err
		}
		spec.RestoreFrom.BackupName, spec.RestoreFrom.TargetTime = name, at
	}
	return nil
}
