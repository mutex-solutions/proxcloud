// Package cloud is the cloud-resource cache domain (the `cloudResource` table
// that mirrors provider state) + its history archive. This file defines the CloudResource
// document and the persistence/sync layer (the two-op optimistic findAndModify + the
// cloudResourceHistory soft-delete + the wasUserDeletedAfter recreation guard); the read
// side (counts) backs the project endpoints. Providers + the sync job reconcile it.
package cloud

import (
	"strings"
	"time"
)

// CloudResourceType values — the full set (in
// declaration order). `type` is the SOLE discriminator for the free-form `data` payload.
const (
	TypeServer               = "SERVER"
	TypeRunnerPool           = "RUNNER_POOL"    // maximum capacity, not the runner VMs as servers
	TypeRunnerJob            = "RUNNER_JOB"     // one archived usage total, not quota or an interval
	TypeRunnerStandby        = "RUNNER_STANDBY" // one billed window of an active pool's idle target: no quota, no machine
	TypeBaremetalServer      = "BAREMETAL_SERVER"
	TypeVolume               = "VOLUME"
	TypeVolumeBackup         = "VOLUME_BACKUP"
	TypeVolumeSnapshot       = "VOLUME_SNAPSHOT"
	TypeImage                = "IMAGE"
	TypeMedia                = "MEDIA" // project ISO storage, projected from the media library for billing only
	TypeKeypair              = "KEYPAIR"
	TypeDNSZone              = "DNS_ZONE"
	TypeKubernetesCluster    = "KUBERNETES_CLUSTER"
	TypeDatabaseCluster      = "DATABASE_CLUSTER"
	TypeSandbox              = "SANDBOX"          // gVisor sandbox (sandbox provider), billed per minute while running
	TypeSandboxSnapshot      = "SANDBOX_SNAPSHOT" // a sandbox's stored filesystem (pause, snapshot); billed per GB-hour (pause and snapshot, SB7)
	TypeFunction             = "FUNCTION"         // a serverless function (internal/cloud/function): one row per function, billed per minute while instances run
	TypeRegistry             = "REGISTRY"         // what a project has stored in the platform's container registry: one row per project and registry, billed per GB-hour
	TypeVault                = "VAULT"            // managed namespaces are never generic teardown targets
	TypeLoadBalancer         = "LOAD_BALANCER"
	TypeApp                  = "APP" // only its servers, disks and addresses are billed
	TypeFloatingIP           = "FLOATING_IP"
	TypeNetwork              = "NETWORK"
	TypeRouter               = "ROUTER"
	TypeBucket               = "BUCKET"
	TypePort                 = "PORT"
	TypeSecurityGroup        = "SECURITY_GROUP"
	TypeServerGroup          = "SERVER_GROUP"
	TypeSubnet               = "SUBNET"
	TypeApplicationCred      = "APPLICATION_CREDENTIAL"
	TypeUser                 = "USER"
	TypeCredential           = "CREDENTIAL"
	TypeStack                = "STACK"
	TypeShare                = "SHARE"
	TypeShareSnapshot        = "SHARE_SNAPSHOT"
	TypeShareNetwork         = "SHARE_NETWORK"
	TypeShareGroup           = "SHARE_GROUP"
	TypeShareSnapshotGroup   = "SHARE_SNAPSHOT_GROUP"
	TypeShareSecurityService = "SHARE_SECURITY_SERVICE"
	TypeVPNService           = "VPN_SERVICE"
	TypeVPNEndpointGroup     = "VPN_ENDPOINT_GROUP"
	TypeIKEPolicy            = "IKE_POLICY"
	TypeIPSecPolicy          = "IPSEC_POLICY"
	TypeIPSecSiteConnection  = "IPSEC_SITE_CONNECTION"
	TypeTrilioBackupTarget   = "TRILIO_BACKUP_TARGET"
	TypeTrilioWorkload       = "TRILIO_WORKLOAD"
	TypeTrilioSnapshot       = "TRILIO_SNAPSHOT"
	TypeTrilioRestore        = "TRILIO_RESTORE"
)

