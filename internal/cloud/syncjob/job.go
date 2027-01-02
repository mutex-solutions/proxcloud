// Package syncjob is the minimal live resource-sync driver: for each ENABLED project, for
// each CLOUD external service it is attached to, list the cloud's SERVER + PORT resources and
// upsert them into the `cloudResource` cache (stamped with the ProxCloud project id + region) so
// the metrics job + charge loop have a cache to read.
//
// This is the read-sync MVP — the full createOrUpdate dispatch (shouldBeDeleted /
// isNeededToUpdate / delete-of-vanished + the wasUserDeletedAfter guard) is a later slice.
// The CloudClient build is injectable (live default), so the walk is testable.
package syncjob

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// CephClientFactory builds an ADMIN-keyed ceph-s3 CloudClient scoped to a project's RGW user
// (Project.StoreUser). Admin keys are enough for the bucket list+stats the sync/billing meter reads (no
// project S3 keys needed). Injectable so the ceph sync walk is testable against a fake.
type CephClientFactory func(ctx context.Context, es *externalservice.ExternalService, region string, p *project.Project) (*client.Client, error)

// KamajiFactory builds the Managed-Kubernetes service for a kamaji provider (management-cluster
// client from the provider kubeconfig). Injectable so the kamaji sync walk is testable.
type KamajiFactory func(es *externalservice.ExternalService) (*kamaji.Service, error)

// DbaasFactory builds the Managed-Database service for a dbaas provider (DB-cluster client from
// the provider kubeconfig). Injectable so the dbaas sync walk is testable.
type DbaasFactory func(es *externalservice.ExternalService) (*dbaas.Service, error)

// ProxmoxFactory builds the Proxmox VE service for a proxmox provider (admin-token client).
// Injectable so the pve sync walk is testable against an httptest fake.
type ProxmoxFactory func(es *externalservice.ExternalService) (*pve.Service, error)

// SandboxFactory builds the sandbox service for a sandbox provider. Injectable for tests.
type SandboxFactory func(es *externalservice.ExternalService) (*sandbox.Service, error)

type Job struct {
	sandboxFor    SandboxFactory
	projects      *project.Repo
	services      *externalservice.Service
	cloud         *cloud.Repo
	cephClientFor CephClientFactory
	kamajiFor     KamajiFactory
	dbaasFor      DbaasFactory
	pveFor        ProxmoxFactory
	publicIPs     PublicIPLister
	ipInventory   *project.PublicIPRepo
	audit         *audit.Service
	incidents     PVEIncidentRecorder
	saveUse       func(context.Context, []cloud.ServerUse) error
	sdnLock       *lock.ShedLock
	sdnWait       time.Duration
	installedOn   func(ctx context.Context, serviceID string) (bool, error)
	runActive     func(ctx context.Context, installationID string) (bool, error)
	shareAccess   func(ctx context.Context, projectID string) error
	hostedZones   func(ctx context.Context, projectID, serviceID string) (int, error)
	staleSeeds    func(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) error
	stopped       func(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, projectID string) error
	restoredIP    func(ctx context.Context, ps *pve.Service, vm *pve.ClusterResource) error
	loadBalancers func(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) error
	workerFW      func(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) error
	nodeTemplates func(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) error
	csiVolumes    func(region, projectID string, es *externalservice.ExternalService) providers.Provider
	now           func() time.Time
	log           *slog.Logger
	// projectTimeout bounds one project's pass in Run, and syncPlatformAccess in all (0 = none); runs counts Run calls, for the rotating start.
	projectTimeout time.Duration
	runs           atomic.Int64
	conflicts      sync.Map // the address conflicts already told (claim)
	// platformVolumes reads the volumes of an installation's platform cluster (databasedisks.go).
	platformVolumes func(ctx context.Context, installationID string) (dbaas.Volumes, error)
	// kamajiRows reads the cached Kubernetes cluster rows of one project and provider (nil = the cloud repo).
	kamajiRows func(ctx context.Context, serviceID, projectID string) ([]cloud.CloudResource, error)
}

func New(projects *project.Repo, services *externalservice.Service, cloudRepo *cloud.Repo, log *slog.Logger) *Job {
	if log == nil {
		log = slog.Default()
	}
	return &Job{
		projects: projects, services: services, cloud: cloudRepo,
		cephClientFor: func(ctx context.Context, es *externalservice.ExternalService, region string, p *project.Project) (*client.Client, error) {
			return es.ObjectClient(ctx, region, "", "", p.StoreUser(es), nil)
		},
		kamajiFor: func(es *externalservice.ExternalService) (*kamaji.Service, error) {
			return kamaji.New(es.KamajiConfig(), es.ID)
		},
		dbaasFor: func(es *externalservice.ExternalService) (*dbaas.Service, error) {
			return es.DbaasService(nil)
		},
		pveFor: func(es *externalservice.ExternalService) (*pve.Service, error) {
			return pve.NewService(es.PVEConfig(), es.ID, es.PVEPoolPrefix())
		},
		sandboxFor: func(es *externalservice.ExternalService) (*sandbox.Service, error) {
			return sandbox.New(es.SandboxConfig(), es.ID)
		},
		now: func() time.Time { return time.Now().UTC() },
		log: log,
	}
}

func (j *Job) WithCephClientFactory(f CephClientFactory) *Job { j.cephClientFor = f; return j }
func (j *Job) WithKamajiFactory(f KamajiFactory) *Job         { j.kamajiFor = f; return j }
func (j *Job) WithDbaasFactory(f DbaasFactory) *Job           { j.dbaasFor = f; return j }
func (j *Job) WithProxmoxFactory(f ProxmoxFactory) *Job       { j.pveFor = f; return j }
func (j *Job) WithSandboxFactory(f SandboxFactory) *Job       { j.sandboxFor = f; return j }
func (j *Job) WithNow(now func() time.Time) *Job              { j.now = now; return j }

// WithProjectTimeout bounds one project's pass in the services sync (0 = no bound).
func (j *Job) WithProjectTimeout(d time.Duration) *Job { j.projectTimeout = d; return j }

// WithSDNLock enables the isolation reconcile: it edits the rules a network change also edits, so
// it takes the same lock (nil = no reconcile).
func (j *Job) WithSDNLock(l *lock.ShedLock) *Job { j.sdnLock = l; return j }

// WithSDNWait lets a scheduled run wait for that lock, for d in all (0 = never): a run walks over every project, so a wait
// for each of them would leave no time for the last ones.
func (j *Job) WithSDNWait(d time.Duration) *Job { j.sdnWait = d; return j }

// WithPlatformInstallations wires the lookup of a provider's managed-services installation (any phase, a draft too).
// Only such a provider gets the provider-level isolation write; nil (the platform feature is off) = none does.
func (j *Job) WithPlatformInstallations(f func(ctx context.Context, serviceID string) (bool, error)) *Job {
	j.installedOn = f
	return j
}

// WithPlatformRunActive wires whether a run of a managed-services installation is not finished. The sandbox pass asks
// it to tell a provider whose sandboxes a run is still building from one that lost its kubeconfig (logSandboxWorkers);
// nil = every missing kubeconfig is an error.
func (j *Job) WithPlatformRunActive(f func(ctx context.Context, installationID string) (bool, error)) *Job {
	j.runActive = f
	return j
}

// WithShareAccess wires the reconcile of a project's file share exports to its addresses (nil = none).
func (j *Job) WithShareAccess(f func(ctx context.Context, projectID string) error) *Job {
	j.shareAccess = f
	return j
}

// WithHostedZones wires the state of a project's zones at Cloudflare (project.Handler.RefreshHostedZones; nil = none).
func (j *Job) WithHostedZones(f func(ctx context.Context, projectID, serviceID string) (int, error)) *Job {
	j.hostedZones = f
	return j
}

// SyncOne runs the sync for a single project — the admin POST /project/{id}/sync leg.
// An empty serviceID syncs an enabled project's attached CLOUD services. A
// disabled project gets only existing-cluster cleanup, including on a scoped
// Kamaji request. A scoped request for other providers keeps its existing gate.
// ponytail: no distributed lock — the cron sync is idempotent-upsert so a concurrent run is
// harmless. Add a datastore lock (servicesSync-{p}-{es}, ~2min) if syncs ever fight.
func (j *Job) SyncOne(ctx context.Context, projectID, serviceID string) error {
	ctx = withRunAnswers(withInventoryFailures(ctx))
	p, err := j.projects.FindByID(ctx, projectID)
	if err != nil {
		return err
	}
	if p == nil {
		return fmt.Errorf("project %s not found", projectID)
	}
	if serviceID == "" {
		if !p.IsEnabled() {
			// Other provider kinds are not read for a disabled project; its Kubernetes clusters still run and are
			// reconciled so that a vanished cluster and an obsolete MachineDeployment do not outlive it.
			j.syncDisabledKamajiProjects(ctx, []project.Project{*p}, map[string]*externalservice.ExternalService{}, false)
			return nil
		}
		j.syncProject(ctx, p, map[string]*externalservice.ExternalService{})
		return nil
	}
	es, err := j.services.Get(ctx, serviceID)
	if err != nil {
		return err
	}
	if es == nil {
		return fmt.Errorf("external service %s not found", serviceID)
	}
	if es.Type != externalservice.TypeCloud {
		return nil
	}
	if es.IsKamaji() && !p.IsEnabled() {
		if p.IsDisabled() && p.HasService(serviceID) {
			j.cleanupDisabledKamaji(ctx, p, es)
		}
		return nil
	}
	j.syncService(ctx, p, es)
	return nil
}

