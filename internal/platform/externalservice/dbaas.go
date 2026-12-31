package externalservice

// dbaas.go — typed accessors for the "dbaas" Managed-Database provider kind
// (config.provider == "dbaas"; kamaji precedent). Document shape:
//
//	{
//	  "name": "DBaaS AZ1", "type": "CLOUD", "status": "PRIVATE",
//	  "config": {
//	    "provider": "dbaas",
//	    "regions":  {"az1": {}},
//	    "services": {"database": {"az1": true}},
//	    "argocd": {                        // delivery plane (kamaji pattern)
//	      "namespace":    "argocd",
//	      "project":      "proxcloud-dbaas", // AppProject guardrail
//	      "chartRepo":    "ghcr.io/mutex-solutions/charts",
//	      "chartName":    "database-cluster",
//	      "chartVersion": "0.1.0"          // pinned — never latest
//	    },
//	    "database": {
//	      "lbAddressPool":  "dbaas-services", // MetalLB pool every tenant-facing LB draws from
//	      "storageClasses": ["nvme"],        // optional customer-facing allowlist; `capacity` and
//	                                         // `capacity-*` (HDD tier) are never offered
//	      "limits":         {"maxCpu": 32, "maxMemoryGiB": 128, "maxStorageGiB": 2048}, // optional: a key absent or 0
//	                                         // takes the value shown here (dbaasLimits)
//	      "scheduling": {                    // optional
//	        "zoneKey":      "topology.kubernetes.io/zone", // replica spread key
//	        "antiAffinity": "required",    // or "preferred": instances may share a machine (database chart 0.6.2)
//	        "machines":     3,             // read with "preferred" only: how many database machines there are for
//	                                       // certain; fewer than the instances asked for refuses an older chart
//	        "nodeSelector": {"node-role": "database"},     // dedicated database node pool
//	        "tolerations":  [{"key": "dedicated", "operator": "Equal", "value": "database", "effect": "NoSchedule"}]
//	      },
//	      "egressFence": true,               // optional: pc-db-* pods reach only their namespace, kube-dns and
//	                                         // the API server (CiliumNetworkPolicy proxcloud-default-egress);
//	                                         // "public": also public IPv4 and the operator's backup store
//	      "backup": {                        // optional S3 object store; absent = backups off.
//	        "endpoint":     "http://s3.example.com:9000",  // WITH scheme; plain http works
//	        "bucket":       "dbaas-backups",
//	        "prefix":       "backups",
//	        "region":       "us-east-1",
//	        "pathStyle":    true,            // default true
//	        "caCertSecret": "",              // optional Secret (key ca.crt) on the DB cluster
//	        "platformManaged": true          // the internal store; only while the installation owns this provider
//	      },                                 // credentials: secret.backupAccessKey / backupSecretKey
//	      "engines": {                       // curated engine catalog (the ONLY engines offered).
//	        "postgresql": {"versions": ["16","17","18"], "default": "17", "replicas": [1,2,3]},
//	        "mariadb":    {"versions": ["11.8"], "default": "11.8", "replicas": [1,3], "closed": true}, // closed: off sale,
//	                                         // no new database but a restore; existing ones go on
//	        "valkey":     {"versions": ["9.0"], "default": "9.0", "replicas": [1,3], "beta": true}
//	      }                                  // ⚠ every version MUST have a key in the chart's
//	                                         // engineVersion→image map (_helpers.tpl) — an
//	                                         // unmapped version passes Validate and then hard-
//	                                         // fails the ArgoCD render. PostgreSQL 14 may stay
//	                                         // listed: a new database of it is refused (dbaas.VersionRetired)
//	      "mariadbStagingGi": 20             // optional, GiB: what one MariaDB backup or restore may use of a database
//	                                         // machine's system disk, half of that disk; absent = the chart's default
//	    },
//	    "namespacePlacement": {              // optional: pins every pod of pc-db-* to a node group through the
//	                                         // PodNodeSelector/PodTolerationRestriction namespace annotations
//	      "nodeSelector": {"node-restriction.kubernetes.io/proxcloud-node-group": "dbaas"},
//	      "tolerations":  [{"key": "proxcloud.io/node-group", "operator": "Equal", "value": "dbaas", "effect": "NoSchedule"}]
//	    }
//	  },
//	  "secret": {                          // encrypted at rest
//	    "kubeconfig":      "<db-cluster kubeconfig>",
//	    "backupAccessKey": "<s3 access key>",   // only with config.database.backup
//	    "backupSecretKey": "<s3 secret key>"
//	  }
//	}
//
// The databases run on OPS-owned nodes; the only tenant-facing artifact is the LB ingress IP
// (MetalLB, from the lbAddressPool services subnet), restricted by loadBalancerSourceRanges.

