package dbaas

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/big"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// K8sAPI is the DB-cluster surface Service consumes — implemented by *kamajik8s.Client,
// fake-able in tests.
type K8sAPI interface {
	EnsureNamespace(ctx context.Context, name string, labels, annotations map[string]string) error
	GetNamespace(ctx context.Context, name string) (map[string]any, error)
	DeleteNamespace(ctx context.Context, name string) error
	ApplySecret(ctx context.Context, ns, name string, stringData map[string]string, labels, annotations map[string]string) error
	PatchSecretData(ctx context.Context, ns, name string, stringData map[string]string) error
	ApplyNetworkPolicy(ctx context.Context, np map[string]any) error
	ApplyCR(ctx context.Context, group, version, plural string, obj map[string]any) error
	GetSecretData(ctx context.Context, ns, name string) (map[string][]byte, error)
	ListSecrets(ctx context.Context, ns, labelSelector string) ([]map[string]any, error)
	ListSecretsAllNamespaces(ctx context.Context, labelSelector string) ([]map[string]any, error)
	DeleteSecret(ctx context.Context, ns, name string) error
	ApplyApplication(ctx context.Context, app map[string]any) error
	GetApplication(ctx context.Context, ns, name string) (map[string]any, error)
	EndSync(ctx context.Context, ns, name, startedAt string) error
	ListApplications(ctx context.Context, ns, labelSelector string) ([]map[string]any, error)
	DeleteApplication(ctx context.Context, ns, name string) error
	DeleteApplicationUID(ctx context.Context, ns, name, uid string) error
	DeleteCR(ctx context.Context, group, version, plural, ns, name string) error
	MergePatchCR(ctx context.Context, group, version, plural, ns, name string, patch map[string]any) (map[string]any, error)
	GetService(ctx context.Context, ns, name string) (map[string]any, error)
	GetServiceForCleanup(ctx context.Context, ns, name string) (map[string]any, error)
	ListServices(ctx context.Context, ns string) ([]map[string]any, error) // complete or an error
	GetVPA(ctx context.Context, ns, name string) (map[string]any, error)
	ListCRs(ctx context.Context, group, version, plural, ns, labelSelector string) ([]map[string]any, error)
	ListPods(ctx context.Context, ns, labelSelector string) ([]map[string]any, error)
	PodLogs(ctx context.Context, ns, pod, container string, tailLines int) (string, error)
	GetCore(ctx context.Context, plural, ns, name string) (map[string]any, error)
	DeleteCoreUID(ctx context.Context, plural, ns, name, uid string) error
	DeleteCoreRevision(ctx context.Context, plural, ns, name, revision string) error
	MergePatchCore(ctx context.Context, plural, ns, name string, patch map[string]any) error
	DryRunMergePatchCore(ctx context.Context, plural, ns, name string, patch map[string]any) error
}

// defaultFinalizeGrace: a marker secret younger than this is never treated as an orphan. Closes
// the create-race: CreateDatabase applies the marker BEFORE the Application, so a concurrent
// finalize pass could otherwise see a fresh secret with no Application — the exact signature of
// a finished delete cascade — and reap the database's secrets mid-create.
const defaultFinalizeGrace = 30 * time.Minute

// Service drives one dbaas provider (one DB cluster). Built per external service via New
// (live) or NewWithAPI (tests).
type Service struct {
	api           K8sAPI
	cfg           Config
	serviceID     string
	finalizeGrace time.Duration
	textOrder     textOrderCheck
	optionUse     optionUseCheck
	roles         userRoles
	rebuilds      *ImageRebuilds
	actionDB      *pgdoc.DB
	cleanup       CleanupStore
	blockedRanges func(context.Context) ([]string, error)
}

// SetActionDB shares the cluster lock across portal replicas. An Application's
// resourceVersion alone cannot serialize a SQL change with an image change.
func (s *Service) SetActionDB(db *pgdoc.DB) { s.actionDB = db }

// New builds a live Service from the provider config.
func New(cfg Config, serviceID string) (*Service, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	kc, err := kamajik8s.NewPlatform(cfg.Kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("dbaas: db-cluster kubeconfig: %w", err)
	}
	return NewWithAPI(kc, cfg, serviceID), nil
}

// NewWithAPI builds a Service over a fake API (tests).
func NewWithAPI(api K8sAPI, cfg Config, serviceID string) *Service {
	return &Service{api: api, cfg: cfg, serviceID: serviceID, finalizeGrace: defaultFinalizeGrace, textOrder: pgTextOrder, optionUse: pgOptionUse, roles: pgUserRoles}
}

// Config exposes the provider config (read-only use: engine catalog, chart pin, limits).
func (s *Service) Config() Config { return s.cfg }

// EnsureProjectNamespace creates/labels the project's namespace on the DB cluster and stamps
// the namespace-wide default-deny NetworkPolicy — the dbaas bootstrap leg (BootstrapDbaasOnto).
// The default-deny lives HERE, not in the chart: multiple releases share one pc-* namespace and
// would collide on its name, and the isolation promise must hold for any pod that ever lands in
// the namespace, not only chart-rendered ones. The chart's per-database policy then opens the
// engine-specific holes. With a NamespacePlacement the namespace's pods are pinned to the dbaas node group, and with
// EgressFence their egress is fenced too (egressFencePolicy).
func (s *Service) EnsureProjectNamespace(ctx context.Context, projectID string) error {
	ns := NamespaceFor(projectID)
	labels := map[string]string{
		LabelProject:   projectID,
		LabelService:   s.serviceID,
		LabelManagedBy: ManagedByValue,
	}
	annotations := s.cfg.NamespacePlacement.Annotations()
	if annotations != nil {
		labels[kamajik8s.LabelPlatformRole] = "dbaas"
	}
	if err := s.api.EnsureNamespace(ctx, ns, labels, annotations); err != nil {
		return err
	}
	if err := s.api.ApplyNetworkPolicy(ctx, map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "NetworkPolicy",
		"metadata": map[string]any{
			"name":      "proxcloud-default-deny",
			"namespace": ns,
			"labels": map[string]any{
				LabelProject:   projectID,
				LabelService:   s.serviceID,
				LabelManagedBy: ManagedByValue,
			},
		},
		"spec": map[string]any{
			"podSelector": map[string]any{},
			"policyTypes": []any{"Ingress"},
		},
	}); err != nil {
		return err
	}
	return s.fence(ctx, projectID)
}

// EgressFencePolicyName is the namespace-wide egress allow-list config.database.egressFence stamps. Turning the key
// off later does not delete it: a fence left in place fails closed, and the policy is removed by hand.
const EgressFencePolicyName = "proxcloud-default-egress"

// kubeAPIServerPort is where the API server listens on its nodes. Cilium matches the port after the kubernetes
// Service is translated, and the API server's identity covers its whole node address, so without the port the fence
// would let a database pod reach that node's kubelet (10250) and etcd (2379) too.
const kubeAPIServerPort = "6443"

// egressFencePolicy is the CiliumNetworkPolicy that lets the pods of a project's database namespace reach only that
// namespace (replication, poolers), kube-dns, and the API server, which the CloudNativePG instance manager needs, plus
// with platformBackup the platform's internal object store (the installation's internal store namespace, port 9000)
// where the barman-cloud instance sidecar in the database pod runs WAL archiving, base backups and restores, and the
// CNPG barman-cloud plugin server (cnpg-system, port 9090). The server is the CNPG-I lifecycle endpoint the CNPG
// operator calls; the instance-side sidecar talks to the API server and the store directly, so the database pods are
// not known to call it. The rule is kept until the lab drill traces the path end to end (see the changelog fragment).
// All else is dropped: kamaji-etcd, every kubelet, the PVE API, ArgoCD, the tenant store and the internet. A Cilium
// policy, because a NetworkPolicy ipBlock cannot name the API server's node addresses on Cilium. The store rule serves
// the database pods and the backup and restore Jobs of every engine, which all run in this namespace. It does not cover
// an operator that calls the store itself, from its own namespace: the store's ingress fence (StoreFencePolicy) refuses
// the Percona operator, which checks every restore there. The rules of egressFence "public",
// an operator's store among them, come in more (publicEgress).
func egressFencePolicy(projectID, serviceID string, cfg Config, more ...any) map[string]any {
	egress := []any{
		map[string]any{"toEndpoints": []any{map[string]any{}}},
		map[string]any{
			"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
				"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s:k8s-app": "kube-dns",
			}}},
			"toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "53", "protocol": "ANY"}}}},
		},
		map[string]any{
			"toEntities": []any{"kube-apiserver"},
			"toPorts":    []any{map[string]any{"ports": []any{map[string]any{"port": kubeAPIServerPort, "protocol": "TCP"}}}},
		},
	}
	if cfg.Backup.PlatformManaged && cfg.Backup.InternalStoreNamespace != "" {
		// The internal store's RustFS Service, port 9000 only. The store's own ingress fence admits namespaces
		// labelled proxcloud.io/platform-role: dbaas (StoreFencePolicy), which the provider's namespace placement
		// stamps on every pc-db-* namespace.
		egress = append(egress,
			map[string]any{
				"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
					"k8s:io.kubernetes.pod.namespace": cfg.Backup.InternalStoreNamespace,
				}}},
				"toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": InternalStorePort, "protocol": "TCP"}}}},
			})
	}
	if cfg.Backup.PlatformManaged && cfg.Backup.InternalStoreNamespace != "" || cfg.EgressPublic && cfg.Backup.Enabled() {
		egress = append(egress,
			// The CloudNativePG barman-cloud plugin server (CNPG-I lifecycle endpoint, port 9090): the CNPG operator
			// calls it; the instance sidecar in the database pod runs backups and restores locally. Kept until the
			// lab drill traces the path end to end.
			map[string]any{
				"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
					"k8s:io.kubernetes.pod.namespace": BarmanNamespace,
				}}},
				"toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": BarmanPluginPort, "protocol": "TCP"}}}},
			})
	}
	return map[string]any{
		"apiVersion": "cilium.io/v2",
		"kind":       "CiliumNetworkPolicy",
		"metadata": map[string]any{
			"name":      EgressFencePolicyName,
			"namespace": NamespaceFor(projectID),
			"labels": map[string]any{
				LabelProject:   projectID,
				LabelService:   serviceID,
				LabelManagedBy: ManagedByValue,
			},
		},
		"spec": map[string]any{
			"endpointSelector": map[string]any{},
			"egress":           append(egress, more...),
		},
	}
}

// CreateDatabase provisions one database: marker secret FIRST (the durable record), then the
// proxcloud-owned auth secret for engines that need one, then the Application CR. Marker-first
// ordering is load-bearing: with the marker already applied, any half-finished create converges
// via FinalizeOrphans (the 30-minute grace guards the mid-create window). Returns the initial
// cached data payload (status PENDING until the first sync reads real health).
func (s *Service) CreateDatabase(ctx context.Context, spec DatabaseSpec) (map[string]any, error) {
	if s.cfg.Lifecycle != nil {
		return nil, cloud.ErrDatabaseRegistration
	}
	return s.createDatabase(ctx, spec, nil)
}