// WithStaleSeeds wires the cleanup of seeds whose VM is gone (nil = none).
func (j *Job) WithStaleSeeds(f func(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) error) *Job {
	j.staleSeeds = f
	return j
}

// WithStoppedServers wires the start of a project's servers that an interrupted action left off (nil = none).
func (j *Job) WithStoppedServers(f func(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, projectID string) error) *Job {
	j.stopped = f
	return j
}

// WithRestoredAddresses wires the check of a restored server's public address against the allocations (nil = none).
func (j *Job) WithRestoredAddresses(f func(ctx context.Context, ps *pve.Service, vm *pve.ClusterResource) error) *Job {
	j.restoredIP = f
	return j
}

// WithCSIVolumes wires the VOLUME rows of a project's tenant cluster disks on a Proxmox provider, from the CSI
// gateway's registry (nil = none). They reconcile after the PVE volumes, which leave them alone.
func (j *Job) WithCSIVolumes(f func(region, projectID string, es *externalservice.ExternalService) providers.Provider) *Job {
	j.csiVolumes = f
	return j
}

// WithLoadBalancers wires the pass over a provider's load balancers (nil = none).
func (j *Job) WithLoadBalancers(f func(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) error) *Job {
	j.loadBalancers = f
	return j
}

// WithWorkerFirewalls wires the pass that keeps the workers of protected Kubernetes clusters behind the VM firewall
// (project.Handler.ReconcileWorkerFirewalls; nil = none).
func (j *Job) WithWorkerFirewalls(f func(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) error) *Job {
	j.workerFW = f
	return j
}

// WithNodeTemplates wires the pass over the templates Template updates imported for a provider: onboot on the
// Kubernetes node templates, a graphical display on all of them (templateupdates.SyncImportedTemplates; nil = none).
func (j *Job) WithNodeTemplates(f func(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) error) *Job {
	j.nodeTemplates = f
	return j
}

// startAtBoot makes the machines of tenant Kubernetes clusters start with their Proxmox node: onboot on the node
// templates this portal imported, which every new clone copies, and on the running workers of the clusters this
// portal has (docs/managed-services.md, "After a Proxmox node reboots"). Both write only what lacks it. The template
// pass also moves a template with a serial display to a graphical one (docs/template-updates.md); a template does not
// run, so that write lands at once.
func (j *Job) startAtBoot(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) {
	if j.nodeTemplates != nil {
		if err := j.nodeTemplates(ctx, ps, es); err != nil {
			j.log.Warn("syncjob: imported templates start at boot and display", "serviceId", es.ID, "err", err)
		}
	}
	err := ps.StartWorkersAtBoot(ctx, func(ctx context.Context, projectID, clusterID string) (bool, error) {
		clusters, err := j.cloud.FindByProjectAndType(ctx, projectID, cloud.TypeKubernetesCluster)
		return slices.ContainsFunc(clusters, func(c cloud.CloudResource) bool { return c.ExternalID == clusterID }), err
	})
	if err != nil {
		j.log.Warn("syncjob: kubernetes workers start at boot", "serviceId", es.ID, "err", err)
	}
}

// Run syncs every ENABLED project's CLOUD-service resources. Returns the total SERVER+PORT
// resources synced. Per-project / per-service failures are logged and skipped.
func (j *Job) Run(ctx context.Context) (int, error) {
	left := new(atomic.Int64)
	left.Store(int64(j.sdnWait))
	total, _, err := j.RunWithResult(context.WithValue(ctx, sdnWaitKey{}, left), "")
	return total, err
}

// RunWithResult runs the same full sync as Run and also reports whether this pass found the requested
// Proxmox provider ready for setup. Never infer that from the stored checks: a scheduled run writes them too.
func (j *Job) RunWithResult(ctx context.Context, serviceID string) (int, bool, error) {
	ctx = withRunAnswers(withInventoryFailures(ctx))
	j.syncPlatformAccess(ctx)
	projects, err := j.projects.AllEnabled(ctx)
	if err != nil {
		return 0, false, err
	}
	esCache := map[string]*externalservice.ExternalService{}
	total := 0
	// A run has a time limit (the scheduler's), so it may not get to every project. The walk starts one project
	// further at every run: the projects a short run leaves out are the first of the next, never always the same. It gets
	// a part of the time only: the passes after it are the provider's, and a site too large for one run needs them too.
	walk, endWalk := shareOfTime(ctx, 0.7)
	defer endWalk()
	start, synced := 0, 0
	if n := len(projects); n > 0 {
		start = int(j.runs.Add(1)-1) % n
	}
	for ; synced < len(projects); synced++ {
		p := &projects[(start+synced)%len(projects)]
		j.askProviders(walk, p, esCache)
		// One project whose provider hangs must not use up the run for the projects after it.
		pctx, cancel := walk, context.CancelFunc(func() {})
		if j.projectTimeout > 0 {
			pctx, cancel = context.WithTimeout(walk, j.projectTimeout)
		}
		total += j.syncProject(pctx, p, esCache)
		if pctx.Err() != nil && walk.Err() == nil {
			j.log.Warn("syncjob: a project's sync hit its time limit; what it did not get to waits for the next run", "project", p.ID, "limit", j.projectTimeout)
		}
		cancel()
		if walk.Err() != nil {
			break // this project may be cut too
		}
	}
	var cut error
	if synced < len(projects) {
		cut = fmt.Errorf("the time for the projects ended after %d of %d: %w", synced, len(projects), walk.Err())
		j.log.Warn("syncjob: the run ended before every project was synced; the rest come first at the next run",
			"synced", synced, "projects", len(projects), "err", walk.Err())
		if ctx.Err() != nil {
			return total, false, ctx.Err()
		}
		// Nothing proved the inventory of the others in this run: what deletes on the word of a list waits.
		for k := synced; k < len(projects); k++ {
			p := &projects[(start+k)%len(projects)]
			for _, id := range p.ServiceIDs() {
				markInventoryFailure(ctx, id, p.ID)
			}
		}
	}
	if disabled, derr := j.projects.AllDisabled(ctx); derr != nil {
		j.log.Error("syncjob: list disabled projects for Kubernetes reconciliation", "err", derr)
	} else {
		dctx, cancel := shareOfTime(ctx, 0.5)
		total += j.syncDisabledKamajiProjects(dctx, disabled, esCache, true)
		cancel()
	}
	j.sweepKamajiOrphans(ctx)
	if cut == nil { // it takes a walk over every project to say that nothing is missing any more
		j.checkBucketSizes(ctx, projects)
	}
	return total, j.detectProxmoxCapabilities(ctx, serviceID), cut
}

// shareOfTime is ctx with a part of the time it has left, so that what comes after has the rest. A ctx without a deadline
// (a run that an operator started) gets none.
func shareOfTime(ctx context.Context, part float64) (context.Context, context.CancelFunc) {
	end, limited := ctx.Deadline()
	if !limited {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, time.Duration(part*float64(time.Until(end))))
}

// checkBucketSizes stores, once per sync cycle and after its projects, what the RustFS stores did not say of their buckets'
// sizes as config.bucketSizes {reason, since, at}: the provider's page shows it. The client has logged it. It is taken
// away by the first sync that reads the store and misses nothing, or once no enabled project can ask the store.
func (j *Job) checkBucketSizes(ctx context.Context, projects []project.Project) {
	services, err := j.services.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		j.log.Error("syncjob: list services for the sizes of buckets", "err", err)
		return
	}
	for i := range services {
		es := &services[i]
		if !es.IsRustFS() {
			continue
		}
		prev := es.BucketSizes()
		next := externalservice.BucketSizes{At: j.now()}
		var asked bool
		next.Reason, next.Since, asked = client.RustFSUnmeasured(ctx, es.CephConfig("", "", "", ""))
		if next.Reason == "" && prev.Reason == "" {
			continue
		}
		if _, gone := es.DataGoneSince(); !asked && !gone && slices.ContainsFunc(projects, func(p project.Project) bool { return p.HasService(es.ID) }) {
			continue // this sync did not get to the store: what is known of it stays
		}
		if next.Since.IsZero() { // the store did not say it: since the sync that found it first
			if next.Since = next.At; prev.Reason != "" {
				next.Since = prev.Since
			}
		}
		if err := j.services.SetBucketSizes(ctx, es.ID, next); err != nil {
			j.log.Error("syncjob: save which sizes of buckets are missing", "serviceId", es.ID, "err", err)
		}
	}
}