import (
	"context"
	"errors"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaascred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// IsDbaas reports whether this is a Managed-Database provider (config.provider == "dbaas").
func (e *ExternalService) IsDbaas() bool { return e.Provider() == "dbaas" }

func (e *ExternalService) DbaasRegion() string { return e.providerRegion() }

// PlatformInstallation is the managed-services installation that registered this provider, "" for none.
func (e *ExternalService) PlatformInstallation() string {
	return str(e.Config["platformInstallationId"])
}

// DataGoneKey is the config key a managed-services run writes on a provider whose data it has deleted for good, with the
// time (RFC 3339), and takes away when it builds the service again (DataGoneSince).
const DataGoneKey = "platformDataGoneAt"

// DataGoneSince reports a provider of a managed-services installation whose data is gone for good, and since when: a Remove
// that succeeded, or an apply that switched object storage off with the approval, has deleted it. Its rows ended then,
// nothing is asked of it, and a project attached to it can be deleted. Nothing else reads so: an outage writes nothing, and
// neither does a run that stopped half way. A sandbox provider has a mark of its own (SandboxOffSince).
func (e *ExternalService) DataGoneSince() (time.Time, bool) {
	if e.PlatformInstallation() == "" {
		return time.Time{}, false
	}
	since, err := time.Parse(time.RFC3339, str(e.Config[DataGoneKey]))
	return since, err == nil
}

// DbaasAutoscaleRefusal is why autoscale cannot be turned on for a database of this provider, as one sentence for the
// customer; "" when it can. A platform run installs no VerticalPodAutoscaler: the chart then renders an object the cluster
// does not know, its sync fails, and every later change of the database waits behind it. For a cluster an operator set
// up it stays a prerequisite (deploy/dbaas-cluster/README.md).
func (e *ExternalService) DbaasAutoscaleRefusal() string {
	if e.OwningInstallation() == "" {
		return ""
	}
	return "Autoscale is not offered at this location: the platform there does not come with the part that measures how much CPU and memory a database needs. Resize the database instead."
}

// dbaasBackupConfig assembles the operator-configured object store. The credentials come from
// the provider SECRET, never from config: they are as sensitive as the kubeconfig and must be
// stripped from admin reads by the same machinery. PlatformManaged is set only for a provider row
// still owned by a platform installation whose backup block asks for it (database.backup.platformManaged):
// raw JSON on an operator store never opts in.
func dbaasBackupConfig(db, cfg, secret map[string]any) dbaas.BackupConfig {
	b, _ := db["backup"].(map[string]any)
	if b == nil {
		return dbaas.BackupConfig{}
	}
	// Path-style defaults ON (RustFS, Ceph RGW); only an explicit false turns it off.
	pathStyle := true
	if v, ok := b["pathStyle"].(bool); ok {
		pathStyle = v
	}
	return dbaas.BackupConfig{
		// platformManaged also when it does not count: then the address is of an installation's store that the row lost.
		LimitedKeys:            b["platformManaged"] != true && str(b["adminApiUrl"]) != "",
		PlatformManaged:        b["platformManaged"] == true && (&ExternalService{Config: cfg}).OwningInstallation() != "",
		Endpoint:               str(b["endpoint"]),
		Bucket:                 str(b["bucket"]),
		Region:                 str(b["region"]),
		Prefix:                 str(b["prefix"]),
		PathStyle:              pathStyle,
		CACertSecret:           str(b["caCertSecret"]),
		InternalStoreNamespace: str(b["storeNamespace"]),
		AdminEndpoint:          str(b["adminApiUrl"]),
		CACert:                 str(b["caCert"]),
		AccessKey:              str(secret["backupAccessKey"]),
		SecretKey:              str(secret["backupSecretKey"]),
		AdminAccessKey:         str(secret["backupAdminAccessKey"]),
		AdminSecretKey:         str(secret["backupAdminSecretKey"]),
	}
}

// dbaasScheduling reads config.database.scheduling into cfg: how the replicas spread, plus the optional
// dedicated-node-pool selector and tolerations (placementOf).
func dbaasScheduling(db map[string]any, cfg *dbaas.Config) {
	block, _ := db["scheduling"].(map[string]any)
	cfg.ZoneKey, cfg.AntiAffinity, cfg.Machines = str(block["zoneKey"]), str(block["antiAffinity"]), intOf(block["machines"])
	cfg.NodeSelector, cfg.Tolerations = placementOf(block)
}

// namespacePlacement reads config.namespacePlacement, the same {nodeSelector, tolerations} block for a kamaji and a
// dbaas provider. Absent: an empty placement.
func namespacePlacement(cfg map[string]any) kamajik8s.NamespacePlacement {
	block, _ := cfg["namespacePlacement"].(map[string]any)
	nodeSelector, tolerations := placementOf(block)
	return kamajik8s.NamespacePlacement{NodeSelector: nodeSelector, Tolerations: tolerations}
}

// placementOf reads a {nodeSelector, tolerations} block, dropping blank selector entries. Tolerations are opaque
// toleration objects, passed on unchanged: in config.database.scheduling the API server refuses a bad one at that
// database's pod create; in config.namespacePlacement NamespacePlacement.Validate checks them when the provider is
// built, since a bad one there would refuse every pod in the namespace.
func placementOf(block map[string]any) (nodeSelector map[string]string, tolerations []map[string]any) {
	if ns, ok := block["nodeSelector"].(map[string]any); ok {
		for k, v := range ns {
			if s := str(v); k != "" && s != "" {
				if nodeSelector == nil {
					nodeSelector = map[string]string{}
				}
				nodeSelector[k] = s
			}
		}
	}
	if ts, ok := block["tolerations"].([]any); ok {
		for _, t := range ts {
			if m, ok := t.(map[string]any); ok && len(m) > 0 {
				tolerations = append(tolerations, m)
			}
		}
	}
	return nodeSelector, tolerations
}

// dbaasStorageClasses reads the customer-facing storage-class allowlist, dropping the capacity
// tier: a class named `capacity` / `capacity-*` is HDD-backed NFS and never offered to databases.
func dbaasStorageClasses(db map[string]any) []string {
	out := []string{}
	for _, c := range strList(db["storageClasses"]) {
		if !dbaas.CapacityClass(c) {
			out = append(out, c)
		}
	}
	return out
}

// dbaasLimits reads config.database.limits. A key that is absent or not above 0 takes its default maximum, the rule
// the sandbox limits follow: without it a provider registered with no limits let a tenant ask for any size. The
// limits bound the create, RESIZE, RESIZE_STORAGE, the SET_AUTOSCALE ceilings and the service's databaseLimits.
func dbaasLimits(limits map[string]any) dbaas.Limits {
	l := dbaas.Limits{MaxCPU: 32, MaxMemoryGiB: 128, MaxStorageGiB: 2048}
	for _, f := range []struct {
		v   *int
		key string
	}{{&l.MaxCPU, "maxCpu"}, {&l.MaxMemoryGiB, "maxMemoryGiB"}, {&l.MaxStorageGiB, "maxStorageGiB"}} {
		if n := intOf(limits[f.key]); n > 0 {
			*f.v = n
		}
	}
	return l
}

// DbaasConfig assembles the dbaas.Config for dbaas.New: the decrypted DB-cluster kubeconfig
// (secret.kubeconfig) + the argocd/database config blocks with their defaults.
func (e *ExternalService) DbaasConfig() dbaas.Config {
	argo, _ := e.Config["argocd"].(map[string]any)
	db, _ := e.Config["database"].(map[string]any)

	engines := map[string]dbaas.EngineOffer{}
	if es, ok := db["engines"].(map[string]any); ok {
		for name, raw := range es {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			offer := dbaas.EngineOffer{
				Versions: strList(m["versions"]),
				Default:  str(m["default"]),
			}
			if b, ok := m["beta"].(bool); ok {
				offer.Beta = b
			}
			offer.Closed = m["closed"] == true // a JSON bool only
			if rs, ok := m["replicas"].([]any); ok {
				for _, r := range rs {
					if n := intOf(r); n > 0 {
						offer.Replicas = append(offer.Replicas, n)
					}
				}
			}
			if len(offer.Versions) > 0 {
				engines[name] = offer
			}
		}
	}
	limits, _ := db["limits"].(map[string]any)
	cfg := dbaas.Config{
		Kubeconfig:         str(e.secretMap()["kubeconfig"]),
		Region:             e.DbaasRegion(),
		ArgoNamespace:      str(argo["namespace"]),
		ArgoProject:        str(argo["project"]),
		ChartRepo:          str(argo["chartRepo"]),
		ChartName:          str(argo["chartName"]),
		ChartVersion:       str(argo["chartVersion"]),
		LBAddressPool:      str(db["lbAddressPool"]),
		Backup:             dbaasBackupConfig(db, e.Config, e.secretMap()),
		StorageClasses:     dbaasStorageClasses(db),
		Limits:             dbaasLimits(limits),
		Engines:            engines,
		NamespacePlacement: namespacePlacement(e.Config),
		EgressFence:        db["egressFence"] == true || db["egressFence"] == dbaas.EgressPublic, // a JSON bool, or this word
		EgressPublic:       db["egressFence"] == dbaas.EgressPublic,
		MariaDBStagingGi:   intOf(db["mariadbStagingGi"]),
	}
	if raw, present := db["lifecycle"]; present {
		pin, _ := raw.(map[string]any)
		cfg.Lifecycle = &cloud.DatabaseTarget{Target: str(pin["target"]), Epoch: str(pin["epoch"]), ArgoNamespaceUID: str(pin["argoNamespaceUid"])}
	}
	dbaasScheduling(db, &cfg)
	cfg.PostgresRuntime = cfg.ResolvePostgresRuntime(db)
	if cfg.ArgoNamespace == "" {
		cfg.ArgoNamespace = "argocd"
	}
	if cfg.ChartName == "" {
		cfg.ChartName = "database-cluster"
	}
	return cfg
}

// DbaasService builds the Managed-Database service for this provider. With a platform-managed backup store the
// service creates each project's limited backup user once per (project, provider) and re-asserts it on the internal
// store on every use (dbaascred.Ensure, signed with the store's root credential from the provider's sealed secret),
// writing that project's keys into the per-database backup Secret; without cred, such a provider cannot create
// databases with backups. The same holds for an operator's store with config.database.backup.adminApiUrl, where the
// projects share the bucket (dbaascred.EnsureShared).
func (e *ExternalService) DbaasService(cred *dbaascred.Repo) (*dbaas.Service, error) {
	cfg := e.DbaasConfig()
	admin := client.ObjectStoreConfig{
		S3Endpoint: cfg.Backup.AdminEndpoint, AdminURL: cfg.Backup.AdminEndpoint, Region: cfg.Backup.Region,
		AdminAccessKey: cfg.Backup.AdminAccessKey, AdminSecretKey: cfg.Backup.AdminSecretKey, CABundle: cfg.Backup.CACert,
	}
	if cfg.Backup.PlatformManaged {
		cfg.BackupFiles = func(ctx context.Context, projectID, prefix string) ([]string, error) {
			return client.ListProjectBackupFiles(ctx, admin, cfg.Backup.Bucket, projectID, prefix)
		}
	}
	if cfg.Backup.LimitedKeys && cred != nil {
		cfg.SharedKey = func(ctx context.Context, projectID string, paths func(context.Context) ([]string, error)) (string, string, error) {
			return cred.EnsureShared(ctx, admin, projectID, e.ID, paths)
		}
	}
	if cfg.Backup.PlatformManaged && cred != nil {
		cfg.BackupKey = func(ctx context.Context, projectID string) (string, string, error) {
			return cred.Ensure(ctx, admin, cfg.Backup.Bucket, projectID, e.ID)
		}
		cfg.BackupProjects = func(ctx context.Context) ([]string, error) {
			return client.BackupProjects(ctx, admin, cfg.Backup.Bucket)
		}
		cfg.ExpireBackups = func(ctx context.Context, projectID string, folders []string, at time.Time) error {
			return cred.ExpireBackups(ctx, admin, cfg.Backup.Bucket, projectID, folders, at)
		}
	} else if cfg.Backup.PlatformManaged {
		cfg.BackupKey = func(context.Context, string) (string, string, error) {
			return "", "", errors.New("platform-managed database backups need the per-project credential store")
		}
	}
	return dbaas.New(cfg, e.ID)
}

// DbaasConfigNotes is what an operator should know about a stored dbaas config that the config itself does not say:
// the egress fence admits the platform's internal backup store only, so an operator-configured store behind the fence
// is named on the provider row (the Check of config.database.egressFence beside config.database.backup), and so is a
// store on which every database has the same key.
func DbaasConfigNotes(cfg map[string]any) []string {
	db, _ := cfg["database"].(map[string]any)
	backup := dbaasBackupConfig(db, cfg, nil)
	var notes []string
	public := db["egressFence"] == dbaas.EgressPublic
	fence := dbaas.Config{EgressFence: db["egressFence"] == true || public, EgressPublic: public, Backup: backup}
	if p := fence.BackupFenceProblem(); p != "" {
		notes = append(notes, p)
	}
	if !fence.EgressFence {
		notes = append(notes, noEgressFenceNote)
	}
	if b, _ := db["backup"].(map[string]any); backup.Enabled() && !backup.LimitedKeys && b["platformManaged"] != true {
		notes = append(notes, sharedBackupKeyNote)
	}
	return notes
}

const noEgressFenceNote = "config.database.egressFence is off or not set, so whoever administers a database here can reach the site's private network from it. " +
	"On a database cluster with Cilium apply deploy/dbaas-cluster/egress-rbac.yaml, then set it to \"public\" (docs/managed-dbaas.md)"

const sharedBackupKeyNote = "config.database.backup has no adminApiUrl, so the databases of all projects hold the same backup key, and it reaches the backups of every project. " +
	"On a RustFS store set adminApiUrl with secret.backupAdminAccessKey and secret.backupAdminSecretKey, and each project gets a key of its own. " +
	"For any other store the portal cannot make such keys: offer databases there only to projects that may see each other's backups"
