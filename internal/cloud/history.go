package cloud

import "time"

// History is the cloudResourceHistory archive record written on
// delete. `cloudResourceId` is the ORIGINAL CloudResource.id (the dedupe key for the
// idempotent archive). archive() copies only: cloudResourceId, region, serviceId, type,
// data, createdAt, handedOverAt, externalId, projectId (NOT pricePlan/ephemeralData). `deletedAt` is the
// archive timestamp (set at insert).
type History struct {
	// SourceSnapshotHash is the full row receipt from an atomic inventory archive.
	// Legacy/native archives omit it and cannot authorize orphan IP cleanup.
	SourceSnapshotHash string               `json:"sourceSnapshotHash,omitempty"`
	ID                 string               `json:"id,omitempty"`
	CloudResourceID    string               `json:"cloudResourceId,omitempty"`
	UID                string               `json:"uid,omitempty"`
	VolumeBillingID    string               `json:"volumeBillingId,omitempty"`
	ProjectID          string               `json:"projectId,omitempty"`
	ExternalID         string               `json:"externalId,omitempty"`
	ServiceID          string               `json:"serviceId,omitempty"`
	Type               string               `json:"type,omitempty"`
	Region             string               `json:"region,omitempty"`
	Data               map[string]any       `json:"data,omitempty"`
	CreatedAt          *time.Time           `json:"createdAt,omitempty"`
	HandedOverAt       *time.Time           `json:"handedOverAt,omitempty"`
	DeletedAt          *time.Time           `json:"deletedAt,omitempty"`
	DatabaseMeter      *DatabaseDeleteMeter `json:"databaseDeleteMeter,omitempty"`
	ClusterMeter       *DatabaseDeleteMeter `json:"clusterDeleteMeter,omitempty"`
}