func (s *Service) createDatabase(ctx context.Context, spec DatabaseSpec, creation *databaseCreation) (map[string]any, error) {
	if err := spec.Validate(s.cfg); err != nil {
		return nil, err
	}
	if spec.Engine == EnginePostgreSQL && spec.RestoreFrom != nil {
		rebuild, release, err := s.imageChange(ctx, spec.RestoreFrom.SourceID)
		if err != nil {
			return nil, err
		}
		defer release()
		from, err := s.restoreSourceSettings(ctx, *spec.RestoreFrom, rebuild)
		if err != nil {
			return nil, err
		}
		if !postgresRuntimeFits(from.Runtime, spec.Version, from.OSBase, s.cfg.ChartVersion) ||
			from.Runtime["extensions"] != nil && !s.cfg.placesOnAMD64() {
			return nil, conflict("restore: at that time the source had query statistics, pgAudit or a package (PostGIS, pg_cron) that this location cannot start. It needs PostgreSQL 18 on the standard-trixie image, database chart 0.7.5 or later (0.8.0 for pgAudit and packages), and for packages Linux amd64 machines, an image pinned by digest and a valid pg_cron database name")
		}
		spec.RestoreFrom = &from
	}
	var rootPassword string
	if spec.Engine == EngineMariaDB {
		var err error
		if rootPassword, err = s.mariaDBRestoreSettings(ctx, &spec); err != nil {
			return nil, err
		}
	}
	// The apply below would overwrite the Application of another project's database with the same random id. The
	// registered path has looked already.
	if creation == nil {
		app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, spec.ID)
		if err != nil {
			return nil, fmt.Errorf("dbaas: check that the id is free: %w", err)
		}
		if app != nil {
			return nil, conflict("The new database got an id that is in use. Try again")
		}
	}
	// The platform's store is asked to make the project's backup user here, before anything is written: a store that is
	// away then leaves nothing behind.
	var backupAccess, backupSecret string
	if s.cfg.BacksUp(spec.Engine) {
		var err error
		ids := []string{spec.ID}
		if spec.RestoreFrom != nil {
			ids = append(ids, spec.RestoreFrom.SourceID) // the caller proved it is this project's (CheckRestoreSource)
		}
		if backupAccess, backupSecret, err = s.backupKeys(ctx, spec.ProjectID, ids...); err != nil {
			if spec.RestoreFrom != nil {
				return nil, restoreStoreAway().WithCause(err)
			}
			return nil, err
		}
	}
	ns := NamespaceFor(spec.ProjectID)
	if spec.BeforeWrite != nil {
		spec.BeforeWrite()
	}
	if err := s.EnsureProjectNamespace(ctx, spec.ProjectID); err != nil {
		return nil, fmt.Errorf("dbaas: ensure namespace: %w", err)
	}
	// The marker secret is the only k8s-side object that outlives the Application, so the sweep
	// keys on it (kamaji cloud-credentials precedent).
	if creation != nil {
		if err := creation.start(ctx, s, spec); err != nil {
			return nil, err
		}
	} else if err := s.applyMarker(ctx, spec.ProjectID, spec.ID, spec.Engine); err != nil {
		return nil, err
	}
	// App-credential secret for engines whose operator does not mint one (mariadb, valkey).
	// ProxCloud-owned and OUTSIDE the Application: a chart-generated password would re-roll on
	// every ArgoCD render, and values must never carry secrets.
	if NeedsAuthSecret(spec.Engine) {
		password, err := generatePassword()
		if err != nil {
			return nil, err
		}
		if err := s.api.ApplySecret(ctx, ns, AuthSecretName(spec.ID),
			map[string]string{"password": password}, s.passwordLabels(spec.ProjectID, spec.Engine), nil); err != nil {
			return nil, fmt.Errorf("dbaas: apply auth secret: %w", err)
		}
	}
	// The operator takes the password that is there and makes one only when there is none (generate: true in the chart).
	if rootPassword != "" {
		if err := s.api.ApplySecret(ctx, ns, RootSecretName(spec.ID),
			map[string]string{"password": rootPassword},
			map[string]string{LabelProject: spec.ProjectID, LabelService: s.serviceID, LabelManagedBy: ManagedByValue},
			nil); err != nil {
			return nil, fmt.Errorf("dbaas: apply root secret: %w", err)
		}
	}
	// Object-store credentials. The condition MUST mirror BuildValues' backup block: whenever
	// the values wire an object store, the Secret those CRs name has to exist — otherwise CNPG
	// fails every backup AND continuous WAL archiving with `secrets "<id>-backup-s3" not found`,
	// silently, from the moment the database comes up. A restoring database also reads the
	// object store during BOOTSTRAP, so this has to land before the Application does.
	if s.cfg.BacksUp(spec.Engine) {
		if err := s.writeBackupSecret(ctx, spec.ProjectID, spec.ID, backupAccess, backupSecret); err != nil {
			return nil, err
		}
	}
	values := BuildValues(s.cfg, spec)
	app := BuildApplication(s.cfg, spec, s.serviceID, s.cfg.ChartVersion, values)
	if creation != nil {
		return creation.finish(ctx, s, app)
	}
	if err := s.api.ApplyApplication(ctx, app); err != nil {
		return nil, fmt.Errorf("dbaas: apply application: %w", err)
	}
	return databaseData(app, &databaseSource{svc: s, projectID: spec.ProjectID, dbID: spec.ID}), nil
}

func (s *Service) applyMarker(ctx context.Context, projectID, dbID, engine string) error {
	if err := s.api.ApplySecret(ctx, NamespaceFor(projectID), MarkerSecretName(dbID), nil,
		map[string]string{LabelProject: projectID, LabelService: s.serviceID, LabelManagedBy: ManagedByValue},
		map[string]string{AnnotationEngine: engine}); err != nil {
		return fmt.Errorf("dbaas: apply marker: %w", err)
	}
	return nil
}

// restoreSourceSettings reads what a restored database must share with its source: the OS base (PostgresOSBase),
// max_connections and what it loaded at the restored time (postgresRuntimeAt). Without the answer nothing is created.
//
// Of the settings PostgreSQL compares during recovery ("Hot Standby", Administrator's Overview), max_connections is the
// only one a customer can change (engineParams). It is the value set last: the log may hold a higher one that was
// lowered again since the base backup, and recovery then still pauses.
func (s *Service) restoreSourceSettings(ctx context.Context, from RestoreSource, rebuild imageRebuild) (RestoreSource, error) {
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, from.SourceID)
	if err != nil {
		return RestoreSource{}, fmt.Errorf("dbaas: read the source database: %w", err)
	}
	if app == nil {
		return RestoreSource{}, conflict("restore: the source database is gone")
	}
	// Once the hold expires, a restore can start before the worker has cleared the old order and advanced the cutoff.
	// Until that checkpoint even a target after the initial check still needs the old image.
	base := ""
	if rebuild.Phase == "wait" && rebuild.UID == digStr(app, "metadata", "uid") {
		// Without an end, recovery reads the archive as far as it goes by then: the rebuilt indexes would be on the old image.
		if target, err := time.Parse(time.RFC3339, from.TargetTime); err != nil || target.After(time.Now()) {
			return RestoreSource{}, conflict("restore: the system image of the source database is being updated. Restore to a time that has passed, or wait until the update is over")
		}
	} else {
		base, err = s.restoreOSBase(ctx, app, from)
		if err != nil {
			return RestoreSource{}, err
		}
	}
	if base != "" && !chartReadsOSBase(s.cfg.ChartVersion) {
		return RestoreSource{}, errChartWithoutOSBase
	}
	from.OSBase, from.MaxConnections = base, ""
	if from.Runtime, err = postgresRuntimeAt(app, from.TargetTime); err != nil {
		return RestoreSource{}, err
	}
	// Never below the default: without a value of the copy, recovery runs with the one in the base backup, which can be
	// lower than what the log asks for. Absent or plain digits, never less than PostgreSQL reads: the portal stored 200.0
	// and 2e2 before v0.15.0, and CloudNativePG fails a restore on them.
	stored := digStr(app, "spec", "source", "helm", "valuesObject", "postgresql", "parameters", "max_connections")
	if n, err := strconv.ParseFloat(strings.TrimSpace(stored), 64); err == nil && n <= postgresMaxConnections {
		from.MaxConnections = strconv.Itoa(int(max(math.Ceil(n), postgresDefaultMaxConnections)))
	}
	return from, nil
}

// restoreOSBase is the OS base a restored database must run on: the source's, or the old one for a time before the source
// was found fit for its present one (UpdateSystemImage), when an index that was dropped for that is still there.
func (s *Service) restoreOSBase(ctx context.Context, source map[string]any, from RestoreSource) (string, error) {
	base := postgresOSBase(source)
	if !movedSystemImage(source) {
		return base, nil
	}
	since, err := time.Parse(time.RFC3339, digStr(source, "metadata", "annotations", osBaseSinceAnnotation))
	if err != nil {
		return "", fmt.Errorf("dbaas: %s of the source database: %w", osBaseSinceAnnotation, err)
	}
	if from.TargetTime != "" {
		target, err := time.Parse(time.RFC3339, from.TargetTime)
		if err != nil {
			return "", err // Validate has refused it
		}
		if target.Before(since) {
			return "", nil
		}
	}
	// Until the switch the old image still writes, and the end of the archive can lie before the look.
	pods, err := s.api.ListPods(ctx, digStr(source, "spec", "destination", "namespace"), "")
	if err != nil {
		return "", err
	}
	if old, _, _ := systemImageState(source, pods); old {
		return "", conflict("restore: the system image of the source database is being updated. Wait until it is, or restore to a time before " + since.Format(time.RFC3339))
	}
	return base, nil
}

// mariaDBRestoreSettings reads the source's profile and root login before provisioning anything.
// A physical backup brings its accounts, but not the server's startup settings.
func (s *Service) mariaDBRestoreSettings(ctx context.Context, spec *DatabaseSpec) (string, error) {
	if spec.RestoreFrom == nil {
		return generatePassword()
	}
	source := spec.RestoreFrom.SourceID
	app, err := s.restoreSource(ctx, spec.Engine, spec.ProjectID, source)
	if err != nil {
		return "", fmt.Errorf("dbaas: read the source database: %w", err)
	}
	if !s.ownsDatabaseApp(app, spec.ProjectID, source) {
		return "", conflict("restore: the source database is gone or no longer belongs to this location and project")
	}
	values := appValues(app)
	if digStr(values, "engine") != spec.Engine || digStr(values, "engineVersion") != spec.Version {
		return "", conflict("restore: the MariaDB source version does not match the target")
	}
	profile, err := mariaDBPlugins(values)
	if err != nil || profile != nil && (s.cfg.MariaDBPluginChoices(spec.Engine, spec.Version) == nil || mariaDBPluginParameterConflict(values)) {
		return "", conflict("restore: the target must support the source's MariaDB plugin profile on the pinned 11.8.10 amd64 image and database chart 0.8.0 or later")
	}
	spec.mariaDBRestorePlugins = profile
	data, err := s.api.GetSecretData(ctx, NamespaceFor(spec.ProjectID), RootSecretName(source))
	if err != nil {
		return "", fmt.Errorf("dbaas: read the source database: %w", err)
	}
	password := string(data["password"])
	if password == "" {
		return "", conflict("restore: the root password of the source database is not there, and its backups work only with it, so nothing was created. A backup can be restored only while the database it was taken from exists")
	}
	if spec.Replicas > 1 {
		at, ok := mariaDBFileTime(spec.RestoreFrom.BackupName)
		if !ok {
			at = time.Now()
		}
		if limit := mariaDBRestoreLimit(app, at); limit > 0 {
			return "", httpx.BadRequest(fmt.Sprintf("restore: this backup can be restored into %d instance only, not into %d. It was taken while the database had one instance, or it is not known that it had more. A database with one instance keeps no binary log, so its backup has no position from which more instances could follow", limit, spec.Replicas))
		}
	}
	return password, nil
}

// scaleSettles is how long after a change of the number of instances a backup may still be one of the time before.
const scaleSettles = time.Hour