// syncDisabledKamajiProjects runs only the Kubernetes leg for disabled projects: their clusters keep
// running, and the services sync normally leaves a disabled project out, so a cluster deleted on the management cluster
// would only lose its row on a read and an obsolete MachineDeployment would stay (and be billed) until then. Only
// already cached rows are listed, so no row is inserted and no autoscale/announcer value is written for a suspended
// project. The provider must be enabled too: a disabled provider's resources are left as last known. Other provider
// kinds are not read for these projects. withTimeout mirrors Run's per-project limit; SyncOne has none.
func (j *Job) syncDisabledKamajiProjects(ctx context.Context, projects []project.Project, esCache map[string]*externalservice.ExternalService, withTimeout bool) int {
	total := 0
	for i := range projects {
		if ctx.Err() != nil {
			j.log.Warn("syncjob: the run ended before every disabled project's Kubernetes clusters were reconciled; the rest wait for the next run",
				"reconciled", i, "projects", len(projects), "err", ctx.Err())
			return total
		}
		p := &projects[i]
		if !p.IsDisabled() {
			continue // deletion and other terminal states have their own lifecycle
		}
		pctx, cancel := ctx, context.CancelFunc(func() {})
		if withTimeout && j.projectTimeout > 0 {
			pctx, cancel = context.WithTimeout(ctx, j.projectTimeout)
		}
		for _, serviceID := range p.ServiceIDs() {
			es, err := j.cachedService(pctx, serviceID, esCache)
			if err != nil {
				j.log.Error("syncjob: resolve external service", "project", p.ID, "serviceId", serviceID, "err", err)
				continue
			}
			total += j.cleanupDisabledKamaji(pctx, p, es)
		}
		if pctx.Err() != nil && ctx.Err() == nil {
			j.log.Warn("syncjob: a disabled project's Kubernetes reconciliation hit its time limit; what it did not get to waits for the next run", "project", p.ID, "limit", j.projectTimeout)
		}
		cancel()
	}
	return total
}

// detectProxmoxCapabilities re-detects every proxmox provider's storage capabilities once per
// sync cycle (config.capabilities), so a storage added, removed or disabled — or a node joining
// or leaving — shows up without an admin action.
func (j *Job) detectProxmoxCapabilities(ctx context.Context, serviceID string) bool {
	services, err := j.services.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		j.log.Error("syncjob: list services for pve capability detection", "err", err)
		return false
	}
	ready := false
	for i := range services {
		es := &services[i]
		if es.IsDisabled() || !es.IsProxmox() {
			continue
		}
		ps, err := j.pveFor(es)
		if err != nil {
			j.log.Error("syncjob: build pve client for capability detection", "serviceId", es.ID, "err", err)
			continue
		}
		if !j.answers(ctx, ps, es) {
			continue
		}
		_, storageErr := j.services.DetectPVECapabilities(ctx, es, ps.C)
		if storageErr != nil {
			j.log.Warn("syncjob: pve capability detection", "serviceId", es.ID, "err", storageErr)
		}
		firewallOK := j.checkFirewallEnforced(ctx, ps, es)
		networkOK := j.checkNetworkChanges(ctx, ps, es)
		// A project whose inventory could not be proved in this run (inventoryFailed) holds back only what deletes on
		// the word of a list: its own rows and what follows them (syncProxmoxService), and of the provider's passes
		// the seed sweep (a seed whose SERVER row is gone) and the sandbox pass's sweep (firewall generations no
		// worker it lists refers to).
		// An unresolved upload can itself make inventory untrusted. Only the fence
		// reconciliation is independent of inventory; normal seed cleanup is not.
		if err := ps.ReconcileSeedUploads(ctx); err != nil {
			j.log.Warn("syncjob: reconcile seed uploads", "serviceId", es.ID, "err", err)
		}
		untrusted := inventoryFailed(ctx, es.ID, "")
		if j.staleSeeds != nil && !untrusted {
			if err := j.staleSeeds(ctx, ps, es); err != nil {
				j.log.Warn("syncjob: drop stale seeds", "serviceId", es.ID, "err", err)
			}
		}
		// The passes from here on run whatever a project's inventory said. None reads the rows a failed proof kept:
		// each asks Proxmox itself and acts on the portal's own records (the balancer rows, the address allocations,
		// the provider's settings, the clusters), and none removes anything because a VM is missing from a list. They
		// repair and add. The load balancer pass starts a stopped appliance and loads a config again: in the
		// v0.11.0-rc.1 drill a stopped appliance made its project untrusted, which stopped this pass, the one that
		// starts it, and with it the provider isolation, worker firewalls, start at boot and sandbox fence of every
		// tenant of the provider (N2-1). A tenant's change and a cluster's controller run the same apply at any time
		// without asking this sync.
		if j.loadBalancers != nil {
			if err := j.loadBalancers(ctx, ps, es); err != nil {
				j.log.Warn("syncjob: load balancers", "serviceId", es.ID, "err", err)
			}
		}
		j.reconcileProviderIsolation(ctx, ps, es)
		j.checkSDNReloads(ctx, ps, es)
		if j.workerFW != nil {
			if err := j.workerFW(ctx, ps, es); err != nil {
				j.log.Error("syncjob: kubernetes worker firewalls", "serviceId", es.ID, "err", err)
			}
		}
		j.startAtBoot(ctx, ps, es)
		if err := j.reconcileSandboxWorkers(ctx, ps, es, !untrusted); err != nil {
			j.logSandboxWorkers(ctx, es, err)
		}
		if es.ID == serviceID {
			ready = syncsProxmox(es) && storageErr == nil && firewallOK && networkOK && !untrusted
		}
	}
	return ready && ctx.Err() == nil
}

func (j *Job) checkSDNReloads(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) {
	if err := j.services.RefreshPVESDNReloads(ctx, es, ps.C, j.log); err != nil {
		j.log.Warn("syncjob: could not refresh SDN reload warnings", "serviceId", es.ID)
	}
}

// Audit actions of the site's firewall state: one row when a provider stops enforcing (or for another reason than
// before), one when it enforces again.
const (
	auditFirewallNotEnforced = "FIREWALL_NOT_ENFORCED"
	auditFirewallEnforced    = "FIREWALL_ENFORCED"
)

// checkFirewallEnforced reads, once per sync cycle, whether the provider's site applies firewall rules at all
// (pve.Service.CheckFirewall) and stores the answer as config.firewallEnforced {ok, reason, at}: the provider's page
// and the tenant's service answer show it. A change of the answer is an ERROR line (INFO when it enforces again) and
// one audit row; a pass that reads what the last one read writes only the time. A rule of the product's that Proxmox
// skips is the state's warning (operator only, ok stays true): one WARN line when it changes. A site that cannot be
// asked keeps its last state: an unreachable Proxmox is not a firewall that is off. The cut off clones that hold back the
// delete of security groups go with it (operator only). Nothing is refused here, and one
// thing is repaired: a project's VM that names a deleted group of the product loses the reference.
func (j *Job) checkFirewallEnforced(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) bool {
	reason, warning, err := ps.CheckFirewall(ctx)
	if err != nil {
		j.log.Warn("syncjob: read the site's firewall state; the stored state stays", "serviceId", es.ID, "err", err)
		return false
	}
	now := j.now()
	next := externalservice.PVEFirewallEnforced{OK: reason == "", Reason: reason, Warning: warning, At: now}
	prev, known := es.PVEFirewallEnforced()
	if next.UnfinishedClones, err = ps.UnfinishedClones(ctx); err != nil {
		j.log.Warn("syncjob: look for clones that were cut off; the stored answer stays", "serviceId", es.ID, "err", err)
		next.UnfinishedClones = prev.UnfinishedClones
	}
	if err := j.services.SetPVEFirewallEnforced(ctx, es.ID, next); err != nil {
		j.log.Error("syncjob: save the site's firewall state", "serviceId", es.ID, "err", err)
		return false // not announced: the next pass still sees the change
	}
	if warning != "" && warning != prev.Warning {
		j.log.Warn("proxmox firewall skips a rule of this product: a rule names an IP set that is gone",
			"serviceId", es.ID, "service", es.Name, "warning", warning)
	}
	if next.UnfinishedClones != "" && next.UnfinishedClones != prev.UnfinishedClones {
		j.log.Warn("unfinished VMs of clones that were cut off hold back the delete of security groups; only root can remove them "+
			`(docs/cloud-integration.md, "A clone that was cut off")`, "alert", "pve_clone_left", "serviceId", es.ID, "service", es.Name, "vms", next.UnfinishedClones)
	}
	switch {
	case known && prev.OK == next.OK && prev.Reason == next.Reason, !known && next.OK:
	case !next.OK:
		j.log.Error("proxmox firewall not enforcing: security groups, address filters and tenant isolation are not applied on this provider",
			"alert", "pve_firewall_not_enforced", "serviceId", es.ID, "service", es.Name, "reason", reason)
		j.providerAudit(es, auditFirewallNotEnforced, audit.OutcomeFailure, reason, now, nil)
	default:
		j.log.Info("proxmox firewall enforcing again", "serviceId", es.ID, "service", es.Name, "was", prev.Reason)
		j.providerAudit(es, auditFirewallEnforced, audit.OutcomeSuccess, "", now, nil)
	}
	return next.OK
}