// FormerID is an external id a resource had from From (nil = since it exists) until Until. Between Until and the From of
// the next one, or externalIdSince, it is not known which of the two it had.
type FormerID struct {
	ExternalID string     `json:"externalId"`
	From       *time.Time `json:"from,omitempty"`
	Until      time.Time  `json:"until"`
}

// Info is the nested CloudResource.info.
type Info struct {
	CreatedAt *time.Time `json:"createdAt,omitempty"`
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
}

// CloudResource is the cloudResource collection document. `data` is a FREE-FORM
// sub-document (a bare, untyped object — no discriminated
// hierarchy; the shape is decided by `Type`, by convention, and decoded on demand), so it's
// modelled as map[string]any. `EphemeralData` is transient — the record builder drops it before
// persistence. There is NO optimistic-lock version field
// other than `UpdatedAt` (the OCC comparison key).
type CloudResource struct {
	ID string `json:"id,omitempty"`
	// UID and VolumeBillingID belong to the logical disk, not its current
	// provider projection. Only the volume identity transaction writes them.
	UID             string `json:"uid,omitempty"`
	VolumeBillingID string `json:"volumeBillingId,omitempty"`
	// VerifiedVolume is set only after the PVE inventory proof, never by JSON.
	VerifiedVolume   bool           `json:"-"`
	ProjectID        string         `json:"projectId,omitempty"`
	UserID           string         `json:"userId,omitempty"`
	ExternalID       string         `json:"externalId,omitempty"`
	ServiceID        string         `json:"serviceId,omitempty"`
	Type             string         `json:"type,omitempty"`
	PricePlan        any            `json:"pricePlan,omitempty"`
	Region           string         `json:"region,omitempty"`
	AvailabilityZone string         `json:"availabilityZone,omitempty"`
	Data             map[string]any `json:"data,omitempty"`
	// One-time secrets (keypair private key, generated password) returned to the caller exactly
	// once. Reaches the wire (json) but is never persisted: the storage record is built field-by-
	// field by toDbRecord, which does not copy this field (json:"-" would hide it from the wire too).
	EphemeralData map[string]any `json:"ephemeralData,omitempty"`
	CreatedAt     *time.Time     `json:"createdAt,omitempty"`
	UpdatedAt     *time.Time     `json:"updatedAt,omitempty"`
	Info          *Info          `json:"info,omitempty"`
	// PendingMigration is the migration ID holding this generation for quota but not billing.
	// Only the row checkpoint sets it. A refresh replaces Data, never this receipt.
	PendingMigration string `json:"pendingMigration,omitempty"`
	// HandedOverAt starts billing for a migrated server and its disks without changing CreatedAt.
	// Only confirmation sets it. Like PendingMigration, it survives inventory refreshes.
	HandedOverAt *time.Time `json:"handedOverAt,omitempty"`
	// PausedBySuspension: a suspension walk paused this VM, or is about to, and no resume has seen it back since. It is what tells
	// that pause from any other. Only MarkPausedBySuspension writes it: toDbRecord leaves it out, so a sync keeps it.
	PausedBySuspension bool `json:"pausedBySuspension,omitempty"`
	// DataSince is how old a resource's data is when that is older than its row: a disk a restore brought back dates
	// from the backup. Only SetRestored writes it, so a sync's update leaves it alone.
	DataSince *time.Time `json:"dataSince,omitempty"`
	// ExternalIDSince is when the resource took its current external id, on a row that followed a rename (a retyped disk).
	// Rename and move settlement write it; a sync's update leaves it alone.
	ExternalIDSince *time.Time `json:"externalIdSince,omitempty"`
	// FormerIDs are the external ids a volume had before the restores and moves of its server that gave its disk another one,
	// oldest first. A backup names the disk by the id of its time.
	FormerIDs []FormerID `json:"formerExternalIds,omitempty"`
	// RestoringSince is set while a backup is restored over the volume's server, and stays until it is proved which disk
	// holds the volume's data (Repo.FinishVolumeRestore). Until then nothing may write the row or act on its external id.
	RestoringSince *time.Time `json:"restoringSince,omitempty"`
	// PowerTask is the digest (pve.UPID.Digest) of the last power task Proxmox accepted for a SERVER row: a power
	// job writes its fault only while the row still carries its own task's digest, so a task from an earlier action
	// that ends later cannot overwrite the row after a newer action went through. A digest, not the UPID: a UPID
	// names the node and the PVE user, and this field is echoed in the tenant's JSON. Only SetPowerTask writes it:
	// toDbRecord leaves it out, so a sync or a refresh keeps it.
	PowerTask string `json:"powerTask,omitempty"`
	// MovingSince is set while the portal moves the resource to a new external id (a retype, an attach to another
	// server, a server's delete that keeps the volume). A sync that meanwhile finds the old id gone keeps the row, so
	// the move can carry it over. UID-bound disks never release this mark by age.
	MovingSince *time.Time `json:"movingSince,omitempty"`
	// DatabaseDisk is the last reading of how full the disk of a DATABASE_CLUSTER is (dbaas/diskuse.go), with the size and
	// the number of instances the row had then. Only SetDatabaseDisk writes it: toDbRecord leaves it out, so a refresh of
	// the list neither loses a newer reading nor brings an older one back. Clients get it by ShowDatabaseDisk.
	DatabaseDisk map[string]any `json:"databaseDisk,omitempty"`
	// Transient generation for a DBaaS inventory refresh. Never reconstructed from Data.
	ObservedDatabaseUID    string         `json:"-"`
	ObservedDatabaseTarget DatabaseTarget `json:"-"`
	ObservedClusterUID     string         `json:"-"`
	ObservedClusterTarget  DatabaseTarget `json:"-"`
	// Only registered database and Kubernetes delete transactions write these billing fields.
	DatabaseMeter *DatabaseDeleteMeter `json:"databaseDeleteMeter,omitempty"`
	ClusterMeter  *DatabaseDeleteMeter `json:"clusterDeleteMeter,omitempty"`
}