// mariaDBRestoreLimit is the most instances that a backup of a MariaDB database whose run started at can be restored
// into, 0 without a limit. The file does not say how many instances there were. A database made since v0.18.0 keeps the
// number it was made with. An older one may have been scaled, so what ArgoCD applied around that time decides, and a time
// from before its history (ten syncs) counts as one instance: such a restore would be billed and never be ready.
//
// The history has only syncs that succeeded, and one that failed may have scaled the database before it did. So the sync
// after that time, or without one what is asked for now, must have several instances too. A database that was scaled to
// one and back in between, without a sync that succeeded, leaves no trace.
func mariaDBRestoreLimit(app map[string]any, at time.Time) int {
	instances := func(source any) int {
		m, _ := source.(map[string]any)
		n, _ := positiveWholeNumber(dig(m, "helm", "valuesObject", "instances"))
		return n
	}
	if made, _ := strconv.Atoi(digStr(app, "metadata", "annotations", AnnotationInstances)); made > 0 && made == instances(dig(app, "spec", "source")) {
		if made > 1 {
			return 0
		}
		return 1
	}
	several, next := false, dig(app, "spec", "source")
	history, _ := dig(app, "status", "history").([]any) // the oldest first
	for _, raw := range history {
		sync, _ := raw.(map[string]any)
		done, err := time.Parse(time.RFC3339, digStr(sync, "deployedAt"))
		if err != nil {
			return 1
		}
		if done.After(at.Add(scaleSettles)) {
			next = sync["source"]
			break
		}
		more := instances(sync["source"]) > 1
		if done.After(at.Add(-scaleSettles)) && !more {
			return 1
		}
		if first, _ := sync["id"].(float64); !done.After(at.Add(-scaleSettles)) || sync["id"] != nil && first == 0 {
			several = more // the state at that time; the very first sync has none before it
		}
	}
	if several && instances(next) > 1 {
		return 0
	}
	return 1
}

// restoreSource is the Application of a restore's source, nil without one. A MariaDB database that was deleted is still a
// source until the sweep has taken its secrets: its backups are in the store, its root password is there, and its marker
// has the Application as it was when the delete was asked for.
func (s *Service) restoreSource(ctx context.Context, engine, projectID, id string) (map[string]any, error) {
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, id)
	if err != nil || engine != EngineMariaDB || app != nil && dig(app, "metadata", "deletionTimestamp") == nil {
		return app, err
	}
	marker, err := s.api.GetSecretData(ctx, NamespaceFor(projectID), MarkerSecretName(id))
	if err != nil || len(marker[markerApplication]) == 0 {
		return nil, err
	}
	var kept map[string]any
	if err := json.Unmarshal(marker[markerApplication], &kept); err != nil {
		return nil, fmt.Errorf("the Application kept on marker %s: %w", MarkerSecretName(id), err)
	}
	return kept, nil
}

// passwordLabels are the labels of a Secret with a password that can change later. mariadb-operator and CloudNativePG
// follow a change only of a Secret with a label of theirs; without it, they read the password again at some later time (10
// hours or more for mariadb-operator), and until then the old one works and the new one does not.
func (s *Service) passwordLabels(projectID, engine string) map[string]string {
	labels := map[string]string{LabelProject: projectID, LabelService: s.serviceID, LabelManagedBy: ManagedByValue}
	switch engine {
	case EngineMariaDB:
		labels[labelMariaDBWatch] = ""
	case EnginePostgreSQL:
		labels[labelCNPGReload] = "true"
	}
	return labels
}

// errChartWithoutOSBase refuses to render a database on Debian 13 with a chart that only knows Debian 11 images.
var errChartWithoutOSBase = httpx.NewError(http.StatusConflict, http.StatusConflict,
	"the provider's database chart is older than this database's system image; pin database-cluster 0.6.0 or later first")

// DeleteDatabase removes the database: the Application delete (the resources-finalizer
// cascades the rendered chart, LB Service included), then the object of the engine's operator
// (deleteEngineObject). The marker secret deliberately STAYS —
// the orphan sweep reaps it and the auth secret once the cascade has finished.
// Idempotent; ownership-guarded like kamaji.
//
// ArgoCD starts the cascade only once no sync runs, and the first sync of a database that never gets healthy does not
// end by itself (backups wait in a later sync wave), so a running one is ended.
//
// The wish is noted on the marker first: the sweep deletes the volumes of a MariaDB database for that note alone. A delete
// that answers an error may have arrived all the same, and another one may be under way, so the note stays; when the
// database goes on, the sweep takes it back (dropStaleNote).
func (s *Service) DeleteDatabase(ctx context.Context, projectID, dbID string) error {
	if s.cfg.Lifecycle != nil {
		return cloud.ErrDatabaseRegistration
	}
	return s.deleteDatabase(ctx, projectID, dbID, "")
}

func (s *Service) deleteDatabase(ctx context.Context, projectID, dbID, rowID string) error {
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
	if err != nil {
		return err
	}
	if app != nil && !managedBy(app) {
		return fmt.Errorf("dbaas: database %s is not managed by proxcloud — refusing to delete: %w", dbID, cloud.ErrDatabaseRegistration)
	}
	var binding *cloud.DatabaseCleanup
	var revision string
	if rowID != "" {
		binding, revision, err = s.bindCleanup(ctx, projectID, dbID, rowID, app)
		if err != nil {
			return err
		}
		if app == nil && binding != nil {
			return s.endRebuild(ctx, projectID, dbID)
		}
	}
	if err := s.noteDelete(ctx, projectID, dbID, app, binding, revision); err != nil {
		return fmt.Errorf("dbaas: note the delete: %w", err)
	}
	if app != nil {
		if err := s.cascadeInBackground(ctx, app, dbID); err != nil {
			return err
		}
		if binding != nil {
			err = s.api.DeleteApplicationUID(ctx, s.cfg.ArgoNamespace, dbID, binding.ApplicationUID)
		} else {
			err = s.api.DeleteApplication(ctx, s.cfg.ArgoNamespace, dbID)
		}
		if err != nil {
			return fmt.Errorf("dbaas: delete application: %w", err)
		}
		if binding != nil {
			// A UID-conditioned DELETE also succeeds on 404. Do not act on a
			// stale snapshot of a sync or engine in that case.
			app, err = s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
			if err != nil {
				return err
			}
			if app != nil && (s.checkCleanupApplication(binding, app) != nil || dig(app, "metadata", "deletionTimestamp") == nil) {
				return errCleanupIdentity
			}
		}
		if app != nil {
			s.endSync(ctx, app, dbID)
			s.deleteEngineObject(ctx, app, NamespaceFor(projectID), dbID)
		}
	}
	if app == nil || digStr(appValues(app), "engine") == EnginePostgreSQL {
		return s.endRebuild(ctx, projectID, dbID)
	}
	return nil
}

// deleteEngineObject deletes the object that the engine's operator runs the database from. ArgoCD comes to it last: it
// deletes the highest sync wave first, and that is where the customer's databases, users and grants are. Their finalizers
// wait for a server that takes the change, which a database that is not ready does not, and they end once this object is
// gone (mariadb-operator 26.10, CloudNativePG 1.30). CloudNativePG's also wait while a client is connected to such a
// database. The chart renders nothing like it for valkey.
//
// Only for an Application that is being deleted because the portal was asked to, and only the object that this Application
// made: with the object of a PostgreSQL database go its volumes, and a namespace that was restored beside the first one has
// a copy of the marker. A sync that still ran can make it again once, and the sweep then deletes it again, so a failure is
// not the caller's.
func (s *Service) deleteEngineObject(ctx context.Context, app map[string]any, ns, dbID string) {
	if digStr(app, "spec", "destination", "namespace") != ns || digStr(appValues(app), "proxcloud", "resourceId") != dbID {
		return
	}
	var err error
	switch digStr(appValues(app), "engine") {
	case EngineMariaDB:
		err = s.api.DeleteCR(ctx, "k8s.mariadb.com", "v1alpha1", "mariadbs", ns, dbID)
	case EnginePostgreSQL:
		err = s.api.DeleteCR(ctx, "postgresql.cnpg.io", "v1", "clusters", ns, dbID)
	}
	if kamajik8s.Forbidden(err) {
		slog.WarnContext(ctx, "dbaas: a deleted database that is not ready, or that clients are still connected to, can go on running: this cluster's access rules do not let the portal delete the object of its operator. Update the platform, or apply deploy/dbaas-cluster/rbac.yaml again on a cluster of your own",
			"database", dbID, "namespace", ns)
	} else if err != nil {
		slog.WarnContext(ctx, "dbaas: the object of a deleted database's operator was not deleted, the next sweep tries again", "database", dbID, "namespace", ns, "error", err)
	}
}

// cascadeInBackground makes ArgoCD delete a MariaDB database without waiting for what its objects own. For several
// instances mariadb-operator makes a ClusterRoleBinding that names the MariaDB object as its owner. Kubernetes never
// collects a cluster-wide object of an owner in a namespace, so the delete in the foreground, ArgoCD's default, never ends:
// the Application stays, and with it the marker, the volumes and the teardown of the project. An Application that is being
// deleted takes no other finalizer any more.
func (s *Service) cascadeInBackground(ctx context.Context, app map[string]any, dbID string) error {
	const foreground = "resources-finalizer.argocd.argoproj.io"
	finalizers, _ := dig(app, "metadata", "finalizers").([]any)
	at := slices.Index(finalizers, any(foreground))
	if digStr(appValues(app), "engine") != EngineMariaDB || dig(app, "metadata", "deletionTimestamp") != nil || at < 0 {
		return nil
	}
	finalizers = slices.Clone(finalizers)
	finalizers[at] = foreground + "/background"
	meta := map[string]any{"finalizers": finalizers}
	if uid := digStr(app, "metadata", "uid"); uid != "" {
		meta["uid"], meta["resourceVersion"] = uid, digStr(app, "metadata", "resourceVersion")
	}
	_, err := s.api.MergePatchCR(ctx, "argoproj.io", "v1alpha1", "applications", s.cfg.ArgoNamespace, dbID,
		map[string]any{"metadata": meta})
	if err != nil && !kamajik8s.NotFound(err) {
		return fmt.Errorf("dbaas: prepare the delete: %w", err)
	}
	return nil
}

// noteDelete writes on the database's marker when a delete was asked for, its engine, how long it kept its backups, and for
// a MariaDB database the Application, which a restore of its backups still needs (restoreSource). A database without a
// marker has nothing the sweep would find.
func (s *Service) noteDelete(ctx context.Context, projectID, dbID string, app map[string]any, binding *cloud.DatabaseCleanup, revision string) error {
	note := map[string]any{AnnotationDeleteRequested: time.Now().UTC().Format(time.RFC3339)}
	meta := map[string]any{"annotations": note}
	patch := map[string]any{"metadata": meta}
	if binding != nil {
		meta["uid"], meta["resourceVersion"] = binding.MarkerUID, revision
		note[cleanupRow], note[cleanupOperation] = binding.RowID, binding.OperationID
		note[cleanupApplication], note[cleanupMarker] = binding.ApplicationUID, binding.MarkerUID
	}
	if engine := digStr(appValues(app), "engine"); engine != "" {
		note[AnnotationEngine] = engine
		if dig(appValues(app), "backup", "enabled") != true {
			note[AnnotationBackupRetention] = noBackups
		} else if days, err := PlatformRetentionDays(dig(appValues(app), "backup", "retentionDays")); err == nil {
			note[AnnotationBackupRetention] = strconv.Itoa(days)
		}
		if engine == EngineMariaDB && dig(app, "metadata", "deletionTimestamp") == nil {
			meta := maps.Clone(app["metadata"].(map[string]any))
			delete(meta, "managedFields")
			raw, err := json.Marshal(map[string]any{"apiVersion": app["apiVersion"], "kind": app["kind"], "metadata": meta,
				"spec": app["spec"], "status": map[string]any{"history": dig(app, "status", "history")}})
			if err != nil {
				return err
			}
			patch["stringData"] = map[string]any{markerApplication: string(raw)}
		}
	}
	err := s.api.MergePatchCore(ctx, "secrets", NamespaceFor(projectID), MarkerSecretName(dbID), patch)
	if binding == nil && kamajik8s.NotFound(err) {
		return nil
	}
	return err
}