// Audit actions of the site's network changes: one row when they are paused (or for another reason than before), one
// when they go through again.
const (
	auditNetworkChangesPaused  = "NETWORK_CHANGES_PAUSED"
	auditNetworkChangesResumed = "NETWORK_CHANGES_RESUMED"
)

// checkNetworkChanges stores, once per sync cycle, whether a network change would be refused on the provider's site
// (pve.Service.BeforeApply) as config.networkChanges {ok, reason, at}: the provider's page and the setup status show it.
// Announced like the firewall state: an ERROR line and an audit row on a change only. A node that cannot be read is one
// of the reasons; a site whose list of nodes or SDN layout cannot be read keeps its last state. So does a site with a
// change in progress (the lock is busy): until a node has loaded it, Proxmox calls that node's configuration too old.
// The refusal itself does not wait for this: every change reads the site fresh. Nor does this wait for the lock.
func (j *Job) checkNetworkChanges(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) bool {
	ctx, unlock, ok, err := j.lockSDN(ctx, 0)
	if err != nil {
		j.log.Warn("syncjob: read whether network changes can be applied: sdn lock; the stored state stays", "serviceId", es.ID, "err", err)
	}
	if err != nil || !ok {
		return false
	}
	defer unlock()
	err = ps.BeforeApply(ctx)
	var paused *pve.ApplyRefused
	reason := ""
	if errors.As(err, &paused) {
		reason = paused.Reason
	} else if err != nil {
		j.log.Warn("syncjob: read whether network changes can be applied; the stored state stays", "serviceId", es.ID, "err", err)
		return false
	}
	now := j.now()
	prev, _ := es.PVENetworkChanges()
	if err := j.services.SetPVENetworkChanges(ctx, es.ID, externalservice.PVENetworkChanges{OK: reason == "", Reason: reason, At: now}); err != nil {
		j.log.Error("syncjob: save whether network changes can be applied", "serviceId", es.ID, "err", err)
		return false // not announced: the next pass still sees the change
	}
	switch {
	case prev.Reason == reason: // also a first read that finds nothing
	case reason != "":
		j.log.Error("network changes are paused on this provider: applying one could cut tenants off the platform or activate an edit that somebody has not applied",
			"alert", "network_changes_paused", "serviceId", es.ID, "service", es.Name, "reason", reason)
		j.providerAudit(es, auditNetworkChangesPaused, audit.OutcomeFailure, reason, now, nil)
	default:
		j.log.Info("network changes are applied again", "serviceId", es.ID, "service", es.Name, "was", prev.Reason)
		j.providerAudit(es, auditNetworkChangesResumed, audit.OutcomeSuccess, "", now, nil)
	}
	return reason == ""
}

// lockSDN takes the lock that a network change holds while it is staged and applied; !ok = one is in progress. A
// job without the lock (WithSDNLock) has none to wait for.
func (j *Job) lockSDN(ctx context.Context, wait time.Duration) (work context.Context, unlock func(), ok bool, err error) {
	if j.sdnLock == nil {
		return ctx, func() {}, true, nil
	}
	return project.HoldSDN(ctx, ctx, j.sdnLock, wait)
}

// sdnWaitKey holds what a scheduled run has left of its wait (WithSDNWait). A sync that somebody asked for has none.
type sdnWaitKey struct{}

// awaitSDN is lockSDN for a repair that would otherwise wait for the next run.
func (j *Job) awaitSDN(ctx context.Context) (work context.Context, unlock func(), ok bool, err error) {
	left, _ := ctx.Value(sdnWaitKey{}).(*atomic.Int64)
	if left == nil {
		return j.lockSDN(ctx, 0)
	}
	began := time.Now()
	defer func() { left.Add(-int64(time.Since(began))) }()
	return j.lockSDN(ctx, time.Duration(left.Load()))
}

func (j *Job) syncProject(ctx context.Context, p *project.Project, esCache map[string]*externalservice.ExternalService) int {
	count := 0
	for _, serviceID := range p.ServiceIDs() {
		es, err := j.cachedService(ctx, serviceID, esCache)
		if err != nil {
			j.log.Error("syncjob: resolve external service", "project", p.ID, "serviceId", serviceID, "err", err)
			continue
		}
		if es.Type != externalservice.TypeCloud {
			continue
		}
		count += j.syncService(ctx, p, es)
	}
	return count
}

// cachedService is a provider as this run read it first.
func (j *Job) cachedService(ctx context.Context, id string, esCache map[string]*externalservice.ExternalService) (*externalservice.ExternalService, error) {
	if es := esCache[id]; es != nil {
		return es, nil
	}
	es, err := j.services.Get(ctx, id)
	if err == nil {
		esCache[id] = es
	}
	return es, err
}

// syncsProxmox reports whether es is a Proxmox provider the sync reads.
func syncsProxmox(es *externalservice.ExternalService) bool {
	return es.IsProxmox() && es.ServiceEnabledInRegion("compute", es.PVERegion())
}

// syncsPowerDNS reports whether es is a PowerDNS provider the sync reads.
func syncsPowerDNS(es *externalservice.ExternalService) bool {
	return es.IsPowerDNS() && es.ServiceEnabledInRegion("dns", es.CephRegion())
}

func (j *Job) syncService(ctx context.Context, p *project.Project, es *externalservice.ExternalService) int {
	if since, gone := es.DataGoneSince(); gone {
		// Nothing is there to ask. Its rows ended with the run that deleted it: only one that a request under way wrote
		// just after that can be left.
		var n int
		err := j.cloud.DB().WithTx(ctx, func(ctx context.Context) error {
			current, err := j.services.LockBillingProvider(ctx, es)
			if err != nil || !current {
				return err
			}
			n, err = j.cloud.EndRows(ctx, pgdoc.M{"serviceId": es.ID, "projectId": p.ID}, since)
			return err
		})
		if err != nil {
			j.log.Error("syncjob: end the rows of a provider whose data was deleted", "project", p.ID, "serviceId", es.ID, "err", err)
		} else if n > 0 {
			j.log.Info("syncjob: ended rows of a provider whose data was deleted", "project", p.ID, "serviceId", es.ID, "rows", n)
		}
		return 0
	}
	// ceph-s3: sync only the object-store (buckets) via an admin-keyed client.
	if es.IsObjectStore() {
		return j.syncCephService(ctx, p, es)
	}
	// kamaji: sync only the managed k8s clusters off the management cluster.
	if es.IsKamaji() {
		return j.syncKamajiService(ctx, p, es)
	}
	// dbaas: sync only the managed databases off the DB cluster.
	if es.IsDbaas() {
		return j.syncDbaasService(ctx, p, es)
	}
	// proxmox: sync the project pool's VMs, disks, templates, networks and security groups.
	if es.IsProxmox() {
		return j.syncProxmoxService(ctx, p, es)
	}
	if es.IsTrueNAS() {
		return j.syncTrueNASService(ctx, p, es)
	}
	if es.IsPowerDNS() {
		return j.syncPowerDNSService(ctx, p, es)
	}
	if es.IsHostedDNS() {
		return j.syncHostedDNSService(ctx, p, es)
	}
	if es.IsSandbox() {
		n, err := j.syncSandboxService(ctx, p, es)
		// A DISABLED provider's failing read is reported by the minutely read, once per run (RunSandboxState).
		if err != nil && !es.IsDisabled() {
			j.log.Error("syncjob: reconcile sandboxes", "project", p.ID, "serviceId", es.ID, "err", err)
		}
		return n
	}
	// No other provider kinds exist.
	return 0
}

// syncCephService reconciles the project's ceph-s3 buckets (the only synced type for a ceph provider): an
// admin-keyed client lists the buckets OWNED BY this project's RGW user (admin-ops `uid` filter) WITH
// stats, so the BUCKET cache carries the {objectCount, sizeInBytes, sizeInGb} the existing "bucket"
// pricing rules rate. That uid filter IS the leak-guard: it returns only this project's buckets, even
// though the RGW bucket namespace is global.
func (j *Job) syncCephService(ctx context.Context, p *project.Project, es *externalservice.ExternalService) int {
	region := es.CephRegion()
	// Honour the provider's Services-tab toggle. Its key is not always the signing region.
	if !es.ObjectStoreEnabled() {
		return 0
	}
	cc, err := j.cephClientFor(ctx, es, region, p)
	if err != nil {
		j.log.Error("syncjob: build ceph client", "project", p.ID, "serviceId", es.ID, "region", region, "err", err)
		return 0
	}
	st, err := providers.ReconcileWithLock(ctx, providers.NewBucketProvider(cc, region, p.ID), j.cloud, es.ID, j.now(), func(ctx context.Context) (bool, error) {
		return j.services.LockBillingProvider(ctx, es)
	})
	if err != nil {
		j.log.Error("syncjob: reconcile ceph buckets", "project", p.ID, "serviceId", es.ID, "region", region, "err", err)
	}
	return st.Created + st.Updated
}

