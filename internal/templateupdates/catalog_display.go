package templateupdates

// catalog_display.go — the display fields of the catalog (design 7: the
// fields outside the trust hash that change without re-approval) and their
// audit. When a newly accepted catalog moves the display_name or the
// deprecated of an entry that is approved, one system audit event per entry
// records the old and new values and the catalog serials. The event is
// written in the same transaction as the acceptance (under catalogLock), and
// keyed by (package, serial): a re-accept of the same catalog writes nothing
// again, and neither does a read.

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
)

const (
	catalogDisplayCollection = "templateCatalogDisplay"
	catalogDisplayAction     = "template_catalog.entry_display_changed"
)

// The baseline of what the last accepted catalog said about an entry's
// display fields: presentation only, never identity, approval or images.
type catalogDisplayBaseline struct {
	Package    string              `json:"package"`
	Name       string              `json:"name"`
	Deprecated *catalogDeprecation `json:"deprecated,omitempty"`
	Serial     string              `json:"serial"`
	Family     string              `json:"family"`
}

func (d catalogDisplayBaseline) fields() map[string]any {
	m := map[string]any{"display_name": d.Name}
	if dep := d.Deprecated; dep != nil {
		m["deprecated.since"] = dep.Since
		m["deprecated.reason"] = dep.Reason
		if dep.Replacement != "" {
			m["deprecated.replacement"] = dep.Replacement
		}
	}
	return m
}

// saveCatalog writes an accepted catalog: the display-change audit events,
// the display baselines and the state row in ONE transaction (the caller
// holds catalogLock). The events are keyed by (package, serial): the insert
// is the record, so an unchanged re-accept writes nothing and a re-accept
// after a rollback that lost its events writes them exactly once.
func (s catalogStore) saveCatalog(tc context.Context, state catalogState, raw catalogBytes, doc *catalogDocument) error {
	var prior []catalogDisplayBaseline
	if err := s.db.C(catalogDisplayCollection).Find(tc, nil, &prior); err != nil {
		return err
	}
	byPackage := make(map[string]catalogDisplayBaseline, len(prior))
	for _, d := range prior {
		byPackage[d.Package] = d
	}
	var approved []catalogEntryRow
	if err := s.db.C(catalogEntryCollection).Find(tc, nil, &approved); err != nil {
		return err
	}
	status := make(map[string]string, len(approved))
	for _, row := range approved {
		if row.Decision != nil {
			status[row.Package] = row.Decision.Status
		}
	}
	for _, entry := range doc.Entries {
		new := catalogDisplayBaseline{Package: entry.Package, Name: entry.DisplayName, Deprecated: entry.Deprecated,
			Serial: doc.Serial, Family: entry.Family}
		old, seen := byPackage[entry.Package]
		if seen && old.Serial == doc.Serial {
			continue // this catalog was audited already
		}
		changes := audit.DiffSnapshots(old.fields(), new.fields())
		if status[entry.Package] != stateApproved {
			// Not approved: nothing to audit, but the baseline still follows
			// (a rename while the entry waits for its approval is not an
			// approved-entry change; the approval records its own values).
			byPackage[entry.Package] = new
			continue
		}
		if len(changes) == 0 {
			continue
		}
		ev := audit.SystemEvent()
		ev.EventContext = audit.ContextPlatform
		ev.Action = catalogDisplayAction
		ev.ResourceType = "TEMPLATE_CATALOG_ENTRY"
		ev.ResourceID = entry.Package
		ev.ResourceDisplayName = entry.DisplayName
		ev.ResourceMetadata = map[string]any{"package": entry.Package, "family": entry.Family, "previousSerial": old.Serial, "serial": doc.Serial}
		ev.Changes = changes
		ev.Outcome = audit.OutcomeSuccess
		if _, err := s.db.C("auditEvent").InsertOne(tc, struct {
			ID string `json:"id"`
			audit.AuditEvent
		}{catalogDisplayAction + ":" + entry.Package + ":" + doc.Serial, ev}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) || pgdoc.IsDup(err) {
				continue
			}
			return err
		}
		byPackage[entry.Package] = new
	}
	listed := make(map[string]bool, len(doc.Entries))
	for _, entry := range doc.Entries {
		listed[entry.Package] = true
	}
	for pkg, d := range byPackage {
		if !listed[pkg] {
			continue // keep the baseline of a package the catalog no longer lists
		}
		if err := s.db.C(catalogDisplayCollection).Upsert(tc, d.Package, d); err != nil {
			return err
		}
	}
	return s.db.C(catalogCollection).Upsert(tc, catalogRow, state)
}