// noteHolds is how long a delete that was asked for may still be on its way to a database that is there.
const noteHolds = 10 * time.Minute

// dropStaleNote takes the note of a delete back from the marker of a database that is there and not being deleted: the
// delete failed, and the note must not wait for the day the Application is lost by accident. Only over the revision that
// was read, so the note of a delete that comes now stays.
func (s *Service) dropStaleNote(ctx context.Context, ns string, marker map[string]any) {
	noted := digStr(marker, "metadata", "annotations", AnnotationDeleteRequested)
	if at, err := time.Parse(time.RFC3339, noted); noted == "" || err == nil && time.Since(at) < noteHolds {
		return
	}
	name := digStr(marker, "metadata", "name")
	err := s.api.MergePatchCore(ctx, "secrets", ns, name, map[string]any{
		"metadata": map[string]any{"resourceVersion": digStr(marker, "metadata", "resourceVersion"),
			"annotations": map[string]any{AnnotationDeleteRequested: nil, AnnotationBackupRetention: nil,
				cleanupRow: nil, cleanupOperation: nil, cleanupApplication: nil, cleanupMarker: nil}},
		"data": map[string]any{markerApplication: nil}})
	if err != nil {
		slog.WarnContext(ctx, "dbaas: the note of a delete that failed stays on the marker until the next sweep", "marker", name, "namespace", ns, "error", err)
	}
}

// endSync ends the sync that app, as it was read, still runs. The caller's own write is stored by then, so a failure is
// not the caller's: a change then waits for that sync, and a delete is tried again by the orphan sweep.
func (s *Service) endSync(ctx context.Context, app map[string]any, dbID string) {
	if digStr(app, "status", "operationState", "phase") != "Running" {
		return
	}
	if err := s.api.EndSync(ctx, s.cfg.ArgoNamespace, dbID, digStr(app, "status", "operationState", "startedAt")); err != nil {
		slog.WarnContext(ctx, "dbaas: the running sync was not ended, the change or the delete waits for it", "database", dbID, "error", err)
	}
}

// FinalizeOrphans completes asynchronous database deletions for ONE project (teardown + tests);
// the periodic reaper is FinalizeAllOrphans. Returns how many markers still await the cascade.
func (s *Service) FinalizeOrphans(ctx context.Context, projectID string) (int, error) {
	if err := s.checkTarget(ctx); err != nil {
		return 0, err
	}
	ns := NamespaceFor(projectID)
	sel := LabelProject + "=" + projectID + "," + LabelManagedBy + "=" + ManagedByValue
	secrets, err := s.api.ListSecrets(ctx, ns, sel)
	if err != nil {
		return 0, err
	}
	n, err := s.finalizeNamespace(ctx, ns, projectID, secrets)
	more, sweepErr := s.resumeRegisteredDeletes(ctx, projectID)
	return n + more, errors.Join(err, sweepErr)
}

// FinalizeAllOrphans is the service-level orphan sweep, run by a maintenance job: it scans EVERY
// managed marker of this provider across all namespaces — so leftovers of projects whose
// proxcloud doc is already gone are still reaped — deletes finished-cascade markers (and auth
// secrets) and GCs emptied project namespaces. Returns the number of markers still awaiting
// their cascade. The same list carries the password resets nobody finished (settleResets).
func (s *Service) FinalizeAllOrphans(ctx context.Context) (int, error) {
	if err := s.checkTarget(ctx); err != nil {
		return 0, err
	}
	sel := LabelService + "=" + s.serviceID + "," + LabelManagedBy + "=" + ManagedByValue
	secrets, err := s.api.ListSecretsAllNamespaces(ctx, sel)
	if err != nil {
		return 0, err
	}
	byNS := map[string][]map[string]any{}
	for _, sec := range secrets {
		if ns := digStr(sec, "metadata", "namespace"); ns != "" {
			byNS[ns] = append(byNS[ns], sec)
		}
	}
	pending := 0
	var errs []error
	for ns, secs := range byNS {
		projectID := digStr(secs[0], "metadata", "labels", LabelProject)
		p, err := s.finalizeNamespace(ctx, ns, projectID, secs)
		pending += p
		if err != nil {
			errs = append(errs, err)
		}
		if err := s.settleResets(ctx, ns, projectID, secs); err != nil {
			errs = append(errs, err)
		}
	}
	more, err := s.resumeRegisteredDeletes(ctx, "")
	return pending + more, errors.Join(append(errs, err)...)
}

// finalizeNamespace reaps finished-cascade database markers in one namespace. A marker is an
// orphan only when ALL of: it is older than the finalize grace window (create-race guard), a
// point-in-time GetApplication finds no Application, and its tenant-facing LB Services are gone.
// The marker is then reaped, and the auth secret with it. A MariaDB database has volumes to
// go first (sweepMariaDBVolumes); while they stay, so do its marker, its secrets and the namespace. It is not counted as
// pending, because the teardown of the project may go on: RemoveProjectNamespace takes them along. A pod that still runs
// holds the marker, the secrets and the namespace too, and is pending (podLeft).
func (s *Service) finalizeNamespace(ctx context.Context, ns, projectID string, secrets []map[string]any) (int, error) {
	var errs []error
	pending, reaped := 0, 0
	for _, sec := range secrets {
		name := digStr(sec, "metadata", "name")
		dbID, isMarker := strings.CutSuffix(name, markerSuffix)
		if !isMarker || !restoreDatabaseID.MatchString(dbID) { // the Secret of a customer's user can end like a marker too
			continue
		}
		if digStr(sec, "metadata", "annotations", createOperation) != "" {
			// Only the row-driven sweep may act on registered objects. A create
			// without a confirmed response never becomes a legacy orphan.
			continue
		}
		if created, err := time.Parse(time.RFC3339, digStr(sec, "metadata", "creationTimestamp")); err == nil {
			if time.Since(created) < s.finalizeGrace {
				pending++ // possibly mid-create — the Application may not be applied yet
				continue
			}
		}
		app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
		if err != nil {
			return pending, err
		}
		if app != nil && dig(app, "metadata", "deletionTimestamp") == nil {
			binding, err := s.markerCleanup(sec, ns, projectID, dbID)
			if err != nil || s.checkCleanupApplication(binding, app) != nil {
				errs = append(errs, fmt.Errorf("database %s: %w", dbID, errCleanupIdentity))
				pending++
			} else {
				s.dropStaleNote(ctx, ns, sec)
			}
			continue
		}
		// A delete note can arrive or be withdrawn after the list was taken.
		sec, binding, err := s.readCleanupMarker(ctx, ns, projectID, dbID, sec)
		if err == nil && app != nil {
			err = s.checkCleanupApplication(binding, app)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("database %s: read marker: %w", dbID, err))
			pending++
			continue
		}
		if app != nil {
			pending++ // delete cascade in flight
			if sec != nil {
				s.endSync(ctx, app, dbID)
				if digStr(sec, "metadata", "annotations", AnnotationDeleteRequested) != "" {
					s.deleteEngineObject(ctx, app, ns, dbID)
				}
			}
			continue
		}
		if sec == nil {
			continue // another sweep was faster
		}
		if digStr(sec, "metadata", "annotations", createOperation) != "" {
			pending++ // ambiguous create, or a registered Application lost outside the portal
			continue
		}
		if left, err := s.checkCleanup(ctx, ns, projectID, dbID, sec, binding); err != nil {
			errs = append(errs, fmt.Errorf("database %s: check Services: %w", dbID, err))
			pending++
			continue
		} else if left {
			pending++ // LB Service still winding down
			continue
		}
		if gone, err := s.sweepMariaDBVolumes(ctx, ns, dbID, sec); err != nil {
			errs = append(errs, fmt.Errorf("database %s: %w", dbID, err))
			pending++
			continue
		} else if !gone {
			continue
		}
		if left, err := s.podLeft(ctx, ns, dbID); err != nil {
			errs = append(errs, fmt.Errorf("database %s: read its pods: %w", dbID, err))
			pending++
			continue
		} else if left {
			pending++
			continue
		}
		// Auth secret FIRST, marker LAST: the marker is the only name the sweep keys on, so it
		// must survive any partial failure to stay the retry driver for both deletions —
		// reversed, a transient auth-delete failure would strand a live credential secret with
		// nothing ever revisiting it.
		if err := s.api.DeleteSecret(ctx, ns, AuthSecretName(dbID)); err != nil {
			errs = append(errs, fmt.Errorf("database %s: delete auth secret: %w", dbID, err))
			pending++
			continue
		}
		// The rest of the database's own secrets (backup credentials, customer-user passwords,
		// the BYO certificate): all `<id>-…`, all proxcloud-labelled, so they are in this very
		// listing. Without this they would outlive the database whenever the project still
		// holds a sibling and the namespace is not collected.
		if err := s.deleteSiblingSecrets(ctx, ns, dbID, name, secrets); err != nil {
			errs = append(errs, fmt.Errorf("database %s: %w", dbID, err))
			pending++
			continue
		}
		if err := s.expireDeletedBackups(ctx, projectID, dbID, sec); err != nil {
			errs = append(errs, fmt.Errorf("database %s: its backups: %w", dbID, err))
			pending++
			continue
		}
		// Only as it was read: a delete that was asked for since is noted on it (dropStaleNote has the same guard).
		if err := s.api.DeleteCoreRevision(ctx, "secrets", ns, name, digStr(sec, "metadata", "resourceVersion")); err != nil {
			if !kamajik8s.Conflict(err) { // the next sweep reads it again
				errs = append(errs, fmt.Errorf("database %s: delete marker: %w", dbID, err))
			}
			pending++
			continue
		}
		if binding != nil {
			// DELETE may only have set deletionTimestamp; a finalizer or a
			// replacement still holds the namespace until a direct GET says gone.
			if marker, err := s.api.GetCore(ctx, "secrets", ns, name); err != nil || marker != nil {
				if err != nil {
					errs = append(errs, fmt.Errorf("database %s: confirm marker removal: %w", dbID, err))
				}
				pending++
				continue
			}
		}
		reaped++
	}
	if reaped > 0 && pending == 0 {
		if err := s.gcEmptyNamespace(ctx, ns, projectID); err != nil {
			errs = append(errs, err)
		}
	}
	return pending, errors.Join(errs...)
}