// syncTrueNASService reconciles the project's file shares and their usage off the NAS.
func (j *Job) syncTrueNASService(ctx context.Context, p *project.Project, es *externalservice.ExternalService) int {
	region := es.CephRegion()
	if !es.ServiceEnabledInRegion("shares", region) {
		return 0
	}
	// A project bound to duplicate NAS parents has no single export owner.
	// Refuse before even caching duplicate SHARE rows (which would double bill).
	var nas []*externalservice.ExternalService
	for _, id := range p.ServiceIDs() {
		other, err := j.services.Get(ctx, id)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil {
			j.log.Error("syncjob: resolve share owner", "project", p.ID, "serviceId", id, "err", err)
			return 0
		}
		if other.IsTrueNAS() {
			nas = append(nas, other)
		}
	}
	if err := externalservice.ValidateTrueNASOwner(es, nas); err != nil {
		j.log.Error("syncjob: conflicting share owners; exports unchanged", "project", p.ID, "serviceId", es.ID, "err", err)
		return 0
	}
	ts, err := es.TrueNASService()
	if err != nil {
		j.log.Error("syncjob: build truenas client", "project", p.ID, "serviceId", es.ID, "err", err)
		return 0
	}
	defer ts.C.Close()
	st, err := providers.Reconcile(ctx, ts.ShareSyncProvider(region, p.ID), j.cloud, es.ID, j.now())
	if err != nil {
		j.log.Error("syncjob: reconcile shares", "project", p.ID, "serviceId", es.ID, "err", err)
	}
	if j.shareAccess != nil && !inventoryFailed(ctx, "", p.ID) {
		if err := j.shareAccess(ctx, p.ID); err != nil {
			j.log.Error("syncjob: reconcile share access", "project", p.ID, "serviceId", es.ID, "err", err)
		}
	}
	return st.Created + st.Updated
}

// syncPowerDNSService reconciles the project's DNS zones, by the account field on the server.
func (j *Job) syncPowerDNSService(ctx context.Context, p *project.Project, es *externalservice.ExternalService) int {
	if !syncsPowerDNS(es) {
		return 0
	}
	ds, err := es.PowerDNSService()
	if err != nil {
		j.log.Error("syncjob: build powerdns client", "project", p.ID, "serviceId", es.ID, "err", err)
		return 0
	}
	l, err := j.zonesOf(ctx, ds, es)
	if err != nil {
		return 0
	}
	st, err := providers.Reconcile(ctx, ds.ZoneSyncProvider(es.CephRegion(), p.ID, l.zones), j.cloud, es.ID, l.at)
	if err != nil {
		j.log.Error("syncjob: reconcile zones", "project", p.ID, "serviceId", es.ID, "err", err)
	}
	return st.Created + st.Updated
}

// syncHostedDNSService brings the state of the project's zones at Cloudflare up to date. It is no reconcile: no row comes or goes by
// what a token sees. Cloudflare is one for all projects: when it does not answer one of them, the rest of the run asks no more.
func (j *Job) syncHostedDNSService(ctx context.Context, p *project.Project, es *externalservice.ExternalService) int {
	lists, _ := ctx.Value(runZonesKey{}).(map[string]*zoneList)
	if j.hostedZones == nil || lists[externalservice.ProviderHostedDNS] != nil {
		return 0
	}
	n, err := j.hostedZones(ctx, p.ID, es.ID)
	if err != nil {
		j.log.Warn("syncjob: the state of zones at Cloudflare, what is stored stays", "project", p.ID, "serviceId", es.ID, "err", err)
		if errors.Is(err, project.ErrHostedDown) && lists != nil {
			lists[externalservice.ProviderHostedDNS] = &zoneList{err: err}
		}
	}
	return n
}