// BuildNamePrefix starts the name of a Proxmox clone whose server create has not finished (pve/building.go). A server
// create that runs as a job answers with a row whose external id has this form until the server exists.
const BuildNamePrefix = "pc-build-"

// PendingCreate reports a server or image not yet published: no VM stands behind it, or the create
// failed (status ERROR). Its external id is a build name, not a vmid. The sync keeps it, quota and billing skip it.
func (r *CloudResource) PendingCreate() bool {
	return (r.Type == TypeServer || r.Type == TypeImage) && strings.HasPrefix(r.ExternalID, BuildNamePrefix)
}

// CreationTime uses the immutable row time. Some legacy rows have only
// info.createdAt. On a pending build that is the request time, not creation.
func (r *CloudResource) CreationTime() *time.Time {
	if r.CreatedAt == nil && r.Info != nil && !r.PendingCreate() {
		return r.Info.CreatedAt
	}
	return r.CreatedAt
}

// MoveKeepFor bounds legacy move handling and the wait for a heavy copy, not a UID proof's lifetime.
const MoveKeepFor = 3 * time.Hour

// Moving reports whether the portal is moving the resource to a new external id (see MovingSince).
func (r *CloudResource) Moving(now time.Time) bool {
	return r.RestoringSince != nil || r.MovingSince != nil && (r.UID != "" || now.Sub(*r.MovingSince) < MoveKeepFor)
}

// ServerIsVolumeBacked recognizes both the platform marker and the legacy
// representation of a boot-from-volume server (an empty image reference).
// Deriving it from live data keeps billing and lifecycle guards correct when a
// notification or action replaces the free-form cache payload.
func ServerIsVolumeBacked(data map[string]any) bool {
	if data == nil {
		return false
	}
	if marked, _ := data["volumeBacked"].(bool); marked {
		return true
	}
	server, ok := data["server"].(map[string]any)
	if !ok || server == nil {
		return false
	}
	image, present := server["image"]
	if !present {
		return false
	}
	switch image := image.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(image) == ""
	case map[string]any:
		id, _ := image["id"].(string)
		return strings.TrimSpace(id) == ""
	default:
		return false
	}
}