// loadBalancerServiceLeft checks Kubernetes Service presence, not release of an
// underlying address. A terminating Service still counts. Missing or unknown
// engine annotations cannot rule out either set of additional Services.
func (s *Service) loadBalancerServiceLeft(ctx context.Context, ns, dbID, engine string) (bool, error) {
	// Preserve the original presence guards for the two reserved names.
	for _, name := range []string{LBServiceName(dbID), LBServiceNameFor(EngineKafka, dbID)} {
		if svc, err := s.api.GetService(ctx, ns, name); err != nil || svc != nil {
			return svc != nil, err
		}
	}
	_, knownEngine := Capabilities[engine]
	if !knownEngine || engine == EngineOpenSearch {
		if svc, err := s.api.GetService(ctx, ns, dbID+"-dash-lb"); err != nil || svc != nil {
			return svc != nil, err
		}
	}
	if !knownEngine || engine == EnginePostgreSQL {
		// The PostgreSQL reader has a reserved chart name in this project namespace.
		reader := readLBServiceName(dbID)
		svc, err := s.api.GetServiceForCleanup(ctx, ns, reader)
		if err != nil {
			return false, err
		}
		if svc != nil {
			if typ := digStr(svc, "spec", "type"); typ == "LoadBalancer" {
				return true, nil
			} else if !knownNonLoadBalancerService(typ) {
				return false, fmt.Errorf("database %s: unreadable reader Service type", dbID)
			}
		}
	}
	if !knownEngine || engine == EngineKafka {
		services, err := s.api.ListServices(ctx, ns)
		if err != nil {
			return false, fmt.Errorf("database %s: list broker Services: %w", dbID, err)
		}
		for _, svc := range services {
			name, owner := digStr(svc, "metadata", "name"), digStr(svc, "metadata", "labels", "strimzi.io/cluster")
			if name == "" || digStr(svc, "metadata", "namespace") != ns {
				return false, fmt.Errorf("database %s: incomplete Service identity", dbID)
			}
			// Strimzi identifies this Kafka cluster by an exact cluster label.
			// Do not filter the API request by label: a cluster-named LB with a
			// missing or conflicting label is ambiguous and must not be skipped.
			if owner != dbID && !strings.HasPrefix(name, dbID+"-") {
				continue
			}
			typ := digStr(svc, "spec", "type")
			if knownNonLoadBalancerService(typ) {
				continue
			}
			if typ == "LoadBalancer" && owner == dbID {
				return true, nil
			}
			return false, fmt.Errorf("database %s: ambiguous ownership or type of Service %s", dbID, name)
		}
	}
	return false, nil
}

func knownNonLoadBalancerService(typ string) bool {
	return typ == "ClusterIP" || typ == "NodePort" || typ == "ExternalName"
}

// podLeft reports whether a pod of a deleted database is still there. The Application can go before the last one stops
// (deleteEngineObject, cascadeInBackground). PostgreSQL then still archives the end of its log, with a Secret and a backup
// user that the sweep and the teardown of the project take away. And a pod on a lost machine holds a namespace that is being
// deleted until the machine is back, and such a namespace takes no new database. A marker can lack the engine, so both
// names count. Without the right to look it is as if there were none.
func (s *Service) podLeft(ctx context.Context, ns, dbID string) (bool, error) {
	pods, err := s.api.ListPods(ctx, ns, "")
	if err != nil && !kamajik8s.Forbidden(err) {
		return false, err
	}
	return slices.ContainsFunc(pods, func(pod map[string]any) bool {
		name, phase := digStr(pod, "metadata", "name"), digStr(pod, "status", "phase")
		return phase != "Succeeded" && phase != "Failed" &&
			(strings.HasPrefix(name, dbID+"-") || strings.HasPrefix(name, PodNamePrefixFor(EngineValkey, dbID)+"-"))
	}), nil
}

// gcEmptyNamespace deletes the namespace of a project without a database. A fresh look, never the caller's snapshot: an
// Application means that it is in use, and so does a marker, of a database that keeps its data or that is being made.
func (s *Service) gcEmptyNamespace(ctx context.Context, ns, projectID string) error {
	sel := LabelProject + "=" + projectID + "," + LabelManagedBy + "=" + ManagedByValue
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace, sel)
	if err != nil || len(apps) > 0 {
		return err
	}
	secrets, err := s.api.ListSecrets(ctx, ns, sel)
	if err != nil || slices.ContainsFunc(secrets, func(sec map[string]any) bool { return strings.HasSuffix(digStr(sec, "metadata", "name"), markerSuffix) }) {
		return err
	}
	return s.gcNamespace(ctx, ns)
}

// mariaDBClaims is how many volume claims of a database are looked for whatever is missing among them. More than the
// instances that anybody sells.
const mariaDBClaims = 9

// sweepMariaDBVolumes deletes the volumes of a MariaDB database whose Application is gone, and reports whether nothing of
// it has to stay. Its operator keeps the volumes for good. They go only when the delete was asked for: an Application that
// was lost or removed by hand must not take the data along, and the root password without which it cannot be read stays
// with it. A marker that does not name the engine may be of one, so the claims are looked for by their names then too.
func (s *Service) sweepMariaDBVolumes(ctx context.Context, ns, dbID string, marker map[string]any) (gone bool, err error) {
	if engine := digStr(marker, "metadata", "annotations", AnnotationEngine); engine != "" && engine != EngineMariaDB {
		return true, nil
	}
	asked := digStr(marker, "metadata", "annotations", AnnotationDeleteRequested) != ""
	forbidden := func() (bool, error) {
		slog.WarnContext(ctx, "dbaas: a database is gone, and its volumes, if it was a MariaDB, and its secrets stay: this cluster's access rules do not let the portal read and delete volume claims. Update the platform, or apply deploy/dbaas-cluster/rbac.yaml again on a cluster of your own",
			"database", dbID, "namespace", ns, "deleteAskedFor", asked)
		return false, nil
	}
	var claims []map[string]any
	for i, found := 0, false; i < mariaDBClaims || found; i++ {
		claim, err := s.api.GetCore(ctx, "persistentvolumeclaims", ns, fmt.Sprintf("storage-%s-%d", dbID, i))
		if kamajik8s.Forbidden(err) {
			return forbidden()
		}
		if err != nil {
			return false, fmt.Errorf("read its volumes: %w", err)
		}
		if found = claim != nil; found {
			claims = append(claims, claim)
		}
	}
	if !asked && len(claims) > 0 {
		slog.WarnContext(ctx, "dbaas: a MariaDB database is gone without a delete, its volumes and secrets are kept", "database", dbID, "namespace", ns)
		return false, nil
	}
	for _, claim := range claims {
		err := s.api.DeleteCoreUID(ctx, "persistentvolumeclaims", ns, digStr(claim, "metadata", "name"), digStr(claim, "metadata", "uid"))
		if kamajik8s.Forbidden(err) {
			return forbidden()
		}
		if err != nil {
			return false, fmt.Errorf("delete a volume: %w", err)
		}
	}
	// The first is the operator's, of a database with several instances. It has none of our labels, and on a database from
	// before v0.18.0 the second has none either.
	for _, name := range []string{dbID + "-repl-password", RootSecretName(dbID)} {
		if err := s.api.DeleteSecret(ctx, ns, name); err != nil {
			return false, fmt.Errorf("delete secret %s: %w", name, err)
		}
	}
	return true, nil
}

// deleteSiblingSecrets removes every listed secret named `<dbID>-…` except the marker itself.
func (s *Service) deleteSiblingSecrets(ctx context.Context, ns, dbID, markerName string, secrets []map[string]any) error {
	for _, sec := range secrets {
		n := digStr(sec, "metadata", "name")
		if n == markerName || !strings.HasPrefix(n, dbID+"-") {
			continue
		}
		if err := s.api.DeleteSecret(ctx, ns, n); err != nil {
			return fmt.Errorf("delete secret %s: %w", n, err)
		}
	}
	return nil
}

// RemoveProjectNamespace deletes the namespace of a project being torn down, which its bootstrap made whether or not it
// ever held any databases. finalizeNamespace leaves that one alone on purpose, since a live project keeps it. The caller has
// seen FinalizeOrphans report nothing pending. A database of this provider that still has its Application is an error, since the
// project must not end before it. An Application of another provider only keeps the namespace.
func (s *Service) RemoveProjectNamespace(ctx context.Context, projectID string) error {
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace, LabelProject+"="+projectID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return err
	}
	var left []string
	for _, app := range apps {
		if digStr(app, "metadata", "labels", LabelService) == s.serviceID {
			left = append(left, digStr(app, "metadata", "name"))
		}
	}
	if len(left) > 0 {
		return fmt.Errorf("applications of the project are left in the namespace %s: %s", s.cfg.ArgoNamespace, strings.Join(left, ", "))
	}
	if len(apps) > 0 {
		return nil
	}
	return s.gcNamespace(ctx, NamespaceFor(projectID))
}

// gcNamespace deletes the project namespace once it demonstrably holds no database remnants —
// and only if proxcloud created it (ownership label on the namespace).
func (s *Service) gcNamespace(ctx context.Context, ns string) error {
	nsObj, err := s.api.GetNamespace(ctx, ns)
	if err != nil || nsObj == nil {
		return err
	}
	if !managedBy(nsObj) {
		return nil
	}
	return s.api.DeleteNamespace(ctx, ns)
}