// syncProxmoxService reconciles the project's SERVER, VOLUME, IMAGE, NETWORK, SECURITY_GROUP and
// FLOATING_IP resources off the PVE cluster and the public-IP allocations. The project-pool filter is the leak-guard: only this project's pool members are
// listed, and Reconcile's delete-of-vanished scan is ProjectScoped.
func (j *Job) syncProxmoxService(ctx context.Context, p *project.Project, es *externalservice.ExternalService) int {
	region := es.PVERegion()
	if !syncsProxmox(es) {
		return 0
	}
	ps, err := j.pveFor(es)
	if err != nil {
		j.log.Error("syncjob: build pve client", "project", p.ID, "serviceId", es.ID, "region", region, "err", err)
		return 0
	}
	if !j.answers(ctx, ps, es) {
		return 0
	}
	count := 0
	now := j.now()
	// Before the lists: what a create that never finished left is destroyed on the word of its own mark, not of an
	// absence, so it needs no proved inventory, and the lists below no longer see it.
	j.removeStaleBuilds(ctx, ps, p, es)
	if err := ps.RemoveOldImportFiles(ctx, p.ID, es.PVEImportStorage(), j.importsOf(ctx, ps, es)); err != nil {
		j.log.Warn("syncjob: remove the files of image imports that were cut, retrying on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
	}
	j.restoreNetworkOwners(ctx, ps, p, es)
	// A restore that no request saw end holds the project's volume rows. Before the lists: the record is on the server's row.
	restored, err := j.cloud.ServersWithVolumeRestore(ctx, es.ID, p.ID)
	if err != nil {
		j.log.Error("syncjob: list the servers with an unsettled restore", "project", p.ID, "serviceId", es.ID, "err", err)
	}
	settler := *ps
	settler.RestoreEgress = project.RestoreServerEgress(j.cloud.DB(), ps)
	if j.restoredIP != nil {
		settler.RestoreAddress = func(ctx context.Context, vm *pve.ClusterResource) error { return j.restoredIP(ctx, ps, vm) }
	}
	for i := range restored {
		if err := settler.SettleVolumeRestore(ctx, j.cloud, &restored[i]); err != nil {
			j.log.Warn("syncjob: a restore is not settled (docs/vm-inventory-safety.md)", "project", p.ID, "serviceId", es.ID, "server", restored[i].ExternalID, "err", err)
		}
	}
	if j.stopped != nil {
		if err := j.stopped(ctx, ps, es, p.ID); err != nil {
			j.log.Warn("syncjob: start the servers that an interrupted action left off, retrying on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
		}
	}
	serverProvider := ps.ServerSyncProvider(region, p.ID, es.PVEGPUAliasOf)
	volumeProvider := ps.VolumeSyncProvider(region, p.ID, es.PVEVolumeProfileFunc())
	// What an API process that died left open holds the volume rows, and nothing else ends it while nobody acts on the
	// project. Neither step sends a change to Proxmox again; the first takes back one that a running server did not take.
	// What they cannot prove stays held.
	var holderOpen bool
	if err := ps.SettleHolderOperation(ctx, p.ID); err != nil {
		j.log.Warn("syncjob: a volume operation could not be settled (docs/holder-operation-fencing.md)", "project", p.ID, "serviceId", es.ID, "err", err)
		if op, err := ps.HolderOperationStatus(ctx, p.ID); err == nil && op != nil {
			holderOpen = true
			if now.Sub(op.CreatedAt) >= cloud.MoveKeepFor {
				j.log.Error("syncjob: volume operation is still open after three hours", "alert", "pve_holder_operation_stale",
					"project", p.ID, "serviceId", es.ID, "operationId", op.ID, "createdAt", op.CreatedAt)
			}
		}
	} else if err := ps.SettleDeadMoves(ctx, j.cloud, volumeProvider, now); err != nil {
		j.log.Warn("syncjob: a volume's move mark is not ended, the project's volumes stay held (docs/vm-inventory-safety.md)", "project", p.ID, "serviceId", es.ID, "err", err)
	}
	groupProvider := ps.SecurityGroupSyncProvider(region, p.ID)
	provs := []providers.Provider{
		serverProvider,
		volumeProvider,
		ps.ImageSyncProvider(region, p.ID),
		&networkRows{NetworkSyncProvider: ps.NetworkSyncProvider(region, p.ID), sdnLock: j.sdnLock},
		groupProvider,
		j.floatingIPProvider(region, p.ID, es.ID),
	}
	if j.csiVolumes != nil {
		provs = append(provs, j.csiVolumes(region, p.ID, es))
	}
	// A VM proof failure holds this project's other VM-dependent rows and cleanup on this service only: each service
	// proves its own inventory. During an open holder operation, the network provider can prove its own SDN inventory
	// independently of the copy. markInventoryFailure still records it for what depends on the whole run.
	untrustedHere, networkVerified := false, false
	for _, prov := range provs {
		if untrustedHere && !(holderOpen && prov.Type() == cloud.TypeNetwork) {
			continue
		}
		if prov.Type() == cloud.TypeFloatingIP { // made of the addresses in the table; the servers and networks are read
			j.claimAddresses(ctx, ps, p, es, serverProvider)
		}
		st, err := providers.Reconcile(ctx, prov, j.cloud, es.ID, now)
		if err != nil {
			var untrusted *cloud.InventoryUntrustedError
			if errors.As(err, &untrusted) {
				untrustedHere = true
				markInventoryFailure(ctx, es.ID, p.ID)
				j.log.Warn("syncjob: provider inventory unverified; cached inventory preserved, the error names the cause (docs/vm-inventory-safety.md)", "project", p.ID, "serviceId", es.ID, "region", region, "type", prov.Type(), "err", err)
			} else if errors.Is(err, errNetworkChanging) {
				j.log.Info("syncjob: networks left for the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
			} else {
				j.log.Error("syncjob: reconcile pve", "project", p.ID, "serviceId", es.ID, "region", region, "type", prov.Type(), "err", err)
			}
		} else if prov.Type() == cloud.TypeNetwork {
			networkVerified = true
		}
		count += st.Created + st.Updated
	}
	for _, vm := range serverProvider.Skipped() {
		if vm.Reason == pve.SkipUnmanaged {
			j.log.Warn("syncjob: a VM in the project pool has no proxcloud tag and no row: not a server, not billed; tag it to adopt it or move it out of the pool",
				"project", p.ID, "serviceId", es.ID, "vmid", vm.VMID, "name", vm.Name, "node", vm.Node)
		} else {
			j.log.Info("syncjob: a server is still being built, no row yet", "project", p.ID, "serviceId", es.ID, "vmid", vm.VMID, "name", vm.Name, "node", vm.Node)
		}
	}
	if untrustedHere {
		if holderOpen && networkVerified {
			j.reconcileIsolation(ctx, ps, p, es)
		}
		return count // VM-dependent cleanup still needs proved VM inventory
	}
	if err := serverProvider.ReconcileVerifiedProtection(ctx); err != nil {
		j.log.Warn("syncjob: verified protection reconcile", "project", p.ID, "serviceId", es.ID, "err", err)
		var untrusted *cloud.InventoryUntrustedError
		if errors.As(err, &untrusted) {
			markInventoryFailure(ctx, es.ID, p.ID)
			return count
		}
	}
	j.reconcileIsolation(ctx, ps, p, es)
	// Rules that allow the members of a group: each such group's set holds its members again (pve/memberset.go).
	if err := ps.ReconcileMemberSets(ctx, p.ID, groupProvider.NamesMembers()); err != nil {
		j.log.Warn("syncjob: security group members, no set was changed from an incomplete read; retrying on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
	}
	// Servers asked to filter their outbound traffic: each one that does not read so is written back (rule A9).
	if err := project.ReconcileServerEgress(ctx, j.cloud.DB(), j.audit, ps, es.ID, p.ID, now); err != nil {
		j.log.Warn("syncjob: outbound filters of servers, retrying on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
	}
	// Servers whose private card lost the filter with their own address: it drops what they send, or lets any address through.
	if err := project.ReconcileServerPins(ctx, j.cloud.DB(), ps, serverProvider, es.ID, p.ID); err != nil {
		j.log.Warn("syncjob: address filters of servers, retrying on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
	}
	if err := ps.ShowGraphicalDisplay(ctx, p.ID); err != nil {
		j.log.Warn("syncjob: graphical display, retrying on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
	}
	if _, err := ps.RemoveBlankVMs(ctx, p.ID); err != nil {
		j.log.Warn("syncjob: remove blank VMs, retrying on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
	}
	// A scoped sync gets here for a suspended project, or one without this provider, too: their servers are left alone.
	if p.IsEnabled() && p.HasService(es.ID) {
		if err := project.ReconcileServerSpeedRecords(ctx, j.cloud.DB(), serverProvider, es.ID, p.ID); err != nil {
			j.log.Warn("syncjob: stale server network speeds, retrying on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
		}
		if err := project.ReconcileNetworkSpeeds(ctx, j.cloud.DB(), ps, serverProvider, es.ID, p.ID); err != nil {
			j.log.Warn("syncjob: network speed of servers, retrying on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
		}
	}
	return count
}

// sweptReleaseTimeout bounds cleanup after a build's destroy, which runs past the end of the sync's context.
const sweptReleaseTimeout = 30 * time.Second

// removeStaleBuilds destroys the VMs a create left unfinished in the project's pool (pve.RemoveStaleBuilds) and frees
// the address each held right after its destroy: such a VM never had a row, so nothing else frees its allocation (the
// orphan pass flags it every minute and skips the project's floating IPs). The release does not end with the sync's
// context (the project bound, the run limit, a shutdown), since the VM is already gone. The policy record is also
// removed if it matches the build's UUID. Both cleanups are scoped to this project and to state from before the
// destroy: the vmid may be a new create's by then. Its seed has no row either and goes with the seed sweep.
func (j *Job) removeStaleBuilds(ctx context.Context, ps *pve.Service, p *project.Project, es *externalservice.ExternalService) {
	err := ps.RemoveStaleBuilds(ctx, p.ID, func(vmid int, vmUUID string, destroyBegan time.Time) {
		id := strconv.Itoa(vmid)
		if j.ipInventory != nil {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweptReleaseTimeout)
			err := j.ipInventory.ReleaseServerBefore(rctx, es.ID, p.ID, id, destroyBegan)
			cancel()
			if err != nil {
				j.log.Error("syncjob: free the addresses of a removed unfinished server", "project", p.ID, "serviceId", es.ID, "vmid", vmid, "err", err)
			}
		}
		if j.cloud != nil && j.cloud.DB() != nil && vmUUID != "" {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweptReleaseTimeout)
			err := project.ForgetSweptBuildEgress(rctx, j.cloud.DB(), es.ID, p.ID, id, vmUUID, destroyBegan)
			cancel()
			if err != nil {
				j.log.Error("syncjob: drop the outbound policy record of a removed unfinished server", "project", p.ID, "serviceId", es.ID, "vmid", vmid, "err", err)
			}
		}
		if j.audit != nil {
			now := j.now()
			ev := audit.SystemEvent()
			ev.Action = "CLOUD_RESOURCE_BUILD_REMOVED"
			ev.ProjectID = p.ID
			ev.ResourceType = cloud.TypeServer
			ev.ResourceID = id
			ev.Outcome = audit.OutcomeSuccess
			ev.ResourceMetadata = map[string]any{"serviceId": es.ID, "reason": "the create never finished"}
			ev.Timestamp = &now
			j.audit.LogAsync(ev)
		}
	})
	if j.ipInventory != nil && j.cloud != nil {
		err = errors.Join(err, j.ipInventory.ReleaseLostBuildIPs(ctx, ps, j.cloud, es.ID, p.ID))
	}
	if err != nil {
		j.log.Warn("syncjob: remove unfinished servers, retrying on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
	}
}

// restoreNetworkOwners gives the project's networks their marker back where Proxmox dropped it
// (pve.LostNetworkOwners). Before the lists: they refuse a network without an owner. A busy lock waits for the next sync.
func (j *Job) restoreNetworkOwners(ctx context.Context, ps *pve.Service, p *project.Project, es *externalservice.ExternalService) {
	err := func() error {
		rows, err := j.cloud.FindByServiceProjectAndType(ctx, es.ID, p.ID, cloud.TypeNetwork)
		if err != nil {
			return err
		}
		if lost, err := ps.LostNetworkOwners(ctx, p.ID, rows); err != nil || len(lost) == 0 {
			return err
		}
		ctx, unlock, ok, err := j.awaitSDN(ctx)
		if err != nil {
			return err
		}
		if !ok {
			j.log.Info("syncjob: the owner of a network is written back on the next sync: another network change is being applied", "project", p.ID, "serviceId", es.ID)
			return nil
		}
		defer unlock()
		if rows, err = j.cloud.FindByServiceProjectAndType(ctx, es.ID, p.ID, cloud.TypeNetwork); err != nil {
			return err
		}
		return ps.RestoreNetworkOwners(ctx, p.ID, rows)
	}()
	if err != nil {
		j.log.Warn("syncjob: write the owner of a network back, retried on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
	}
}

// reconcileProviderIsolation writes the isolation DROPs of a provider that carries a managed-services installation,
// project or not: a provider with no project had none until its first tenant network, so the managed-services preflight
// could not pass on a cluster where another portal already has tenant networks. Only that preflight needs the write, so
// every other provider is left as before: no lock, no PVE request, no log line. Same lock as the per-project reconcile;
// a busy lock waits for the next cycle. From the lookup on, every way out without a write leaves a log line: the
// preflight sends the operator to this sync. A disabled provider never gets here (detectProxmoxCapabilities skips
// it), and the preflight's isolation row says so (platformlife.Preflight.ProviderDisabled).
func (j *Job) reconcileProviderIsolation(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) {
	netCfg := es.PVENetworkConfig()
	if j.installedOn == nil || j.sdnLock == nil || netCfg.CIDRPool == "" {
		return
	}
	if has, err := j.installedOn(ctx, es.ID); err != nil {
		j.log.Warn("syncjob: provider isolation: read the managed-services installation, retried on the next sync", "serviceId", es.ID, "err", err)
		return
	} else if !has {
		return
	}
	ctx, unlock, ok, err := j.awaitSDN(ctx)
	if err != nil {
		j.log.Warn("syncjob: provider isolation: sdn lock, retried on the next sync", "serviceId", es.ID, "err", err)
		return
	}
	if !ok {
		j.log.Info("syncjob: provider isolation: the sdn lock is busy, skipped until the next sync", "serviceId", es.ID)
		return
	}
	defer unlock()
	if err := ps.ReconcileProviderIsolation(ctx, netCfg.CIDRPool, netCfg.BlockedCIDRs, netCfg.SandboxCIDRs, es.PVESandboxEndpoints()...); err != nil {
		j.log.Log(ctx, providerIsolationLevel(err), "syncjob: reconcile provider isolation", "serviceId", es.ID, "err", err)
	}
}

// providerIsolationLevel: a refusal (pve.ErrIsolationRefused) comes back on every cycle until someone changes the
// config or the cluster, and the per-project path keeps working meanwhile, so it is a warning; a failed call is an error.
func providerIsolationLevel(err error) slog.Level {
	if errors.Is(err, pve.ErrIsolationRefused) {
		return slog.LevelWarn
	}
	return slog.LevelError
}

// reconcileIsolation brings the project's firewall rules to the current rule set: a project made
// before a rule change gets it here instead of at its next network change, and a rule deleted by
// hand comes back. A lock that stays busy skips this project until the next cycle.
// ponytail: one short lock per project per cycle, for which a network create waits a moment. Take it only on
// detected drift if that ever shows up on a big cluster.
func (j *Job) reconcileIsolation(ctx context.Context, ps *pve.Service, p *project.Project, es *externalservice.ExternalService) {
	netCfg := es.PVENetworkConfig()
	if j.sdnLock == nil || netCfg.CIDRPool == "" {
		return
	}
	ctx, unlock, ok, err := j.awaitSDN(ctx)
	if err != nil {
		j.log.Warn("syncjob: isolation: sdn lock, retried on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
		return
	}
	if !ok {
		j.log.Info("syncjob: the isolation rules wait for the next sync: another network change is being applied", "project", p.ID, "serviceId", es.ID)
		return
	}
	defer unlock()
	rows, err := j.cloud.FindByServiceProjectAndType(ctx, es.ID, p.ID, cloud.TypeNetwork)
	if err != nil {
		j.log.Error("syncjob: read verified isolation inventory", "project", p.ID, "serviceId", es.ID, "err", err)
		return
	}
	var cidrs []string
	for i := range rows {
		cidrs = append(cidrs, pve.NetworkCIDRs(&rows[i])...)
	}
	if err := ps.ReconcileIsolationInventory(ctx, p.ID, netCfg.CIDRPool, netCfg.BlockedCIDRs, netCfg.SandboxCIDRs, cidrs, es.PVESandboxEndpoints()...); err != nil {
		j.log.Error("syncjob: reconcile isolation", "project", p.ID, "serviceId", es.ID, "err", err)
	}
}

// An empty list removes maintenance entries. nil leaves them alone until the next sync: a failed read, or a provider
// whose clusters are on several Proxmox providers and computeID does not say which.
func (j *Job) platformCIDRs(ctx context.Context, es *externalservice.ExternalService, computeID string) []string {
	cidrs, known, err := j.services.ClusterPlatformCIDRs(ctx, es, computeID)
	if err != nil {
		j.log.Warn("syncjob: could not read platform addresses", "serviceId", es.ID, "err", err)
	}
	if err != nil || !known {
		return nil
	}
	return append([]string{}, cidrs...)
}

// Reconcile access of clusters and databases before reading inventory so enabled projects also see the new lists on this
// pass. It asks the providers, not the projects: a DISABLED project's services keep running, and follow too.
// The audited import, provider lookup and parallel updates share one project's time limit.
func (j *Job) syncPlatformAccess(ctx context.Context) {
	if j.projectTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, j.projectTimeout)
		defer cancel()
	}
	if j.audit != nil {
		if err := j.services.FillPlatformAccess(ctx, j.audit.Log); err != nil {
			j.log.Warn("syncjob: could not fill platform addresses", "err", err)
		}
	}
	services, err := j.services.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		j.log.Error("syncjob: list services for platform access", "err", err)
		return
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for i := range services {
		es := &services[i]
		if _, gone := es.DataGoneSince(); gone || !es.IsKamaji() && !es.IsDbaas() {
			continue
		}
		wg.Go(func() {
			if err := j.syncPlatformAccessOf(ctx, es); err != nil {
				j.log.Warn("syncjob: reconcile platform access; the rest waits for the next run", "serviceId", es.ID, "err", err)
			}
		})
	}
}

func (j *Job) syncPlatformAccessOf(ctx context.Context, es *externalservice.ExternalService) error {
	cidrs := j.platformCIDRs(ctx, es, "")
	if !es.IsKamaji() {
		s, err := j.dbaasFor(es)
		if err != nil {
			return err
		}
		if err := s.SyncEgressFence(ctx); err != nil {
			j.log.Warn("syncjob: the egress fence of some projects' databases is missing or old; the next run tries again", "serviceId", es.ID, "err", err)
		}
		if cidrs == nil {
			return nil
		}
		return s.SyncPlatformAccess(ctx, cidrs)
	}
	s, err := j.kamajiFor(es)
	if err != nil {
		return err
	}
	if err := s.SyncControlPlaneFence(ctx); err != nil {
		j.log.Warn("syncjob: the control planes of some projects are not kept off the site's private network; the next run tries again", "serviceId", es.ID, "err", err)
	}
	if cidrs != nil {
		return s.SyncPlatformAccess(ctx, cidrs)
	}
	return s.SyncPlatformAccessByCompute(ctx, func(ctx context.Context, computeID string) ([]string, error) {
		return j.platformCIDRs(ctx, es, computeID), nil
	})
}

// LetClusterAPIIn lets Cluster API into the clusters with Allowed API CIDRs (kamaji.SyncControllerAccess). Not in the
// services sync: a new cluster has no worker until then, and a site with the scheduler off has no sync. Providers are asked
// side by side, a disabled one too: its clusters go on running.
func (j *Job) LetClusterAPIIn(ctx context.Context) {
	services, err := j.services.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		j.log.Error("syncjob: list services for the access of Cluster API", "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var wg sync.WaitGroup
	defer wg.Wait()
	for i := range services {
		es := &services[i]
		if _, gone := es.DataGoneSince(); gone || !es.IsKamaji() {
			continue
		}
		wg.Go(func() {
			s, err := j.kamajiFor(es)
			if err == nil {
				err = s.SyncControllerAccess(ctx)
			}
			if err != nil {
				j.log.Warn("syncjob: Cluster API may not reach some clusters with Allowed API CIDRs; the next run tries again", "serviceId", es.ID, "err", err)
			}
		})
	}
}

func (j *Job) cleanupDisabledKamaji(ctx context.Context, p *project.Project, es *externalservice.ExternalService) int {
	if es == nil || es.Type != externalservice.TypeCloud || !es.IsKamaji() {
		return 0
	}
	if _, gone := es.DataGoneSince(); gone {
		return j.syncService(ctx, p, es) // a confirmed data removal takes precedence over provider disablement
	}
	if es.IsDisabled() {
		return 0
	}
	return j.syncDisabledKamajiService(ctx, p, es)
}

// existingKamajiRows returns the cached Kubernetes cluster rows of one project and provider.
func (j *Job) existingKamajiRows(ctx context.Context, serviceID, projectID string) ([]cloud.CloudResource, error) {
	if j.kamajiRows != nil {
		return j.kamajiRows(ctx, serviceID, projectID)
	}
	return j.cloud.FindByServiceProjectAndType(ctx, serviceID, projectID, cloud.TypeKubernetesCluster)
}

// syncDisabledKamajiService reconciles only the Kubernetes clusters of a disabled project that already have a cached
// row: it archives the row of a cluster gone from the management cluster and allows the later pass to delete an
// obsolete MachineDeployment, but inserts no row and makes no autoscale or announcer write while the project is
// suspended.
func (j *Job) syncDisabledKamajiService(ctx context.Context, p *project.Project, es *externalservice.ExternalService) int {
	region := es.KamajiRegion()
	rows, err := j.existingKamajiRows(ctx, es.ID, p.ID)
	if err != nil {
		j.log.Error("syncjob: read cached kamaji clusters", "project", p.ID, "serviceId", es.ID, "region", region, "err", err)
		return 0
	}
	if len(rows) == 0 {
		return 0
	}
	existing := make(map[string]bool, len(rows))
	for i := range rows {
		existing[rows[i].ExternalID] = true
	}
	ks, err := j.kamajiFor(es)
	if err != nil {
		j.log.Error("syncjob: build kamaji client", "project", p.ID, "serviceId", es.ID, "region", region, "err", err)
		return 0
	}
	provider := ks.CleanupProvider(region, p.ID, existing)
	now := j.now()
	list, err := provider.List(ctx)
	if err != nil {
		j.log.Error("syncjob: list clusters of a disabled project", "project", p.ID, "serviceId", es.ID, "err", err)
		return 0
	}
	n, err := applyKamajiCleanup(ctx, j.cloud, rows, list, now, provider.VanishGrace())
	if err != nil {
		j.log.Error("syncjob: reconcile kamaji clusters of a disabled project", "project", p.ID, "serviceId", es.ID, "region", region, "err", err)
	}
	return n
}

// syncKamajiService reconciles the project's KUBERNETES_CLUSTER resources off the kamaji
// management cluster (Applications labelled with the project id, enriched from the TCP +
// MachineDeployments). The project-label filter is the leak-guard: only this project's
// clusters are listed, and Reconcile's delete-of-vanished scan is ProjectScoped.
func (j *Job) syncKamajiService(ctx context.Context, p *project.Project, es *externalservice.ExternalService) int {
	region := es.KamajiRegion()
	// The kubernetes service toggle hides the product and stops new creates; clusters that exist keep running, so the
	// sync still reconciles them (a cluster deleted on the management cluster must archive its row, and an obsolete
	// MachineDeployment must go without waiting for a read). Do not newly activate an off provider.
	if es.IsDisabled() && !es.ServiceEnabledInRegion("kubernetes", region) {
		return 0
	}
	ks, err := j.kamajiFor(es)
	if err != nil {
		j.log.Error("syncjob: build kamaji client", "project", p.ID, "serviceId", es.ID, "region", region, "err", err)
		return 0
	}
	st, err := providers.Reconcile(ctx, ks.SyncProvider(region, p.ID), j.cloud, es.ID, j.now())
	if err != nil {
		j.log.Error("syncjob: reconcile kamaji clusters", "project", p.ID, "serviceId", es.ID, "region", region, "err", err)
	} else {
		j.claimClusterAddresses(ctx, p, es, ks)
	}
	return st.Created + st.Updated
}

// sweepKamajiOrphans runs each kamaji provider's service-level orphan sweep once per sync cycle:
// deleted clusters whose ArgoCD cascade has finished get their cloud credentials secret reaped
// and (when the project namespace empties out) the namespace GC'd. Service-level
// on purpose — it must also reap leftovers of projects whose proxcloud doc is already gone
// (scheduled deletion, teardown), which no per-project walk can visit.
func (j *Job) sweepKamajiOrphans(ctx context.Context) {
	services, err := j.services.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		j.log.Error("syncjob: list services for kamaji sweep", "err", err)
		return
	}
	for i := range services {
		es := &services[i]
		if es.IsDisabled() || !es.IsKamaji() {
			continue
		}
		ks, err := j.kamajiFor(es)
		if err != nil {
			j.log.Error("syncjob: build kamaji service for sweep", "serviceId", es.ID, "err", err)
			continue
		}
		pending, err := ks.FinalizeAllOrphans(ctx)
		if err != nil {
			j.log.Warn("syncjob: kamaji orphan sweep", "serviceId", es.ID, "pending", pending, "err", err)
		}
		pins, err := ks.ListClusterPins(ctx)
		if err != nil {
			j.log.Warn("syncjob: list the clusters of deleted projects", "serviceId", es.ID, "err", err)
		}
		for _, pin := range pins {
			j.tellLeftRunning(ctx, es, pin.ProjectID, pin.ID, "docs/managed-k8s.md")
		}
	}
}

// tellLeftRunning names a cluster or database that runs on for a project that is gone: a deletion could once end beside
// one that had no row. Nothing is deleted here, since a portal restored from an older backup does not know every project.
func (j *Job) tellLeftRunning(ctx context.Context, es *externalservice.ExternalService, projectID, id, doc string) {
	p, err := j.projects.FindByID(ctx, projectID)
	if err != nil {
		j.log.Warn("syncjob: read the project of a running Application", "serviceId", es.ID, "application", id, "project", projectID, "err", err)
	} else if p == nil || p.Status == project.StatusDeleted {
		j.log.Warn("syncjob: a cluster or database still runs for a project that is deleted or unknown, and nobody is billed for it. Look at it and delete it by hand",
			"serviceId", es.ID, "application", id, "project", projectID, "doc", doc)
	}
}

// syncDbaasService reconciles the project's DATABASE_CLUSTER resources off the DB cluster
// (Applications labelled with the project id, enriched with the LB Service's ingress IP). The
// project-label filter is the leak-guard, same as kamaji.
func (j *Job) syncDbaasService(ctx context.Context, p *project.Project, es *externalservice.ExternalService) int {
	region := es.DbaasRegion()
	if !es.ServiceEnabledInRegion("database", region) {
		return 0
	}
	ds, err := j.dbaasFor(es)
	if err != nil {
		j.log.Error("syncjob: build dbaas client", "project", p.ID, "serviceId", es.ID, "region", region, "err", err)
		return 0
	}
	st, err := providers.Reconcile(ctx, ds.SyncProvider(region, p.ID), j.cloud, es.ID, j.now())
	if err != nil {
		j.log.Error("syncjob: reconcile dbaas databases", "project", p.ID, "serviceId", es.ID, "region", region, "err", err)
	}
	// Autoscale tick rides the same cadence: VPA recommendation (brain) → bounded values patch
	// (hand) — declared size moves, so billing follows automatically. Disk leg only when the
	// provider carries a Prometheus metrics config (kubelet volume-stats fill ratios).
	var diskUsage dbaas.DiskUsageFunc
	if es.MetricsSource() == externalservice.MetricsSourcePrometheus {
		if prom, perr := metrics.NewPrometheus(es.PrometheusMetricsConfig()); perr == nil {
			diskUsage = func(ctx context.Context, ns string) (map[string]float64, error) {
				q := fmt.Sprintf(`max by (persistentvolumeclaim) (kubelet_volume_stats_used_bytes{namespace=%q} / kubelet_volume_stats_capacity_bytes{namespace=%q})`, ns, ns)
				return prom.InstantValues(ctx, q, "persistentvolumeclaim")
			}
		} else {
			j.log.Warn("syncjob: dbaas prometheus client", "serviceId", es.ID, "err", perr)
		}
	}
	if bumped, aerr := ds.AutoscaleTick(ctx, p.ID, diskUsage); aerr != nil {
		j.log.Warn("syncjob: dbaas autoscale tick", "project", p.ID, "serviceId", es.ID, "bumped", bumped, "err", aerr)
	}
	if err := ds.ReplaceStuckInstances(ctx, p.ID); err != nil {
		j.log.Warn("syncjob: database instances that cannot start", "project", p.ID, "serviceId", es.ID, "err", err)
	}
	return st.Created + st.Updated
}

// SweepDatabases runs each dbaas provider's service-level orphan sweep: deleted databases whose ArgoCD cascade has finished
// (LB Service gone) get their marker + auth secrets reaped and (when the project namespace empties out) the namespace
// GC'd. A maintenance job, as ExpireBackups is, so that a site which charges nothing cleans up too.
func (j *Job) SweepDatabases(ctx context.Context) {
	j.eachDbaas(ctx, func(es *externalservice.ExternalService, ds *dbaas.Service) {
		if pending, err := ds.FinalizeAllOrphans(ctx); err != nil {
			j.log.Warn("syncjob: dbaas orphan sweep", "serviceId", es.ID, "pending", pending, "err", err)
		}
		pins, err := ds.ListDatabasePins(ctx)
		if err != nil {
			j.log.Warn("syncjob: list the databases of deleted projects", "serviceId", es.ID, "err", err)
		}
		for _, pin := range pins {
			j.tellLeftRunning(ctx, es, pin.ProjectID, pin.ID, "docs/managed-dbaas.md")
		}
	})
}

// FinishUserRemovals goes on with the users that were removed from PostgreSQL databases (dbaas.FinishUserRemovals).
func (j *Job) FinishUserRemovals(ctx context.Context) {
	j.eachDbaas(ctx, func(es *externalservice.ExternalService, ds *dbaas.Service) {
		if err := ds.FinishUserRemovals(ctx); err != nil {
			j.log.Warn("syncjob: removed database users", "serviceId", es.ID, "err", err)
		}
	})
}

// ExpireBackups gives the backup buckets on the platform's own store their expiry rules (dbaas.ExpireOldBackups), and the
// databases on an operator's store the key of their project (dbaas.LimitBackupKeys).
func (j *Job) ExpireBackups(ctx context.Context) {
	j.eachDbaas(ctx, func(es *externalservice.ExternalService, ds *dbaas.Service) {
		if err := ds.ExpireOldBackups(ctx); err != nil {
			j.log.Warn("syncjob: expiry of deleted database backups", "serviceId", es.ID, "err", err)
		}
		if err := ds.LimitBackupKeys(ctx); err != nil {
			j.log.Warn("syncjob: backup keys of the projects", "serviceId", es.ID, "err", err)
		}
	})
}

func (j *Job) eachDbaas(ctx context.Context, do func(*externalservice.ExternalService, *dbaas.Service)) {
	services, err := j.services.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		j.log.Error("syncjob: list services for the upkeep of databases", "err", err)
		return
	}
	for i := range services {
		es := &services[i]
		if es.IsDisabled() || !es.IsDbaas() {
			continue
		}
		ds, err := j.dbaasFor(es)
		if err != nil {
			j.log.Error("syncjob: build dbaas service for the upkeep of databases", "serviceId", es.ID, "err", err)
			continue
		}
		do(es, ds)
	}
}