// ConnInfo is the on-demand connection bundle GET_CONNECTION_INFO returns — read from the
// engine's secret + the LB Service, streamed to the caller, NEVER stored (kamaji kubeconfig
// discipline).
type ConnInfo struct {
	Engine   string `json:"engine"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	DBName   string `json:"dbname,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password"`
	URI      string `json:"uri"`
}

// ConnectionInfo assembles the database's connection bundle: engine off the live values,
// credentials off the engine's secret, host off the LB Service's ingress IP.
func (s *Service) ConnectionInfo(ctx context.Context, projectID, dbID string) (ConnInfo, error) {
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
	if err != nil {
		return ConnInfo{}, err
	}
	if app == nil {
		return ConnInfo{}, fmt.Errorf("dbaas: database %s not found", dbID)
	}
	engine := digStr(app, "spec", "source", "helm", "valuesObject", "engine")
	ns := NamespaceFor(projectID)
	secretName, userKey, passKey, dbKey := ConnectionSecret(engine, dbID)
	if secretName == "" {
		return ConnInfo{}, fmt.Errorf("dbaas: database %s: unknown engine %q", dbID, engine)
	}
	data, err := s.api.GetSecretData(ctx, ns, secretName)
	if err != nil {
		return ConnInfo{}, err
	}
	// A postgresql database provisioned with superuserAccess off has no `<id>-superuser`
	// Secret; serve the account it was built with rather than telling a running database its
	// credentials are not ready.
	if data == nil {
		if pn, pu, pp, pd := PriorConnectionSecret(engine, dbID); pn != "" {
			if prior, perr := s.api.GetSecretData(ctx, ns, pn); perr == nil && prior != nil {
				data, userKey, passKey, dbKey = prior, pu, pp, pd
			}
		}
	}
	if data == nil {
		return ConnInfo{}, fmt.Errorf("dbaas: database %s: credentials not ready yet", dbID)
	}
	if data[previousPassword] != nil { // a reset of a MariaDB password that is not over
		return ConnInfo{}, conflict("The password of this database is being changed, and it was not checked yet which one works. Try again in a few minutes")
	}
	info := ConnInfo{
		Engine:   engine,
		Port:     Port(engine),
		Username: DefaultUser(engine, dbID),
		DBName:   DefaultDB(engine),
		Password: string(data[passKey]),
	}
	if userKey != "" {
		info.Username = string(data[userKey])
	}
	if dbKey != "" {
		info.DBName = string(data[dbKey])
	}
	if info.Password == "" {
		return ConnInfo{}, fmt.Errorf("dbaas: database %s: credentials not ready yet", dbID)
	}
	info.Host, err = s.lbHost(ctx, ns, LBServiceNameFor(engine, dbID))
	if err != nil {
		return ConnInfo{}, err
	}
	if info.Host == "" {
		return ConnInfo{}, fmt.Errorf("dbaas: database %s: endpoint not ready yet (load balancer still provisioning)", dbID)
	}
	// Same spelling the cached row uses (PublicHost) — one helper, so the databases list and
	// this panel can never disagree about a database's endpoint.
	info.Host = PublicHost(digStr(app, "spec", "source", "helm", "valuesObject", "opensearch", "customDomain"), info.Host)
	info.URI = URI(engine, info.Username, info.Password, info.Host, info.Port, info.DBName)
	return info, nil
}

// ResetPassword rotates the exposed account's password: server-generated, merge-patched onto
// the engine's connection secret; the operator reconciles the role from it (CNPG app secret,
// Percona system-users secret, mariadb passwordSecretKeyRef). A merge-patch, NEVER an SSA
// apply: CNPG mints its app secrets as kubernetes.io/basic-auth and Secret.type is immutable
// (ApplySecret's hardcoded Opaque would 422 every time), and a same-field-manager re-apply
// would retract the ownership labels proxcloud stamped on its own auth secrets. The patch also
// 404s when the operator has not minted the secret yet — surfaced as "not ready" rather than
// SSA-creating a conflicting secret under the operator. Returned ONCE, never stored.
//
// For MariaDB it comes back only once the server takes it (resetMariaDBPassword).
func (s *Service) ResetPassword(ctx context.Context, projectID, dbID, engine string) (string, error) {
	secretName, _, passKey, _ := ConnectionSecret(engine, dbID)
	if secretName == "" || passKey == "" {
		return "", fmt.Errorf("dbaas: engine %q does not support password reset", engine)
	}
	if engine == EngineMariaDB {
		return s.resetMariaDBPassword(ctx, projectID, dbID, DefaultUser(engine, dbID), secretName)
	}
	password, err := generatePassword()
	if err != nil {
		return "", err
	}
	if engine == EngineMariaDB { // with the label, which a database from before v0.18.0 does not have
		err = s.api.MergePatchCore(ctx, "secrets", NamespaceFor(projectID), secretName, map[string]any{
			"metadata": map[string]any{"labels": map[string]any{labelMariaDBWatch: ""}}, "stringData": map[string]any{passKey: password}})
	} else {
		err = s.api.PatchSecretData(ctx, NamespaceFor(projectID), secretName, map[string]string{passKey: password})
	}
	if err != nil {
		if !kamajik8s.NotFound(err) {
			return "", fmt.Errorf("dbaas: rotate password: %w", err)
		}
		// Same fallback as ConnectionInfo: rotate the account the database actually has.
		pn, _, pp, _ := PriorConnectionSecret(engine, dbID)
		if pn == "" {
			return "", fmt.Errorf("dbaas: database %s: credentials not ready yet", dbID)
		}
		if err := s.api.PatchSecretData(ctx, NamespaceFor(projectID), pn,
			map[string]string{pp: password}); err != nil {
			if kamajik8s.NotFound(err) {
				return "", fmt.Errorf("dbaas: database %s: credentials not ready yet", dbID)
			}
			return "", fmt.Errorf("dbaas: rotate password: %w", err)
		}
	}
	return password, nil
}

// SetAccess reconciles a database's customer-managed logical databases and users to the given
// desired state. Declarative on purpose: the caller sends the whole list, so a dropped entry is
// a removal and the values document is always the truth — the same posture as every other dbaas
// mutation.
//
// Order is load-bearing. Secrets are written BEFORE the values patch (a User CR pointing at a
// Secret that does not exist yet wedges the operator) and deleted AFTER it (an operator still
// reconciling a removed user must not find its Secret gone mid-flight). Passwords for NEW users
// are generated here and returned ONCE, exactly like ResetPassword — nothing stores them.
//
// A user removed from PostgreSQL loses the password at once and leaves the list later (postgres_users.go). One that is added
// again before that is in the list with a Secret, which gets the new password after the patch: until then it is locked, and
// FinishUserRemovals could lock it over a password written before.
//
// was is what the caller had read when it made the lists, nil when it does not say. It is compared before a Secret is
// written, and again with the values that the conditional write replaces.
func (s *Service) SetAccess(ctx context.Context, projectID, dbID, engine string, dbs []DBDatabase, users []DBUser, roles []OSRole, was *AccessList) (map[string]string, error) {
	if err := ValidateAccess(engine, dbs, users, roles); err != nil {
		return nil, err
	}
	live, existing, err := s.accessUsernames(ctx, dbID)
	if err != nil {
		return nil, err
	}
	if err := was.Unchanged(live); err != nil {
		return nil, err
	}
	ns := NamespaceFor(projectID)
	created := map[string]string{}
	wanted := map[string]bool{}
	leaving := valueUsers(live, true)
	var again []string
	write := func(name string) error {
		return s.api.ApplySecret(ctx, ns, UserSecretName(dbID, name),
			map[string]string{"username": name, "password": created[name]}, s.passwordLabels(projectID, engine), nil)
	}
	for _, u := range users {
		wanted[u.Name] = true
		if existing[u.Name] {
			continue
		}
		if created[u.Name], err = generatePassword(); err != nil {
			return nil, err
		}
		if slices.Contains(leaving, u.Name) {
			again = append(again, u.Name)
		} else if err := write(u.Name); err != nil {
			return nil, fmt.Errorf("dbaas: apply user secret: %w", err)
		}
	}
	if err := s.PatchDatabaseApp(ctx, dbID, func(app map[string]any) error {
		values := appValues(app)
		if values == nil {
			return fmt.Errorf("dbaas: database %s: application carries no values", dbID)
		}
		if err := was.Unchanged(values); err != nil {
			return err
		}
		out := usersValues(dbs, users)
		if engine == EnginePostgreSQL {
			out = append(out, removedUsers(values, wanted)...)
			_, left := removedNote(app)
			setRemovedNote(app, slices.DeleteFunc(left, func(name string) bool { return wanted[name] }))
		}
		values["databases"] = databasesValues(dbs, users)
		values["users"] = out
		if engine == EngineOpenSearch {
			block, _ := values["opensearch"].(map[string]any)
			if block == nil {
				block = map[string]any{}
			}
			block["roles"] = osRolesValues(roles)
			values["opensearch"] = block
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, name := range again {
		if err := write(name); err != nil {
			return nil, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, fmt.Sprintf(
				"The databases and users were saved, but the new password of %s was not. Reset the password of each new user: %s",
				name, strings.Join(slices.Sorted(maps.Keys(created)), ", "))).WithCause(err)
		}
	}
	for name := range existing {
		if wanted[name] {
			continue
		}
		if engine == EnginePostgreSQL {
			if _, err := s.lockUser(ctx, projectID, dbID, name); err != nil {
				slog.WarnContext(ctx, "dbaas: a removed user is locked out by the next run of the job", "database", dbID, "error", err)
			}
			continue
		}
		// Best-effort: a leftover Secret is inert (nothing references it) and the namespace GC
		// reaps it with the database, so a failure here must not fail an applied change.
		_ = s.api.DeleteSecret(ctx, ns, UserSecretName(dbID, name))
	}
	return created, nil
}

// AccessList is the databases and users somebody read before making new lists of them. The new lists are the whole state,
// so what another request added since would be dropped with its data, and nobody would have asked for that.
type AccessList struct {
	Databases []DBDatabase
	Users     []DBUser
}

// Unchanged answers 409 when values have other databases, users or grants than was, and nothing when was is nil. The owner
// of a database is not compared, because the portal fills it in itself (effectiveOwners).
func (was *AccessList) Unchanged(values map[string]any) error {
	if was == nil || slices.Equal(accessKeys(values), accessKeys(map[string]any{
		"databases": databasesValues(was.Databases, was.Users), "users": usersValues(was.Databases, was.Users)})) {
		return nil
	}
	return conflict("The databases or users of this database changed in the meantime, so nothing was removed or changed. Open them again, then repeat the change")
}

// accessKeys has one line for each database and user of values with what the user may use, sorted.
func accessKeys(values map[string]any) []string {
	out := []string{}
	for _, list := range []string{"databases", "users"} {
		for _, raw := range accessNames(values, list) {
			item := raw.(map[string]any)
			may := []string{}
			for _, kind := range []string{"databases", "roles"} {
				names, _ := item[kind].([]any)
				for _, name := range names {
					may = append(may, fmt.Sprint(kind, ":", name))
				}
			}
			slices.Sort(may)
			out = append(out, fmt.Sprint(list, " ", item["name"], " ", may))
		}
	}
	slices.Sort(out)
	return out
}

// SetIndexPolicies reconciles a database's OpenSearch retention policies (ISM). Declarative
// like SetAccess: the caller sends the whole list. No secrets involved, so this is a plain
// values patch — the chart expands each entry into an OpensearchISMPolicy state machine.
func (s *Service) SetIndexPolicies(ctx context.Context, dbID string, policies []OSIndexPolicy) error {
	if err := ValidateOSIndexPolicies(policies); err != nil {
		return err
	}
	return s.PatchDatabaseValues(ctx, dbID, func(values map[string]any) error {
		block, _ := values["opensearch"].(map[string]any)
		if block == nil {
			block = map[string]any{}
		}
		block["indexPolicies"] = osIndexPoliciesValues(policies)
		values["opensearch"] = block
		return nil
	})
}

// ResetUserPassword rotates a customer-created user's password. ProxCloud owns that Secret, so
// this is a plain re-apply — unlike the engine's own account (ResetPassword), whose Secret the
// operator mints and must be merge-patched.
func (s *Service) ResetUserPassword(ctx context.Context, projectID, dbID, username string) (string, error) {
	live, existing, err := s.accessUsernames(ctx, dbID)
	if err != nil {
		return "", err
	}
	engine := digStr(live, "engine")
	if !existing[username] {
		return "", fmt.Errorf("user %q does not exist on this database", username)
	}
	if engine == EngineMariaDB {
		return s.resetMariaDBPassword(ctx, projectID, dbID, username, UserSecretName(dbID, username))
	}
	password, err := generatePassword()
	if err != nil {
		return "", err
	}
	if err := s.api.ApplySecret(ctx, NamespaceFor(projectID), UserSecretName(dbID, username),
		map[string]string{"username": username, "password": password}, s.passwordLabels(projectID, engine), nil); err != nil {
		return "", fmt.Errorf("dbaas: rotate user password: %w", err)
	}
	return password, nil
}

// accessUsernames reads the LIVE values and the users currently declared in them — the same source the
// operator reconciles from, so "does this user exist" can never disagree with what is deployed.
func (s *Service) accessUsernames(ctx context.Context, dbID string) (values map[string]any, names map[string]bool, err error) {
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
	if err != nil {
		return nil, nil, err
	}
	if app == nil {
		return nil, nil, fmt.Errorf("dbaas: database %s not found", dbID)
	}
	out := map[string]bool{}
	for _, name := range valueUsers(appValues(app), false) {
		out[name] = true
	}
	return appValues(app), out, nil
}

// Logs returns the tail of the database's own log, newest pod last. Every pinned engine writes
// its log to stdout, so this is a plain pods/log read — no sidecar, no shipper, and nothing
// proxcloud stores.
//
// The pod filter is the ownership boundary: one namespace holds every database in a project, so
// a selector that leaked would hand one customer another's log. PodSelectorFor knows which label
// each operator actually stamps cluster-wide — app.kubernetes.io/instance was assumed here and
// matched NOTHING for valkey (per-node values), opensearch and kafka (own cluster labels), so a
// healthy database's Logs tab returned an internal error.
func (s *Service) Logs(ctx context.Context, projectID, dbID, engine string, tailLines int) ([]map[string]any, error) {
	container := LogContainerFor(engine)
	if container == "" {
		return nil, fmt.Errorf("dbaas: engine %q has no readable log", engine)
	}
	ns := NamespaceFor(projectID)
	pods, err := s.api.ListPods(ctx, ns, PodSelectorFor(engine, dbID))
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(pods))
	namePrefix := PodNamePrefixFor(engine, dbID)
	for _, pod := range pods {
		name := digStr(pod, "metadata", "name")
		if name == "" || !strings.HasPrefix(name, namePrefix) {
			continue
		}
		// A pod that has not started yet has no log; report it rather than failing the batch,
		// because during a rolling change that is the normal state of one of them.
		text, err := s.api.PodLogs(ctx, ns, name, container, tailLines)
		entry := map[string]any{"pod": name, "container": container}
		if err != nil {
			entry["error"] = err.Error()
		} else {
			entry["log"] = text
		}
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("dbaas: database %s has no running pods yet", dbID)
	}
	return out, nil
}

// SetParameters writes a database's runtime configuration. Declarative like every other
// mutation: the caller sends the WHOLE desired set, so a parameter dropped from the map returns
// to the engine default rather than lingering.
//
// ProxCloud does not restart anything here. Each operator decides for itself whether a change is
// a reload or a roll (CNPG reloads a sighup GUC and rolls a postmaster one; Percona and mariadb
// hash the config and roll the StatefulSet; Strimzi applies dynamically-updatable broker keys
// through the Admin API with no restart at all). ParametersNeedRestart only exists so the UI can
// warn first.
func (s *Service) SetParameters(ctx context.Context, dbID, engine string, params map[string]string) error {
	if err := ValidateParameters(engine, params); err != nil {
		return err
	}
	block := ParamBlockFor(engine)
	if block == "" {
		return fmt.Errorf("dbaas: engine %q has no tunable settings", engine)
	}
	return s.PatchDatabaseAction(ctx, dbID, "SET_PARAMETERS", func(values map[string]any) error {
		cur, _ := values[block].(map[string]any)
		if cur == nil {
			cur = map[string]any{}
		}
		next := map[string]any{}
		for k, v := range params {
			next[k] = v
		}
		cur["parameters"] = next
		values[block] = cur
		return nil
	})
}

// SetBackup changes the schedule and retention without unwiring the store.
// Platform-managed changes edit an existing policy, or turn backups on for a
// database made before its location had the platform store (spec.Enabled).
// They never re-apply credentials of a wired database and never migrate one
// from another store.
func (s *Service) SetBackup(ctx context.Context, projectID, dbID string, spec BackupSpec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	if !s.cfg.Backup.Enabled() {
		return fmt.Errorf("dbaas: this location has no backup object store configured")
	}
	if s.cfg.Backup.PlatformManaged {
		return s.setPlatformBackup(ctx, projectID, dbID, spec)
	}
	// The object store stays wired either way. Unwiring it would remove the barman sidecar and
	// ROLL the whole cluster, and it would end continuous archiving — so "no schedule" means
	// exactly that: on-demand backups still work and point-in-time recovery still reaches back
	// as far as the archive goes.
	spec.Enabled = true
	return s.PatchDatabaseApp(ctx, dbID, func(app map[string]any) error {
		held := holdForImage(app, false) // the first backup settings bring the limit of the log
		values := appValues(app)
		if values == nil {
			return fmt.Errorf("dbaas: database %s: application carries no values", dbID)
		}
		// Preserve any pending on-demand stamp: a schedule change must not cancel a backup the
		// customer started seconds earlier.
		prev, _ := values["backup"].(map[string]any)
		engine, _ := values["engine"].(string)
		next := backupValues(s.cfg, engine, dbID, projectID, spec)
		if err := s.mariaDBBackupHeld(ctx, app, spec.Schedule, s.providerStore(projectID)); err != nil {
			return err
		}
		if prev["enabled"] != true && chartAtLeast(chartOf(app), mariaDBSettingsChart) {
			if err := s.mariaDBNotWhole(ctx, app); err != nil {
				return err
			}
		}
		if runAt, _ := prev["runAt"].(string); runAt != "" {
			next["runAt"] = runAt
		}
		values["backup"] = next
		s.cfg.setStaging(values)
		if err := held(); err != nil {
			return err
		}
		// Only now: the credentials belong to the store in these values, and a refused change keeps the one it has.
		return s.applyBackupSecret(ctx, projectID, dbID)
	})
}

// StampBackupRun adds an out-of-schedule backup to a values document a caller is ALREADY
// mutating, so a risky change and its safety backup land in ONE patch instead of racing two.
// No-op when backups are off — a change must never fail because the customer has no object
// store; the caller decides whether to say so.
//
// This does NOT hold the change until the backup finishes, and pretending otherwise would be
// the dangerous version: gating on completion would mean a stuck backup silently blocks every
// later change to the database. The real guarantee is continuous archiving — with WAL/binlog
// shipping on, recovery can land on the second BEFORE the change regardless of when the base
// backup completed. The extra base backup just shortens the replay. MariaDB ships no log, so its
// backup would run after the change it is meant to undo: MANAGE_ACCESS refuses the pair.
func StampBackupRun(values map[string]any, stamp string) bool {
	block, _ := values["backup"].(map[string]any)
	if block == nil || block["enabled"] != true {
		return false
	}
	block["runAt"] = stamp
	values["backup"] = block
	return true
}

// TriggerBackup runs an out-of-schedule backup by stamping values.backup.runAt. Every engine
// template turns a CHANGED value into one extra backup (a new CNPG Backup CR named after the
// stamp, mariadb's schedule.onDemand identifier, a Percona backup CR), so "back up now" needs
// no imperative API against the DB cluster — it is the same declarative path as everything else
// and it survives a proxcloud restart mid-flight.
func (s *Service) TriggerBackup(ctx context.Context, dbID, stamp string) error {
	if s.cfg.Backup.PlatformManaged {
		return ErrBackupConflict // requires a project-scoped live check
	}
	return s.PatchDatabaseApp(ctx, dbID, func(app map[string]any) error {
		values := appValues(app)
		block, _ := values["backup"].(map[string]any)
		if block == nil || block["enabled"] != true {
			return fmt.Errorf("dbaas: backups are not enabled for this database")
		}
		if err := s.lastRunOver(ctx, app, stamp); err != nil {
			return err
		}
		block["runAt"] = stamp
		values["backup"] = block
		s.cfg.setStaging(values)
		return nil
	})
}

// ListBackups reports the backup objects the engine's operator has produced, newest first. Read
// straight off the DB cluster rather than cached: a backup list is small, read rarely, and a
// stale one is the kind of thing someone plans a restore around.
//
// Deliberately NOT filtered on the proxcloud managed-by label. Only the ON-DEMAND backups are ours
// to label — the chart renders those. The SCHEDULED ones are created by the engine's operator from
// the ScheduledBackup we render, and every operator stamps its own labels on that child instead of
// inheriting ours (CNPG: cnpg.io/cluster + cnpg.io/scheduled-backup, no passthrough). Requiring the
// label therefore hid every unattended backup a database has ever taken, which made the whole
// schedule decorative: the backups ran, retention consumed them, and the console could never offer
// one as a restore source.
//
// Ownership is the NAMESPACE plus the `<dbID>-` name prefix, which is the real test either way:
// the namespace is per project, ids are proxcloud-generated, and nothing outside proxcloud and the
// operators can write there. Percona names its scheduled runs `cron-<cluster>-…`, so a mysql backup
// is recognised by the cluster it names (spec.clusterName) as well.
//
// MariaDB's come from the store: its operator has no object per run (backups.go).
func (s *Service) ListBackups(ctx context.Context, projectID, dbID, engine string) ([]map[string]any, error) {
	if engine == EngineMariaDB {
		return s.listMariaDBBackups(ctx, projectID, dbID)
	}
	plural, group, version := BackupCRFor(engine)
	if plural == "" {
		return nil, fmt.Errorf("dbaas: engine %q does not support backups", engine)
	}
	items, err := s.api.ListCRs(ctx, group, version, plural, NamespaceFor(projectID), "")
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		// One namespace holds every database in the project, so a backup belonging to a sibling
		// must never appear here.
		name := digStr(it, "metadata", "name")
		if !strings.HasPrefix(name, dbID+"-") && digStr(it, "spec", "clusterName") != dbID {
			continue
		}
		out = append(out, map[string]any{
			"name":       name,
			"phase":      backupPhase(it),
			"createdAt":  digStr(it, "metadata", "creationTimestamp"),
			"startedAt":  digStr(it, "status", "startedAt"),
			"finishedAt": digStr(it, "status", "stoppedAt"),
			// Percona says why in stateDescription, CloudNativePG in error.
			"error": cmp.Or(digStr(it, "status", "error"), digStr(it, "status", "stateDescription")),
		})
	}
	// The API server lists by name, and the console shows only the first few. Its timestamps are
	// all UTC in whole seconds, so they order as text.
	slices.SortFunc(out, func(a, b map[string]any) int {
		return cmp.Or(strings.Compare(b["createdAt"].(string), a["createdAt"].(string)), strings.Compare(a["name"].(string), b["name"].(string)))
	})
	return out, nil
}

// backupPhase normalises the per-operator status field into one word for the UI.
func backupPhase(obj map[string]any) string {
	for _, path := range [][]string{{"status", "phase"}, {"status", "state"}} {
		if v := digStr(obj, path...); v != "" {
			return v
		}
	}
	return "UNKNOWN"
}

// SetCustomDomainTLS writes the proxcloud-owned BYO-certificate secret <id>-custom-tls (keys
// tls.crt/tls.key, plus ca.crt when a chain is supplied) that the chart mounts on opensearch's
// http layer and Dashboards. PEM material goes straight to the cluster — never into proxcloud
// storage, values, or logs. ProxCloud-owned like the auth secret, so a same-manager re-apply on
// rotation is safe.
func (s *Service) SetCustomDomainTLS(ctx context.Context, projectID, dbID, certPEM, keyPEM, caPEM string) error {
	data := map[string]string{"tls.crt": certPEM, "tls.key": keyPEM}
	if caPEM != "" {
		data["ca.crt"] = caPEM
	}
	return s.api.ApplySecret(ctx, NamespaceFor(projectID), CustomTLSSecretName(dbID), data,
		map[string]string{LabelProject: projectID, LabelService: s.serviceID, LabelManagedBy: ManagedByValue}, nil)
}

// DeleteCustomDomainTLS removes the BYO-certificate secret (custom domain turned off).
func (s *Service) DeleteCustomDomainTLS(ctx context.Context, projectID, dbID string) error {
	err := s.api.DeleteSecret(ctx, NamespaceFor(projectID), CustomTLSSecretName(dbID))
	if kamajik8s.NotFound(err) {
		return nil
	}
	return err
}

// applyBackupSecret writes the per-database object-store credential Secret with every key alias
// the engines expect (CNPG, Percona, mariadb — see BackupCredKeys). ProxCloud-owned and outside
// the Application, so values never carry the credentials.
func (s *Service) applyBackupSecret(ctx context.Context, projectID, dbID string) error {
	access, secret, err := s.backupKeys(ctx, projectID, dbID)
	if err != nil {
		return err
	}
	return s.writeBackupSecret(ctx, projectID, dbID, access, secret)
}

func (s *Service) writeBackupSecret(ctx context.Context, projectID, dbID, access, secret string) error {
	if err := s.api.ApplySecret(ctx, NamespaceFor(projectID), BackupSecretName(dbID), map[string]string{
		BackupCredKeys.CNPGAccess: access,
		BackupCredKeys.CNPGSecret: secret,
		BackupCredKeys.AWSAccess:  access,
		BackupCredKeys.AWSSecret:  secret,
	}, map[string]string{LabelProject: projectID, LabelService: s.serviceID, LabelManagedBy: ManagedByValue},
		nil); err != nil {
		return fmt.Errorf("dbaas: apply backup credentials: %w", err)
	}
	return nil
}

// PublicHost is how a database's endpoint is SPELLED for the customer: their own domain beats
// the raw LB address. Empty address in = empty out — the LB address stays the readiness signal
// AND the billing eligibility gate (internal/cloud/billingresource/databasecluster.go keys on a
// non-empty endpoint), so a name must never appear before the load balancer has an address. Both
// the cache (syncprovider) and the live read (ConnectionInfo) go through here.
func PublicHost(customDomain, ip string) string {
	if ip == "" {
		return ""
	}
	if customDomain != "" {
		return customDomain
	}
	return ip
}

// lbHost reads the ingress IP off the named LB Service ("" while still provisioning).
func (s *Service) lbHost(ctx context.Context, ns, svcName string) (string, error) {
	svc, err := s.api.GetService(ctx, ns, svcName)
	if err != nil || svc == nil {
		return "", err
	}
	ingress, _ := dig(svc, "status", "loadBalancer", "ingress").([]any)
	for _, raw := range ingress {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if ip, _ := entry["ip"].(string); ip != "" {
			return ip, nil
		}
		if host, _ := entry["hostname"].(string); host != "" {
			return host, nil
		}
	}
	return "", nil
}

// PatchDatabaseApp mutates the database's Application (read → guard ownership → mutate → merge patch of the difference).
// The one reconcile path every post-create change goes through. Not a server-side apply: that removes a key only when no
// other field manager owns it, and the one that made a registered database with a POST owns every key it had then. So a
// backup schedule or a PostgreSQL option from the create would stay for ever. The patch names what is removed (mergePatch).
//
// A sync that still runs is ended when the spec changed: the chart puts backups in a later sync wave than the database,
// and while a sync waits for the database to be healthy ArgoCD does not read a newer spec. A size that fits would never
// reach a database that is down because its size does not. Not for an unchanged spec: ArgoCD does not repeat an ended
// sync of the same spec.
//
// Every change that restarts a MariaDB comes through here, so the one hold that is for all of them is here
// (holdForRepair).
//
// The startup options of a PostgreSQL database are not changed here: see SetPostgresOptions.
func (s *Service) PatchDatabaseApp(ctx context.Context, dbID string, mutate func(app map[string]any) error) error {
	return s.patchDatabaseApp(ctx, dbID, false, mutate)
}

func (s *Service) patchDatabaseApp(ctx context.Context, dbID string, options bool, mutate func(app map[string]any) error) error {
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
	if err != nil {
		return err
	}
	if s.cfg.Backup.PlatformManaged && (app == nil || !managedBy(app) || dig(app, "metadata", "deletionTimestamp") != nil) {
		return ErrBackupConflict
	}
	if app == nil {
		return fmt.Errorf("dbaas: database %s not found", dbID)
	}
	if !managedBy(app) {
		return fmt.Errorf("dbaas: database %s is not managed by proxcloud — refusing to modify", dbID)
	}
	meta := map[string]any{}
	// A change was decided on what was read, so one over a stale read would
	// undo or contradict another one made since: an autoscale tick a backup
	// policy, a resize a newer chart or system image. Require the same object
	// and revision for every post-create edit, with or without a backup store.
	// Never replay a callback with external effects.
	uid, rv := digStr(app, "metadata", "uid"), digStr(app, "metadata", "resourceVersion")
	if uid != "" && rv != "" {
		meta["uid"], meta["resourceVersion"] = uid, rv
	}
	if s.cfg.Backup.PlatformManaged {
		if strings.TrimSpace(uid) == "" || strings.TrimSpace(rv) == "" || rv == "0" || s.serviceID == "" ||
			digStr(app, "metadata", "name") != dbID || digStr(app, "metadata", "namespace") != s.cfg.ArgoNamespace ||
			digStr(app, "metadata", "labels", LabelService) != s.serviceID {
			return ErrBackupConflict
		}
	}
	before := patchedParts(app)
	held := s.holdForRepair(ctx, app)
	runtime := postgresRuntime(appValues(app))
	if err := mutate(app); err != nil {
		return err
	}
	values := appValues(app)
	if next := postgresRuntime(values); options {
		runtime = next
	} else if !reflect.DeepEqual(next, runtime) {
		return conflict("This action cannot change query statistics, pgAudit or the PostgreSQL packages of a database")
	}
	if !postgresRuntimeFits(runtime, digStr(values, "engineVersion"), digStr(values, "postgresql", "osBase"), chartOf(app)) {
		return conflict("This database uses query statistics, pgAudit or PostgreSQL packages and cannot move to an incompatible PostgreSQL image or database chart")
	}
	recordRuntime(app)
	if err := held(); err != nil {
		return err
	}
	patch := mergePatch(before, patchedParts(app))
	spec := patch["spec"]
	changed, _ := patch["metadata"].(map[string]any)
	maps.Copy(meta, changed)
	patch["apiVersion"], patch["kind"], patch["metadata"] = "argoproj.io/v1alpha1", "Application", meta
	_, err = s.api.MergePatchCR(ctx, "argoproj.io", "v1alpha1", "applications", s.cfg.ArgoNamespace, dbID, patch)
	if kamajik8s.Conflict(err) || kamajik8s.NotFound(err) { // written, or deleted, since the read
		return ErrBackupConflict
	}
	if err != nil {
		return err
	}
	if spec != nil {
		s.endSync(ctx, app, dbID)
	}
	return nil
}

// patchedParts are the parts of an Application that a change may touch, as plain JSON.
func patchedParts(app map[string]any) map[string]any {
	parts, _ := plainJSON(map[string]any{"spec": app["spec"], "metadata": map[string]any{
		"labels": dig(app, "metadata", "labels"), "annotations": dig(app, "metadata", "annotations")}}).(map[string]any)
	return parts
}

// mergePatch is the JSON merge patch (RFC 7386) that makes after of before, two plain JSON objects: only what differs, with
// null for a key that is gone.
func mergePatch(before, after map[string]any) map[string]any {
	patch := map[string]any{}
	for k, next := range after {
		has, there := before[k]
		if reflect.DeepEqual(has, next) && there {
			continue
		}
		patch[k] = next
		if next, ok := next.(map[string]any); ok {
			has, _ := has.(map[string]any)
			patch[k] = mergePatch(has, next)
		}
	}
	for k := range before {
		if _, kept := after[k]; !kept {
			patch[k] = nil
		}
	}
	return patch
}

// PatchDatabaseValues mutates the Application's helm values in place (RESIZE, SCALE_REPLICAS…):
// same chart pin, same merge patch.
func (s *Service) PatchDatabaseValues(ctx context.Context, dbID string, mutate func(values map[string]any) error) error {
	return s.PatchDatabaseApp(ctx, dbID, func(app map[string]any) error {
		values, _ := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)
		if values == nil {
			return fmt.Errorf("dbaas: database %s: application carries no values", dbID)
		}
		return mutate(values)
	})
}

// SetChartVersion re-pins the database's Application onto a chart version (the "platform
// update"). ArgoCD re-renders the SAME desired state with the new chart. Never an older one: that chart may not know
// what the newer one made. So the target is one exact version; a database whose pin is a range or a name counts as on
// the version ArgoCD resolved that pin to, and is not moved while that is not known. And no MariaDB of several instances
// that may still lose writes (mariaDBHeld), or whose instances are not all well (mariaDBNotWhole), to a chart that restarts
// it.
//
// ArgoCD writes the status of the Application all the time, and a write of ours over an older revision is refused. The
// target is one version and every rule below is read again from the newer object, so such a refusal is only tried again.
func (s *Service) SetChartVersion(ctx context.Context, dbID, version string) error {
	for try := 1; ; try++ {
		err := s.setChartVersion(ctx, dbID, version)
		if !errors.Is(err, ErrBackupConflict) || try == 5 {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(try) * 100 * time.Millisecond):
		}
	}
}

func (s *Service) setChartVersion(ctx context.Context, dbID, version string) error {
	if version == "" {
		return fmt.Errorf("dbaas: chart version is required")
	}
	return s.PatchDatabaseApp(ctx, dbID, func(app map[string]any) error {
		src, _ := dig(app, "spec", "source").(map[string]any)
		if src == nil {
			return fmt.Errorf("dbaas: database %s: application carries no source", dbID)
		}
		if postgresOSBase(app) != "" && !chartReadsOSBase(version) {
			return errChartWithoutOSBase
		}
		next, has := exactChart(version), chartOf(app)
		if next == "" {
			return conflict(fmt.Sprintf("the provider's chart version %q is not one exact version, such as 0.6.3, so nothing says that it is not older than the one this database has", version))
		}
		if has == "" {
			return conflict(fmt.Sprintf("this database's chart version %q is not one exact version, and ArgoCD does not say which chart it runs. Wait until it does, then try again", digStr(src, "targetRevision")))
		}
		if semver.Compare(next, has) < 0 {
			return conflict(fmt.Sprintf("this database is on chart %s, and a database does not go back to an older chart (%s)", has[1:], next[1:]))
		}
		if chartAtLeast(version, mariaDBSettingsChart) && !chartAtLeast(has, mariaDBSettingsChart) && mariaDBHeld(app) {
			return conflict(fmt.Sprintf("chart %s restarts this MariaDB database with several instances, which can lose writes until chart 0.6.2, 0.6.3 or 0.6.4 is fully applied. "+
				"Put one of these on the provider first, move the database to it, and wait until that sync has succeeded", next[1:]))
		}
		if chartAtLeast(version, mariaDBSettingsChart) && !chartAtLeast(has, mariaDBSettingsChart) {
			if err := s.mariaDBNotWhole(ctx, app); err != nil {
				return err
			}
		}
		held := holdForImage(app, false)
		src["targetRevision"] = version
		s.cfg.setStaging(appValues(app))
		return held()
	})
}

// chartOf is the chart version of a database as exactChart writes it: its pin, or what ArgoCD resolved a range or a name to.
// "" while ArgoCD does not say.
func chartOf(app map[string]any) string {
	pin := digStr(app, "spec", "source", "targetRevision")
	if has := exactChart(pin); has != "" || digStr(app, "status", "sync", "comparedTo", "source", "targetRevision") != pin {
		return has
	}
	return exactChart(digStr(app, "status", "sync", "revision"))
}

// exactChart is a chart version as semver compares it ("v0.6.3"), "" for a range ("0.6", "0.6.x") or a name.
func exactChart(version string) string {
	v := "v" + strings.TrimPrefix(version, "v")
	if !semver.IsValid(v) || semver.Canonical(v)+semver.Build(v) != v {
		return ""
	}
	return v
}

// DatabasePin is one managed database's chart pin — the admin bump surface's row.
type DatabasePin struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	ProjectID    string `json:"projectId"`
	Engine       string `json:"engine"`
	ChartVersion string `json:"chartVersion"`
	// Notice says why a PostgreSQL database gets no more fixes where it is (postgresNotice).
	Notice string `json:"notice,omitempty"`
}

// ListDatabasePins lists every proxcloud-managed database on this provider with its chart pin
// (ownership-labelled Applications only).
func (s *Service) ListDatabasePins(ctx context.Context) ([]DatabasePin, error) {
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace, LabelService+"="+s.serviceID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return nil, err
	}
	out := make([]DatabasePin, 0, len(apps))
	for _, app := range apps {
		if dig(app, "metadata", "deletionTimestamp") != nil {
			continue
		}
		id := digStr(app, "metadata", "name")
		if id == "" {
			continue
		}
		out = append(out, DatabasePin{
			ID:           id,
			Name:         digStr(app, "metadata", "annotations", AnnotationDisplayName),
			ProjectID:    digStr(app, "metadata", "labels", LabelProject),
			Engine:       digStr(app, "spec", "source", "helm", "valuesObject", "engine"),
			ChartVersion: digStr(app, "spec", "source", "targetRevision"),
			Notice:       postgresNotice(app, s.cfg.ChartVersion),
		})
	}
	return out, nil
}

// generatePassword mints a 24-char alphanumeric secret (~143 bits) — URI-safe without escaping.
func generatePassword() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	out := make([]byte, 24)
	for i := range out {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", fmt.Errorf("dbaas: generate password: %w", err)
		}
		out[i] = alphabet[n.Int64()]
	}
	return string(out), nil
}
