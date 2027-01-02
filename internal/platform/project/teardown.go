package project

// teardown.go implements the project-deletion cloud cascade (the admin DELETE /project/{id}/now
// leg). It is scoped STRICTLY to the project's own cached resources + its own provider-side
// anchors (PVE pool, RGW user, namespaces) — it can never touch another project.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"sort"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/truenas"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// deletionOrder ranks a cloud-resource type for teardown: LOWER = delete FIRST. Dependents (that
// hold references onto others) go before their dependencies, so a best-effort sweep in this order
// minimizes "resource still in use" failures. Unknown/leaf types sort last.
func deletionOrder(t string) int {
	switch t {
	case cloud.TypeKubernetesCluster, cloud.TypeDatabaseCluster, cloud.TypeStack, cloud.TypeLoadBalancer, cloud.TypeApp:
		return 0 // composites that own many children
	case cloud.TypeTrilioRestore, cloud.TypeTrilioSnapshot, cloud.TypeTrilioWorkload, cloud.TypeTrilioBackupTarget:
		return 1
	case cloud.TypeIPSecSiteConnection:
		return 2
	case cloud.TypeVPNService, cloud.TypeVPNEndpointGroup, cloud.TypeIKEPolicy, cloud.TypeIPSecPolicy:
		return 3
	case cloud.TypeServer, cloud.TypeBaremetalServer:
		return 4 // deleting an instance releases its FIP/port/volume attachments
	case cloud.TypeFloatingIP:
		return 5
	case cloud.TypePort:
		return 6
	case cloud.TypeVolumeSnapshot, cloud.TypeShareSnapshot, cloud.TypeShareSnapshotGroup:
		return 7
	case cloud.TypeVolume, cloud.TypeVolumeBackup:
		return 8
	case cloud.TypeShare, cloud.TypeShareGroup:
		return 9
	case cloud.TypeShareNetwork, cloud.TypeShareSecurityService:
		return 10
	case cloud.TypeSubnet:
		return 11
	case cloud.TypeNetwork:
		return 12
	case cloud.TypeRouter:
		return 13 // after its subnets/ports are gone
	default:
		return 100 // security-group / keypair / image / bucket / dns-zone / secret / server-group / …
	}
}

// SortCloudResourcesForDeletion orders dependents before their dependencies.
// It is exported so every project-deletion path, including the scheduled job
// wired in cmd/api, applies the same server-before-boot-volume policy.
func SortCloudResourcesForDeletion(resources []cloud.CloudResource) {
	sort.SliceStable(resources, func(i, j int) bool {
		return deletionOrder(resources[i].Type) < deletionOrder(resources[j].Type)
	})
}

// teardownSweeps is how many dependency-ordered passes the cascade makes: a resource that fails
// because a blocker still exists (e.g. a network with a lingering port) can succeed on a later pass
// once the blocker is deleted.
const teardownSweeps = 3

type incompleteTeardown struct {
	left  int
	retry bool
}

func (e *incompleteTeardown) Error() string {
	return fmt.Sprintf("teardown left %d resource(s) undeleted", e.left)
}

// clusterInOtherHands tells a cluster that another change holds, or whose release ended while this pass waited for it,
// from one that could not be deleted.
func (h *Handler) clusterInOtherHands(ctx context.Context, res *cloud.CloudResource, err error) bool {
	if !errors.Is(err, cloud.ErrClusterLifecycle) {
		return errors.Is(err, kamaji.ErrAppBusy)
	}
	row, ferr := h.cloud.FindByID(ctx, res.ID)
	return ferr == nil && row == nil
}

// TeardownProject cascade-deletes the project's resources and provider anchors. An incomplete pass keeps
// the project and its remaining rows; retryable work stays DELETE_IN_PROGRESS.
func (h *Handler) TeardownProject(ctx context.Context, projectID string) error {
	// A provisioning that began before the deletion may still make things. None begins after it: each reads the status under
	// this lock, so it is enough that the lock was free once.
	release, free, err := h.svc.repo.col.DB().TryAdvisoryLock(ctx, attachLockKey(projectID))
	if err != nil {
		return err
	}
	if !free {
		return fmt.Errorf("teardown is waiting for a provisioning of the project to end; %w", errTeardownWaits)
	}
	release()
	p, err := h.svc.GetProjectByID(ctx, projectID)
	if err != nil {
		return err
	}
	if h.svc.repo.metalBlockingLease != nil && p.Status != StatusDeleteInProgress {
		return fmt.Errorf("project teardown needs a committed delete-in-progress status")
	}
	if err := h.svc.repo.checkNoMetalLease(ctx, projectID); err != nil {
		return err
	}
	// First: what follows can take months, and the customer's keys would write to the buckets all that time.
	h.closeS3Keys(ctx, p)
	if err := h.noteOldPushes(ctx, p); err != nil {
		return err
	}
	// Each namespace has its own confirmed deletion. Nothing below can delete a Vault.
	if err := h.removeProjectVaults(ctx, p); err != nil {
		return err
	}
	if err := h.settleTemplateWorkersBeforeTeardown(ctx, p); err != nil {
		return err
	}
	// Runner VMs are not in this project's PVE pool. Its destruction cannot
	// prove them gone or release their maximum-capacity reservation.
	if err := h.settleRunnerPools(ctx, projectID); err != nil {
		return err
	}
	if err := h.settleApps(ctx, projectID); err != nil {
		return err
	}
	// Functions first, as a whole (their namespace on every sandbox location, their records, their rows): they run
	// customer code and bill by the minute. Where that fails their rows stay and the deletion job retries.
	// Start retirement even if the namespace delete fails. Serialize the sweep
	// with admission, but never hold its lock across a cluster call.
	if h.fns != nil {
		if err := h.retireProjectFunctionDomains(ctx, projectID); err != nil {
			return err
		}
	}
	functionsLeft, functionsWait := false, errTeardownWaits
	if err := h.DeleteProjectFunctions(ctx, projectID); err != nil {
		slog.Error("teardown: delete functions", "project", p.ID, "err", err)
		functionsLeft, functionsWait = true, errors.New("its functions or their namespace could not be removed, the deletion job retries")
	}
	var domainsLeft bool
	if h.fns != nil {
		// Retirement still needs the DNS zones, certificate places and credentials, not the project's compute.
		domainsLeft, err = h.functionDomains().Exists(ctx, pgdoc.M{"projectId": projectID})
		if err != nil {
			return err
		}
		open, err := h.buildStore().Exists(ctx, pgdoc.M{"projectId": projectID, "openAttempt": pgdoc.M{"$exists": true}})
		if err != nil {
			return err
		}
		if open {
			return fmt.Errorf("teardown is waiting for function builds to stop; %w", functionsWait)
		}
	}
	// The legs do not see a provider whose data a Remove or a switch-off deleted: it would never answer them.
	stored := p
	if p, err = h.teardownGone(ctx, p); err != nil {
		return err
	}
	// The legs delete databases and clusters by their rows, and a create that was cut after it applied its Application has
	// none. Nobody else adds it: the sync walks enabled projects only. What this cannot read, RemoveProjectNamespace finds.
	for _, svcID := range p.ServiceIDs() {
		es, err := h.esSvc.Get(ctx, svcID)
		if err != nil || es == nil {
			continue // said below
		}
		if err := h.addMissingRows(ctx, p.ID, es); err != nil {
			slog.Warn("teardown: look for databases and clusters without a row", "project", p.ID, "serviceId", svcID, "err", err)
		}
	}
	resources, err := h.cloud.FindAllByProjectID(ctx, projectID)
	if err != nil {
		return err
	}
	// Even a detached or partially provisioned namespace must not be silently
	// archived by the generic sweep, which has no way to delete it.
	if slices.ContainsFunc(resources, func(row cloud.CloudResource) bool { return row.Type == cloud.TypeVault }) {
		return errVaultAttached
	}
	// Rows of functions that could not be removed are none of the legs' below: no leg can delete a function, the
	// sweep would wait on them between its passes, and one archived there would hide instances that still run.
	// Nor are the container registry's: they are archived with its images (teardownRegistry). Nor zones
	// at Cloudflare, which are only disconnected.
	var registryRows []cloud.CloudResource
	resources = slices.DeleteFunc(resources, func(res cloud.CloudResource) bool {
		if res.Type == cloud.TypeRegistry {
			registryRows = append(registryRows, res)
		}
		return res.Type == cloud.TypeFunction || res.Type == cloud.TypeRegistry || isHostedZone(&res) || domainsLeft && res.Type == cloud.TypeDNSZone
	})
	SortCloudResourcesForDeletion(resources)

	if err := h.deleteCoding(ctx, projectID); err != nil {
		return fmt.Errorf("teardown coding tasks and links: %w", err)
	}
	// Sandboxes first: they run customer code and bill by the minute, and nothing else depends on them. Their rows end
	// at the delete, and the project's sandbox namespace goes after them.
	resources, sandboxesLeft := h.teardownSandboxes(ctx, p, resources)

	// kamaji + dbaas rows first, split out of the bucket sweep entirely: tryTenantClient below can
	// never build a client for them, and their delete is an
	// ArgoCD Application delete on the management/DB cluster whose cascade runs asynchronously.
	// Registered database rows stay live until FinalizeOrphans verifies their release.
	var kamajiServices, dbaasServices []string
	kamajiBusy := make(map[string]int) // clusters of a provider in other hands (clusterInOtherHands): the next sweep looks again
	retryRows := make(map[string]bool)
	{
		var sweep []cloud.CloudResource
		now := time.Now().UTC()
		for i := range resources {
			res := &resources[i]
			es, gerr := h.esSvc.Get(ctx, res.ServiceID)
			if p.HasService(res.ServiceID) {
				switch {
				case gerr != nil:
					retryRows[res.ID] = !errors.Is(gerr, externalservice.ErrNotFound)
				case es != nil:
					retryRows[res.ID] = es.IsProxmox() || es.IsTrueNAS() || es.IsPowerDNS() ||
						es.IsObjectStore() && res.Type == cloud.TypeBucket ||
						es.IsKamaji() && res.Type == cloud.TypeKubernetesCluster && h.kamajiFor != nil ||
						es.IsDbaas() && res.Type == cloud.TypeDatabaseCluster && h.dbaasFor != nil
				}
			}
			if res.Type == cloud.TypeKubernetesCluster {
				a, err := h.cloud.LookupClusterLifecycle(ctx, res.ServiceID, p.ID, res.ExternalID)
				if err != nil {
					return err
				}
				if a != nil {
					if gerr != nil || es == nil || !es.IsKamaji() || h.kamajiFor == nil || a.RowID != res.ID || !a.Confirmed() {
						return cloud.ErrClusterLifecycle
					}
					if err := h.kamajiDelete(ctx, es, p, res); h.clusterInOtherHands(ctx, res, err) {
						kamajiBusy[res.ServiceID]++
					} else if err != nil {
						return err
					}
					if !contains(kamajiServices, res.ServiceID) {
						kamajiServices = append(kamajiServices, res.ServiceID)
					}
					continue
				}
			}
			registered := false
			if res.Type == cloud.TypeDatabaseCluster {
				registration, err := h.cloud.DatabaseRegistration(ctx, res)
				if err != nil {
					return err
				}
				registered = registration != nil
				if registered && (gerr != nil || es == nil || !es.IsDbaas() || h.dbaasFor == nil || registration.ApplicationUID == "" || registration.MarkerUID == "") {
					return cloud.ErrDatabaseRegistration
				}
			}
			if gerr != nil || es == nil || !p.HasService(es.ID) ||
				!(es.IsKamaji() && res.Type == cloud.TypeKubernetesCluster || es.IsDbaas() && res.Type == cloud.TypeDatabaseCluster) {
				sweep = append(sweep, *res)
				continue
			}
			if es.IsDbaas() {
				if h.dbaasFor == nil {
					sweep = append(sweep, *res)
					continue
				}
				ds, derr := h.dbaasFor(es)
				if derr != nil {
					if registered {
						return derr
					}
					slog.Error("teardown: build dbaas service", "project", p.ID, "serviceId", res.ServiceID, "err", derr)
					sweep = append(sweep, *res)
					continue
				}
				if !contains(dbaasServices, res.ServiceID) {
					dbaasServices = append(dbaasServices, res.ServiceID)
				}
				if derr := ds.DeleteDatabaseRow(ctx, p.ID, res); derr != nil {
					if registered {
						return derr
					}
					if errors.Is(derr, cloud.ErrDatabaseRegistration) {
						delete(retryRows, res.ID)
					}
					slog.Error("teardown: delete dbaas database", "project", p.ID, "database", res.ExternalID, "err", derr)
					sweep = append(sweep, *res)
					continue
				}
				if registered {
					continue // the row-driven sweep archives it
				}
				if aerr := h.cloud.DeleteAndArchive(ctx, res, now); aerr != nil {
					slog.Error("teardown: archive dbaas database row", "project", p.ID, "database", res.ExternalID, "err", aerr)
					sweep = append(sweep, *res)
				}
				continue
			}
			if h.kamajiFor == nil {
				sweep = append(sweep, *res)
				continue
			}
			ks, kerr := h.kamajiFor(es)
			if kerr != nil {
				slog.Error("teardown: build kamaji service", "project", p.ID, "serviceId", res.ServiceID, "err", kerr)
				sweep = append(sweep, *res)
				continue
			}
			if !contains(kamajiServices, res.ServiceID) {
				kamajiServices = append(kamajiServices, res.ServiceID)
			}
			if derr := ks.DeleteCluster(ctx, p.ID, res.ExternalID); h.clusterInOtherHands(ctx, res, derr) {
				kamajiBusy[res.ServiceID]++
				continue
			} else if derr != nil {
				if errors.Is(derr, cloud.ErrClusterLifecycle) {
					delete(retryRows, res.ID)
				}
				slog.Error("teardown: delete kamaji cluster", "project", p.ID, "cluster", res.ExternalID, "err", derr)
				sweep = append(sweep, *res)
				continue
			}
			h.kamajiQueueRelease(ctx, res.ServiceID, p.ID, res.ExternalID)
			if aerr := h.cloud.DeleteAndArchive(ctx, res, now); aerr != nil {
				slog.Error("teardown: archive kamaji cluster row", "project", p.ID, "cluster", res.ExternalID, "err", aerr)
				sweep = append(sweep, *res)
			}
		}
		resources = sweep
	}

	remaining := resources
	tried := true // a row whose provider has no client here is not waited for: its own leg below deletes it
	for sweep := 0; sweep < teardownSweeps && len(remaining) > 0 && tried; sweep++ {
		if sweep > 0 {
			// Provider deletes complete asynchronously (routinely 10-30s);
			// back-to-back sweeps would burn every retry inside that window.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(20 * time.Second):
			}
		}
		tried = false
		var stillLeft []cloud.CloudResource
		for i := range remaining {
			res := &remaining[i]
			if res.Type != cloud.TypeBucket || !p.HasService(res.ServiceID) {
				stillLeft = append(stillLeft, *res)
				continue
			}
			cc, ok := h.tryTenantClient(ctx, p, res.ServiceID)
			if !ok {
				stillLeft = append(stillLeft, *res)
				continue
			}
			tried = true
			ws := providers.NewWriteService(cc, h.cloud)
			if err := ws.Delete(ctx, res.ServiceID, res.ExternalID); err != nil {
				stillLeft = append(stillLeft, *res)
			}
		}
		remaining = stillLeft
	}

	// Best-effort orphan finalization for kamaji services. The ArgoCD delete cascade typically
	// still runs for minutes after DeleteCluster, so this pass usually reports pending work —
	// the periodic service-level sweep (syncjob.sweepKamajiOrphans) finishes the job later.
	// What matters HERE is the pending signal: while the cascade still runs, the project's
	// provider-side teardown below must be DEFERRED, or the CAPI finalizers wedge forever.
	// Scan every ATTACHED kamaji service, not just the ones that still had cache rows — a
	// cluster deleted minutes before teardown has no row anymore, but its cascade may still be
	// running.
	for _, svcID := range p.ServiceIDs() {
		es, err := h.esSvc.Get(ctx, svcID)
		if err != nil && !errors.Is(err, externalservice.ErrNotFound) {
			return err // its clusters or databases may still be on their way out
		}
		if err == nil {
			if es.IsKamaji() && !contains(kamajiServices, svcID) {
				kamajiServices = append(kamajiServices, svcID)
			}
			if es.IsDbaas() && !contains(dbaasServices, svcID) {
				dbaasServices = append(dbaasServices, svcID)
			}
		}
	}
	kamajiPending, kamajiFailed := 0, false // one that failed is pending too
	for _, svcID := range kamajiServices {
		es, err := h.esSvc.Get(ctx, svcID)
		if err != nil || es == nil || h.kamajiFor == nil {
			kamajiPending++
			kamajiFailed = true
			continue
		}
		ks, err := h.kamajiFor(es)
		if err != nil {
			kamajiPending++
			kamajiFailed = true
			continue
		}
		pending, ferr := ks.FinalizeOrphans(ctx, p.ID)
		h.noteNotDeleted(ctx, p, svcID, ferr)
		pending = max(pending, kamajiBusy[svcID])
		kamajiPending += pending
		if ferr != nil {
			slog.Warn("teardown: kamaji orphan finalize", "project", p.ID, "serviceId", svcID, "pending", pending, "err", ferr)
			kamajiPending++
			kamajiFailed = true
		} else if pending == 0 && !slices.ContainsFunc(remaining, func(row cloud.CloudResource) bool {
			return row.ServiceID == svcID && row.Type == cloud.TypeKubernetesCluster
		}) {
			nerr := ks.RemoveProjectNamespace(ctx, p.ID)
			h.noteNotDeleted(ctx, p, svcID, nerr)
			if nerr != nil {
				slog.Warn("teardown: kamaji namespace", "project", p.ID, "serviceId", svcID, "err", nerr)
				kamajiPending++
				kamajiFailed = true
			}
		}
	}
	// CAPMOX still needs its pool, worker credentials and network before the
	// Application delete is accepted and while its finalizers run. A database that could not be deleted is reported
	// before a release that only waits.
	if slices.ContainsFunc(remaining, func(row cloud.CloudResource) bool {
		return retryRows[row.ID] && (row.Type == cloud.TypeKubernetesCluster || row.Type == cloud.TypeDatabaseCluster && kamajiPending > 0)
	}) {
		return &incompleteTeardown{left: len(remaining), retry: true}
	}
	if kamajiFailed {
		return fmt.Errorf("teardown: managed Kubernetes releases failed or could not be read, %d pending", kamajiPending)
	}
	if kamajiPending > 0 && (functionsLeft || sandboxesLeft) {
		return fmt.Errorf("teardown could not remove the project's functions, sandboxes or their namespace, %d managed Kubernetes releases pending; the deletion job retries", kamajiPending)
	}
	if kamajiPending > 0 {
		return fmt.Errorf("teardown: %d managed Kubernetes releases pending; %w", kamajiPending, errTeardownWaits)
	}
	// dbaasCredFailed records that a project's limited backup user on the internal store could NOT be revoked, so
	// its row was kept and the caller must be told deprovisioning is incomplete.
	dbaasCredFailed := false

	// Same finalize + pending signal for dbaas: while a database's delete cascade is in flight,
	// defer exactly like kamaji.
	dbaasPending, dbaasFailed := 0, false // one that failed is pending too
	for _, svcID := range dbaasServices {
		es, err := h.esSvc.Get(ctx, svcID)
		if err != nil || es == nil || h.dbaasFor == nil {
			dbaasPending++
			dbaasFailed = true
			continue
		}
		ds, err := h.dbaasFor(es)
		if err != nil {
			dbaasPending++
			dbaasFailed = true
			continue
		}
		pending, ferr := ds.FinalizeOrphans(ctx, p.ID)
		var live []cloud.CloudResource
		if pending == 0 && ferr == nil {
			live, err = h.cloud.FindByServiceProjectAndType(ctx, svcID, p.ID, cloud.TypeDatabaseCluster)
			if err != nil {
				return err
			}
			for _, row := range live {
				// The remainder below already classifies legacy rows. Keep their namespace and credentials, too.
				if !slices.ContainsFunc(remaining, func(left cloud.CloudResource) bool { return left.ID == row.ID }) {
					pending++
				}
			}
		}
		dbaasPending += pending
		if ferr != nil {
			slog.Warn("teardown: dbaas orphan finalize", "project", p.ID, "serviceId", svcID, "pending", pending, "err", ferr)
			dbaasPending++
			dbaasFailed = true
		} else if pending == 0 && len(live) == 0 {
			nerr := ds.RemoveProjectNamespace(ctx, p.ID)
			h.noteNotDeleted(ctx, p, svcID, nerr)
			if nerr != nil {
				slog.Warn("teardown: dbaas namespace", "project", p.ID, "serviceId", svcID, "err", nerr)
				dbaasPending++
				dbaasFailed = true
			} else if bf := es.DbaasConfig().Backup; (bf.PlatformManaged || bf.LimitedKeys) && h.dbaasCreds != nil {
				// Every database of the project is gone: revoke the project's limited backup user on the backup
				// store, then its row — fail closed like the ceph leg (the row stays until the store user is gone).
				admin := client.ObjectStoreConfig{
					S3Endpoint: bf.AdminEndpoint, AdminURL: bf.AdminEndpoint, Region: bf.Region,
					AdminAccessKey: bf.AdminAccessKey, AdminSecretKey: bf.AdminSecretKey, CABundle: bf.CACert,
				}
				user := client.BackupProjectUser(p.ID)
				if bf.LimitedKeys {
					user = client.SharedBackupUser(p.ID, svcID)
				}
				if rerr := h.dbaasCreds.Revoke(ctx, admin, p.ID, svcID, user); rerr != nil {
					slog.Error("teardown: remove dbaas backup user", "project", p.ID, "serviceId", svcID, "err", rerr)
					dbaasCredFailed = true
				}
			}
		}
	}

	// cephRevokeFailed records that a ceph-s3 credential could NOT be revoked (RGW purge failed), so its
	// local record was deliberately kept and the caller must be told deprovisioning is incomplete.
	cephRevokeFailed := false // pveTeardownFailed records that a Proxmox pool could not be fully torn down (VMs left) —
	// teardown reports incomplete so a re-run retries (all pve teardown legs are idempotent).
	pveTeardownFailed := false
	// networksWait: the providers where only the site's network or firewall lock was in the way, which is no failure.
	var networksWait []string

	// File shares go first: the project's addresses return to the pools below, and an export still
	// listing one would hand this project's data to whoever gets it next. Shares left behind therefore
	// stop the Proxmox teardown, and a re-run retries.
	sharesLeft := false
	shareServices, serr := h.trueNASServices(ctx, p)
	if serr != nil {
		slog.Error("teardown: list file share providers", "project", p.ID, "err", serr)
		sharesLeft = true
	}
	for _, es := range shareServices {
		left, terr := h.teardownShares(ctx, p, es, remaining)
		remaining = left
		h.noteNotDeleted(ctx, p, es.ID, terr)
		if terr != nil {
			slog.Error("teardown: file shares", "project", p.ID, "serviceId", es.ID, "err", terr)
			sharesLeft = true
		}
	}
	if sharesLeft {
		pveTeardownFailed = true
	}
	// DNS zones: one left behind keeps answering for the tenant's domain and holds its name, so a failure asks for a re-run.
	zonesLeft := false
	var hostedErr error
	if !domainsLeft {
		zoneServices, zerr := h.powerDNSServices(ctx, p)
		if zerr != nil {
			slog.Error("teardown: list DNS providers", "project", p.ID, "err", zerr)
			zonesLeft = true
		}
		for _, es := range zoneServices {
			left, terr := h.teardownZones(ctx, p, es, remaining)
			remaining = left
			if terr != nil {
				slog.Error("teardown: DNS zones", "project", p.ID, "serviceId", es.ID, "err", terr)
				zonesLeft = true
			}
		}

		hostedErr = h.teardownHostedZones(ctx, p.ID)
		if hostedErr != nil {
			slog.Error("teardown: disconnect DNS zones", "project", p.ID, "err", hostedErr)
			zonesLeft = true
		}
	}

	// A name of an app may still point at its address, which goes to somebody else with the Proxmox teardown below.
	appsLeft, err := h.appNamesLeft(ctx, p.ID)
	if appsLeft {
		slog.Error("teardown: the DNS records of an app are not known to be gone", "project", p.ID, "err", err)
	}

	// Delete the per-service anchor the project is bootstrapped on (admin-scoped client, not
	// project-scoped — a project user cannot delete itself). Best-effort per provider kind.
	for _, svcID := range p.ServiceIDs() {
		es, err := h.esSvc.Get(ctx, svcID)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil { // what it holds of the project is still there
			return err
		}
		if es.IsObjectStore() {
			// ceph-s3: purge the RGW user + ALL its data, then drop the stored credential.
			// The customer-facing DeleteBucket in the sweep above refuses a NON-EMPTY bucket (S3 semantics),
			// so those buckets are still in `remaining`. Force-delete each of THIS project's
			// ceph buckets via Admin Ops (purge-objects) so their cache rows get archived and teardown stops
			// reporting them as undeleted.
			//
			// Prefer the uid that was actually PROVISIONED (stored on the credential, else on the binding)
			// over re-deriving it from current service config — a uidPrefix change between provision and
			// teardown would otherwise target a user that never existed and leave the real one
			// undeprovisioned. The purge of a user that the store does not know is done, so a credential that
			// cannot be read ends this leg: what it names may still be there.
			cred := &cephcred.Credential{}
			if h.cephCreds != nil { // Ceph deletes locked objects with the project's own key alone
				stored, gerr := h.cephCreds.Get(ctx, p.ID, svcID)
				if gerr != nil {
					slog.Error("teardown: read ceph credential", "project", p.ID, "serviceId", svcID, "err", gerr)
					cephRevokeFailed = true
					h.noteNotDeleted(ctx, p, svcID, fmt.Errorf("the stored S3 credential of the project cannot be read: %w", gerr))
					continue
				}
				if stored != nil {
					cred = stored
				}
			}
			cred.RGWUID = cmp.Or(cred.RGWUID, p.StoreUser(es))
			adminCC, cerr := h.teardownStoreClient(ctx, es, cred)
			if cerr != nil {
				// Could not even build the admin client → cloud credentials are NOT revoked. Keep every
				// local credential record so a re-run / operator can still revoke, and report the failure.
				slog.Error("teardown: build ceph admin client", "project", p.ID, "serviceId", svcID, "err", cerr)
				cephRevokeFailed = true
				h.noteNotDeleted(ctx, p, svcID, cerr)
				continue
			}
			now := time.Now().UTC()
			var stillLeft []cloud.CloudResource
			var notDeleted error // the first reason
			for i := range remaining {
				res := &remaining[i]
				if res.ServiceID != svcID || res.Type != cloud.TypeBucket {
					stillLeft = append(stillLeft, *res)
					continue
				}
				if derr := adminCC.ForceDeleteBucket(ctx, res.ExternalID); derr != nil {
					slog.Error("teardown: delete bucket", "project", p.ID, "serviceId", svcID, "externalId", res.ExternalID, "err", derr)
					notDeleted = cmp.Or(notDeleted, derr)
					stillLeft = append(stillLeft, *res)
					continue
				}
				// The bucket is gone cloud-side; archiving the cache row can still fail. Keep it in
				// `remaining` so teardown reports it (a re-run's ForceDeleteBucket is a no-op and retries
				// the archive) rather than silently claiming success with a stale row left behind.
				if aerr := h.cloud.DeleteAndArchive(ctx, res, now); aerr != nil {
					slog.Error("teardown: archive ceph bucket row", "project", p.ID, "externalId", res.ExternalID, "err", aerr)
					stillLeft = append(stillLeft, *res)
				}
			}
			remaining = stillLeft
			// Again, for a key that closeS3Keys could not delete.
			if derr := h.deleteExtraS3Keys(ctx, adminCC, p.ID, svcID); derr != nil {
				slog.Error("teardown: extra S3 keys", "project", p.ID, "serviceId", svcID, "err", derr)
				cephRevokeFailed = true
			}
			if perr := adminCC.PurgeProjectUser(ctx); perr != nil {
				// The parent user (and its keys) is still alive. Keep the stored credential so it can be
				// revoked on a retry; do not blank the only record that identifies it.
				slog.Error("teardown: purge ceph user", "project", p.ID, "rgwUid", cred.RGWUID, "err", perr)
				cephRevokeFailed = true
				notDeleted = cmp.Or(notDeleted, perr)
			} else if h.cephCreds != nil {
				if derr := h.cephCreds.Delete(ctx, p.ID, svcID); derr != nil {
					// RGW user purged but the local record remains — report it so teardown is retried
					// rather than claiming a clean deprovision with stale credentials on file.
					slog.Error("teardown: delete ceph credential record", "project", p.ID, "serviceId", svcID, "err", derr)
					cephRevokeFailed = true
				}
			}
			h.noteNotDeleted(ctx, p, svcID, notDeleted)
			continue
		}
		if es.IsProxmox() {
			// proxmox: destroy every VM still in the project pool, then the pool, then the
			// project's vnets / EVPN zone / security groups. The cache rows
			// of this service are archived here (their VMs are verifiably gone); a failure keeps
			// them so a re-run retries.
			if h.pveFor == nil || sharesLeft || appsLeft {
				pveTeardownFailed = true
				continue
			}
			ps, perr := h.pveFor(es)
			if perr != nil {
				slog.Error("teardown: build pve client", "project", p.ID, "serviceId", svcID, "err", perr)
				pveTeardownFailed = true
				continue
			}
			pool := p.ServicePool(svcID)
			if pool == "" {
				pool = es.PoolFor(p.ID) // pre-pool-stamp bindings: re-derive
			}
			// Before anything goes: the rows, the addresses and the networks below are given back on the pool's word, and
			// neither the pool nor the list says anything of a VM that was moved away or hidden from the token.
			left, gerr := h.appLeftVMs(ctx, p, svcID, remaining)
			if gerr == nil {
				gerr = h.pveRowsGone(ctx, ps, svcID, pool, slices.Concat(remaining, left))
			}
			if gerr != nil {
				slog.Error("teardown: a VM of the project is not known to be gone", "project", p.ID, "serviceId", svcID, "err", gerr)
				pveTeardownFailed = true
				h.noteNotDeleted(ctx, p, svcID, gerr)
				continue
			}
			// Archives first: PVE only lets the token delete one while its VM exists.
			if store := es.PVEBackupStorage(); store != "" {
				if berr := ps.DeleteProjectBackups(ctx, p.ID, pool, store); berr != nil {
					slog.Error("teardown: backups", "project", p.ID, "serviceId", svcID, "err", berr)
					pveTeardownFailed = true
					h.noteNotDeleted(ctx, p, svcID, berr)
					continue
				}
			}
			if terr := ps.TeardownProjectPool(ctx, pool); terr != nil {
				slog.Error("teardown: pve pool", "project", p.ID, "pool", pool, "err", terr)
				pveTeardownFailed = true
				h.noteNotDeleted(ctx, p, svcID, terr)
				continue
			}
			// From here on the VMs are gone. What holds up the rest is named at the project too, or nobody learns why it stays.
			if err := h.releaseProjectDiscs(ctx, ps, svcID, p.ID); err != nil {
				slog.Error("teardown: release ISO claims", "project", p.ID, "serviceId", svcID, "err", err)
				pveTeardownFailed = true
				h.noteNotDeleted(ctx, p, svcID, err)
				continue
			}
			// Files that cannot go yet keep the project, and no more than that: nothing below depends on them. Each note below
			// has them too.
			merr := h.removeProjectMedia(ctx, es, p.ID)
			if merr != nil {
				slog.Error("teardown: customer ISO media", "project", p.ID, "serviceId", svcID, "err", merr)
				pveTeardownFailed = true
			}
			ierr := ps.RemoveImportFiles(ctx, p.ID, es.PVEImportStorage(), true)
			if ierr != nil {
				slog.Error("teardown: uploaded images", "project", p.ID, "serviceId", svcID, "err", ierr)
				pveTeardownFailed = true
			}
			filesLeft := errors.Join(merr, ierr)
			if filesLeft != nil {
				h.noteNotDeleted(ctx, p, svcID, filesLeft)
			}
			if nerr := h.pveTeardownNetworks(ctx, ps, svcID, p.ID); errors.Is(nerr, errNetworkBusy) || errors.Is(nerr, pve.ErrFirewallLockBusy) {
				slog.Info("teardown: the project's networks wait for the next sweep", "project", p.ID, "serviceId", svcID, "reason", nerr)
				if ctx.Err() != nil { // the sweep ended while it waited: no later leg can do anything
					return nerr
				}
				h.noteNotDeleted(ctx, p, svcID, filesLeft)
				networksWait = append(networksWait, svcID)
				continue
			} else if nerr != nil {
				slog.Error("teardown: pve networks", "project", p.ID, "serviceId", svcID, "err", nerr)
				pveTeardownFailed = true
				h.noteNotDeleted(ctx, p, svcID, errors.Join(filesLeft, nerr))
				continue
			}
			if serr := h.pveReleaseProjectSeeds(ctx, ps, svcID, p.ID); serr != nil {
				slog.Error("teardown: release seeds", "project", p.ID, "serviceId", svcID, "err", serr)
				pveTeardownFailed = true
				h.noteNotDeleted(ctx, p, svcID, errors.Join(filesLeft, serr))
				continue
			}
			if h.publicIPs != nil {
				if rerr := h.publicIPs.ReleaseProject(ctx, svcID, p.ID); rerr != nil {
					slog.Error("teardown: release public IPs", "project", p.ID, "serviceId", svcID, "err", rerr)
					pveTeardownFailed = true
					h.noteNotDeleted(ctx, p, svcID, errors.Join(filesLeft, rerr))
					continue
				}
			}
			h.noteNotDeleted(ctx, p, svcID, filesLeft)
			now := time.Now().UTC()
			var stillLeft []cloud.CloudResource
			for i := range remaining {
				res := &remaining[i]
				if res.ServiceID != svcID {
					stillLeft = append(stillLeft, *res)
					continue
				}
				if aerr := h.cloud.DeleteAndArchive(ctx, res, now); aerr != nil {
					slog.Error("teardown: archive pve row", "project", p.ID, "externalId", res.ExternalID, "err", aerr)
					stillLeft = append(stillLeft, *res)
				}
			}
			remaining = stillLeft
			continue
		}
		// Nothing external to delete for the remaining kinds.
		continue
	}

	// Invitations go with their queued mail, whose sealed body holds a join link. None can be added behind this: creating
	// one refuses a project that is being deleted, under the lock this takes.
	invitesLeft := false
	if h.inviteCleanup != nil {
		if err := h.inviteCleanup(ctx, p.ID); err != nil {
			slog.Error("teardown: project invitations", "project", p.ID, "err", err)
			invitesLeft = true
		}
	}

	// Before DELETED, after which no pass comes back for it, and behind the functions, which pull its images.
	registryErr := h.teardownRegistry(ctx, p, registryRows)
	if registryErr != nil && !errors.Is(registryErr, errRegistryDraining) {
		slog.Error("teardown: container registry", "project", p.ID, "err", registryErr)
	}

	// Before the DNS tokens and before DELETED: what a certificate left outside the portal goes first, then its row.
	var certsLeft, ordersWait, dnsTokensLeft bool
	if !domainsLeft {
		if err := h.teardownCertPlaces(ctx, p.ID); err != nil {
			slog.Error("teardown: certificates in use", "project", p.ID, "err", err)
			certsLeft = true
		}
		// Its orders end with it, and their TXT values go while a DNS token is still there to remove them.
		if h.certOrders != nil && !certsLeft {
			done, err := h.certOrders.Close(ctx, p.ID)
			if err != nil {
				slog.Error("teardown: certificate orders", "project", p.ID, "err", err)
				certsLeft = true
			}
			ordersWait = err == nil && !done // the certificate job takes their records out of the DNS
		}

		// DNS tokens, after the test records they may have left at a provider: the row is all that names those. Not before the
		// certificates: the records of their orders go with a token.
		if h.dnsCreds != nil && !certsLeft && !ordersWait && hostedErr == nil { // a zone that is still connected needs its token
			if err := h.dnsCreds.DeleteOwner(ctx, p.ID); err != nil {
				slog.Error("teardown: DNS tokens", "project", p.ID, "err", err)
				dnsTokensLeft = true
			}
		}
	}

	// Its addresses were released above. A reverse name that could not be ended here is ended by the next pass of the names, which finds
	// that nobody has the address any more.
	if h.reverseDNS != nil {
		if err := h.reverseDNS.EndProject(ctx, p.ID); err != nil {
			slog.Error("teardown: reverse names", "project", p.ID, "err", err)
		}
	}

	// Only retry rows with a deletion path. A missing provider or explicit ownership refusal
	// must not be treated as proof that the resource is gone, or polled forever.
	// Rows of a provider whose networks wait were not tried.
	retryRemaining := slices.ContainsFunc(remaining, func(row cloud.CloudResource) bool { return retryRows[row.ID] && !contains(networksWait, row.ServiceID) })
	// Unlike cache rows, an ISO journal may still own staging space or a live
	// PVE copy, including when its provider binding has since disappeared.
	if h.mediaRepo != nil {
		rows, err := h.mediaRepo.List(ctx, pgdoc.M{"projectId": p.ID})
		if err != nil || len(rows) != 0 {
			pveTeardownFailed = true
		}
	}
	// The sealed settings of its apps go with their servers, and before DELETED, after which no pass comes back for them.
	if h.appInstances != nil && !appsLeft && !pveTeardownFailed && len(networksWait) == 0 {
		if err := h.appForget(ctx, p.ID, nil); err != nil { // it says why in the log
			appsLeft = true
		} else if _, err := h.appInstances.DeleteMany(ctx, pgdoc.M{"projectId": p.ID}); err != nil {
			slog.Error("teardown: app instances", "project", p.ID, "err", err)
			appsLeft = true
		}
	}
	p = stored
	expect := p.Status
	retry := retryRemaining || invitesLeft || registryErr != nil || certsLeft || ordersWait || dnsTokensLeft || cephRevokeFailed || dbaasCredFailed || pveTeardownFailed || len(networksWait) > 0 || zonesLeft || appsLeft || sandboxesLeft || functionsLeft || domainsLeft || dbaasPending > 0
	// Before DELETED, after which no pass comes back for them.
	var rowsErr error
	if !retry {
		rowsErr = h.dropProjectRows(ctx, p.ID)
	}
	teardownOutcome(p, retry || rowsErr != nil)
	if _, err := h.svc.SaveIfStatus(ctx, p, expect); err != nil {
		return err
	}
	if rowsErr != nil {
		return fmt.Errorf("teardown could not remove what the portal keeps of the project; the deletion job retries: %w", rowsErr)
	}
	// Only those of projects that are DELETED go. It works across projects and the certificate job repeats it, so it holds up none.
	// The orders of certificates stay: they are what the authorities count by, and the receipts of revocations.
	if p.Status == StatusDeleted {
		if err := h.certDropAccounts(ctx); err != nil {
			slog.Warn("teardown: delete accounts at certificate authorities", "project", p.ID, "err", err)
		}
	}
	if invitesLeft {
		return fmt.Errorf("teardown could not remove the project's invitations; the deletion job retries")
	}
	// Failures first: a wait that hides one would have it tried again on every sweep.
	draining := errors.Is(registryErr, errRegistryDraining)
	if registryErr != nil && !draining {
		return fmt.Errorf("teardown has not ended with the project's container registry; the deletion job retries: %w", registryErr)
	}
	if certsLeft {
		return fmt.Errorf("teardown could not take the project's certificates away from every place that uses them, or end their orders; the deletion job retries")
	}
	if dnsTokensLeft {
		return fmt.Errorf("teardown could not remove the project's DNS tokens or a test record they left at the provider; the deletion job retries")
	}
	if sandboxesLeft {
		return fmt.Errorf("teardown could not remove the project's sandboxes or their namespace; the deletion job retries")
	}
	if functionsLeft {
		return fmt.Errorf("teardown could not remove the project's functions or their namespace; the deletion job retries")
	}
	if zonesLeft {
		return fmt.Errorf("teardown could not remove the project's DNS zones; the deletion job retries")
	}
	if appsLeft {
		return fmt.Errorf("teardown could not remove the DNS records or the settings of the project's apps; the deletion job retries")
	}
	if cephRevokeFailed {
		return fmt.Errorf("teardown could not revoke some ceph-s3 credentials; their local records were kept for retry")
	}
	if dbaasCredFailed {
		return fmt.Errorf("teardown could not revoke some database backup credentials on the internal store; their local records were kept for retry")
	}
	if pveTeardownFailed {
		return fmt.Errorf("teardown could not fully tear down the project's cloud resources; re-run teardown to retry")
	}
	if dbaasFailed {
		return fmt.Errorf("teardown: managed-database releases failed or could not be read, %d pending (docs/managed-dbaas.md)", dbaasPending)
	}
	if retryRemaining {
		return &incompleteTeardown{left: len(remaining), retry: true}
	}
	if len(networksWait) > 0 {
		return fmt.Errorf("teardown has not removed the project's networks yet; the deletion job retries: %w", errNetworkBusy)
	}
	if domainsLeft {
		return fmt.Errorf("teardown is waiting for the project's functions to release their domains; %w", errTeardownWaits)
	}
	if ordersWait {
		return fmt.Errorf("teardown is waiting for the records of the project's certificate orders to leave the DNS; %w", errTeardownWaits)
	}
	if draining {
		return fmt.Errorf("teardown has not ended with the project's container registry; the deletion job retries: %w", registryErr)
	}
	if dbaasPending > 0 {
		return fmt.Errorf("teardown: %d managed-database remnant(s) still finalizing on the DB cluster (docs/managed-dbaas.md); %w", dbaasPending, errTeardownWaits)
	}
	if len(remaining) > 0 {
		return &incompleteTeardown{left: len(remaining)}
	}
	return nil
}

// listedRows lists what a provider runs for one project.
type listedRows interface {
	providers.Provider
	providers.ProjectScoped
	providers.VanishGrace
}

// addOnly keeps the rows that the list does not show: a teardown deletes those itself, with all that belongs to them.
type addOnly struct{ listedRows }

func (addOnly) KeepUnread(*cloud.CloudResource) (keep, changed bool) { return true, false }

// addMissingRows gives the databases or clusters that run for the project on the provider, and have no row, their row.
func (h *Handler) addMissingRows(ctx context.Context, projectID string, es *externalservice.ExternalService) error {
	var listed listedRows
	switch {
	case es.IsKamaji() && h.kamajiFor != nil:
		ks, err := h.kamajiFor(es)
		if err != nil {
			return err
		}
		listed = ks.SyncProvider(es.KamajiRegion(), projectID)
	case es.IsDbaas() && h.dbaasFor != nil:
		ds, err := h.dbaasFor(es)
		if err != nil {
			return err
		}
		listed = ds.SyncProvider(es.DbaasRegion(), projectID)
	default:
		return nil
	}
	_, err := providers.Reconcile(ctx, addOnly{listed}, h.cloud, es.ID, time.Now().UTC())
	return err
}

// teardownGone answers the project without its bindings to providers whose data is gone for good
// (externalservice.DataGoneSince): the legs would ask them for ever. Their rows ended when the data went; what is left here
// are the keys stored for the project. A provider that is only away stays: its legs fail, and the deletion job retries.
// It adds those of unfinishedServices.
func (h *Handler) teardownGone(ctx context.Context, p *Project) (*Project, error) {
	unfinished, err := h.unfinishedServices(ctx, p)
	if err != nil {
		return nil, err
	}
	left := *p
	left.Services = nil
	for _, svc := range slices.Concat(p.Services, unfinished) {
		id := svcField(svc, "serviceId")
		if id == "" { // names nothing, for the legs either
			continue
		}
		es, err := h.esSvc.Get(ctx, id)
		if err != nil && !errors.Is(err, externalservice.ErrNotFound) {
			return nil, err
		}
		var since time.Time
		gone := false
		if err == nil {
			since, gone = es.DataGoneSince()
		}
		if !gone {
			left.Services = append(left.Services, svc)
			continue
		}
		err = h.cloud.DB().WithTx(ctx, func(ctx context.Context) error {
			current, err := h.esSvc.LockBillingProvider(ctx, es)
			if err != nil {
				return err
			}
			if !current {
				return fmt.Errorf("teardown: provider %s changed during deletion; retry", id)
			}
			_, err = h.cloud.EndRows(ctx, pgdoc.M{"serviceId": id, "projectId": p.ID}, since)
			if err != nil || !es.IsObjectStore() {
				return err
			}
			if h.cephKeys != nil {
				// Inside a transaction pgdoc cannot create a missing table on the first delete.
				if err = h.cloud.DB().C("cephS3Key").Ensure(ctx); err == nil {
					err = h.cephKeys.DeleteForProject(ctx, p.ID, id)
				}
			}
			if err == nil && h.cephCreds != nil {
				if err = h.cloud.DB().C("cephRgwCredential").Ensure(ctx); err == nil {
					err = h.cephCreds.Delete(ctx, p.ID, id)
				}
			}
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return &left, nil
}

// bindingUnfinished marks a binding of unfinishedServices. It is never stored.
const bindingUnfinished = "unfinished"

// unfinishedServices are bindings, for the teardown alone, to the providers on which a provisioning of the project failed or
// was cut: the pool and the security group, or the store user and its stored key, are made before the binding.
// ponytail: an empty namespace on a Kubernetes, database or sandbox cluster stays; their legs hold up all others while the
// cluster is away.
func (h *Handler) unfinishedServices(ctx context.Context, p *Project) (out []any, err error) {
	for _, id := range slices.Sorted(maps.Keys(p.ProvisionFailures)) {
		if p.HasService(id) {
			continue
		}
		es, err := h.esSvc.Get(ctx, id)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if es.IsProxmox() || es.IsObjectStore() {
			out = append(out, map[string]any{"serviceId": id, bindingUnfinished: "true"})
		}
	}
	return out, nil
}

// teardownStoreClient reaches an object store as the operator, for the store user of cred.
func (h *Handler) teardownStoreClient(ctx context.Context, es *externalservice.ExternalService, cred *cephcred.Credential) (*client.Client, error) {
	return es.ObjectClient(ctx, cmp.Or(es.CephRegion(), h.defaultRegion), cred.AccessKey, cred.SecretKey, cred.RGWUID, h.cloud.DB())
}

// closeS3Keys takes the project's S3 keys from the customer when the deletion begins. The project's own key is replaced and
// the new one stored, not handed out (s3Credentials): the purge on Ceph needs one. Extra keys are deleted. Every pass does
// it again, which also repairs one that was cut between the two. A failure stops nothing: the store's own leg of the
// teardown deletes the user with its keys, and says so when it cannot.
func (h *Handler) closeS3Keys(ctx context.Context, p *Project) {
	if h.cephCreds == nil {
		return
	}
	for _, svcID := range p.ServiceIDs() {
		es, err := h.esSvc.Get(ctx, svcID)
		if err != nil || es == nil || !es.IsObjectStore() {
			continue
		}
		if _, gone := es.DataGoneSince(); gone {
			continue // it would never answer
		}
		err = h.cephCreds.Exclusive(ctx, p.ID, svcID, func(ctx context.Context) error {
			cred, err := h.cephCreds.Get(ctx, p.ID, svcID)
			if err != nil || cred == nil || cred.RGWUID == "" {
				return err
			}
			cc, err := h.teardownStoreClient(ctx, es, cred)
			if err != nil {
				return err
			}
			_, _, err = cc.RotateKey(ctx, cred.RGWUID, func(access, secret string) error {
				cred.AccessKey, cred.SecretKey = access, secret
				return h.cephCreds.Save(ctx, cred)
			})
			return errors.Join(err, h.deleteExtraS3Keys(ctx, cc, p.ID, svcID))
		})
		if err != nil {
			slog.Warn("teardown: close the project's S3 keys", "project", p.ID, "serviceId", svcID, "err", err)
		}
	}
}

// deleteExtraS3Keys deletes the project's extra S3 keys at the store. They are SEPARATE RGW users ("<projectUid>-<name>",
// without buckets of their own); purging the project's own user does not touch them. FAIL CLOSED (finding F1): only drop a
// local key record once its RGW user is actually purged — otherwise a transient purge failure would leave a live S3 key
// behind with no local inventory left to revoke it.
func (h *Handler) deleteExtraS3Keys(ctx context.Context, cc *client.Client, projectID, serviceID string) error {
	if h.cephKeys == nil {
		return nil
	}
	keys, err := h.cephKeys.List(ctx, projectID, serviceID)
	if err != nil {
		return err
	}
	var failed error
	for i := range keys {
		if err := cc.DeleteChildKey(ctx, keys[i].RGWUID); err != nil {
			failed = errors.Join(failed, fmt.Errorf("purge store user %s: %w", keys[i].RGWUID, err))
			continue // keep the local record so the key can still be revoked later
		}
		// The store user is gone; a failed record delete leaves stale inventory, so report it
		// and keep teardown retryable (the purge re-run is a not-found no-op).
		if err := h.cephKeys.Delete(ctx, keys[i].ID); err != nil {
			failed = errors.Join(failed, fmt.Errorf("delete the record of key %s: %w", keys[i].ID, err))
		}
	}
	return failed
}

// dropProjectRows removes what the platform keeps per project and nothing reads once it is DELETED: sandbox API keys,
// load balancer certificates with their sealed keys (the balancers are gone), the outbound filters its servers were
// asked for, the abuse sweep's observations of its sandboxes, DNS ownership proofs and remembered creates. It tries all of
// them, and can run again. Bills, archived resources, usage and audit events are history and stay.
func (h *Handler) dropProjectRows(ctx context.Context, projectID string) error {
	var errs []error
	if h.peerings != nil {
		if err := h.peerings.DropPendingProject(ctx, projectID); err != nil {
			errs = append(errs, fmt.Errorf("pending network peerings: %w", err))
		}
	}
	of := pgdoc.M{"projectId": projectID}
	for _, x := range []struct {
		what  string
		store *pgdoc.Store
		rows  pgdoc.M
	}{
		{"sandbox API keys", h.sbKeys, of},
		{"build context uploads", h.cloud.DB().C(contextUploads), of},
		{"GitHub build link flow", h.cloud.DB().C(ghFlows), pgdoc.M{"_id": projectID}},
		{"GitHub build links", h.cloud.DB().C(ghGrants), pgdoc.M{"_id": projectID}},
		{"GitHub runner link flow", h.cloud.DB().C(runnerFlows), pgdoc.M{"_id": projectID}},
		{"GitHub runner organization", h.cloud.DB().C(runnerGrants), pgdoc.M{"_id": projectID}},
		{"load balancer certificates", h.lbCerts, of},
		{"certificate alarms", h.certAlarms(), of},
		{"server egress records", egressStore(h.cloud.DB()), of},
		{"server network speed records", speedStore(h.cloud.DB()), of},
		// _id = abuse:<serviceId>:<projectId>:<sandboxId>; a rotation:<serviceId> row is the provider's.
		{"sandbox abuse records", h.sbSafety, pgdoc.M{"_id": pgdoc.M{"$regex": "^abuse:[^:]+:" + regexp.QuoteMeta(projectID) + ":"}}},
		{"DNS ownership proofs", h.dnsOwnership, of},
		{"DNS names", h.dnsNamesStore(), of}, // the zones, and the portal's records in them, are gone by now (teardownZones)
		{"DNS lookup counts", h.dnsLookups, of},
		{"remembered creates", h.idempotency, of},
		{"registry tag dates", h.cloud.DB().C("registry_tags"), of},
		{"registry pull dates", h.cloud.DB().C("registry_pulls"), of},
		{"registry mirrors", h.cloud.DB().C("registry_mirrors"), of},
		{"registry mirror checks", h.cloud.DB().C("registry_mirror_checks"), of},
		{"registry life cycle rules", h.cloud.DB().C("registry_lifecycle"), of},
		{"registry life cycle runs", h.cloud.DB().C("registry_lifecycle_runs"), of},
		{"registry life cycle batches", h.cloud.DB().C("registry_lifecycle_batches"), of},
	} {
		if x.store == nil {
			continue
		}
		if _, err := x.store.DeleteMany(ctx, x.rows); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", x.what, err))
		}
	}
	return errors.Join(errs...)
}

// noteNotDeleted shows the operator at the project why its data on a provider is still there, where the provisioning
// failures are shown; nil takes the reason away. A pass that was cut has none: the next one goes on. Where no binding names
// the provider the entry stays to the end: it is all that leads the next pass there (unfinishedServices).
func (h *Handler) noteNotDeleted(ctx context.Context, p *Project, serviceID string, why error) {
	if why == nil && slices.ContainsFunc(p.Services, func(svc any) bool {
		return svcField(svc, "serviceId") == serviceID && svcField(svc, bindingUnfinished) != ""
	}) {
		return
	}
	if _, known := p.ProvisionFailures[serviceID]; ctx.Err() != nil || why == nil && !known {
		return
	}
	failures := maps.Clone(p.ProvisionFailures)
	delete(failures, serviceID)
	if why != nil {
		if failures == nil {
			failures = map[string]ProvisionFailure{}
		}
		failures[serviceID] = ProvisionFailure{Message: why.Error(), At: time.Now().UTC()}
	}
	p.ProvisionFailures = failures
	if err := h.svc.repo.SetProvisionFailures(ctx, p.ID, failures); err != nil {
		slog.Warn("teardown: record why a provider's data is still there", "project", p.ID, "serviceId", serviceID, "err", err)
	}
}

// pveServersSeen refuses while the VM of a server of the project is neither listed in its pool nor proved gone: such a VM
// may use the network or the security group that the caller is about to delete.
func (h *Handler) pveServersSeen(ctx context.Context, ps *pve.Service, serviceID, projectID string) error {
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, serviceID, projectID, cloud.TypeServer)
	if err != nil {
		return err
	}
	return ps.RowsGone(ctx, ps.PoolFor(projectID), rows)
}

// pveRowsGone is nil once every VM that the provider's rows name is one the token lists in the project's pool, which the
// teardown destroys, or is proved gone.
func (h *Handler) pveRowsGone(ctx context.Context, ps *pve.Service, serviceID, pool string, rows []cloud.CloudResource) error {
	rows = slices.DeleteFunc(slices.Clone(rows), func(r cloud.CloudResource) bool { return r.ServiceID != serviceID })
	errs := []error{ps.RowsGone(ctx, pool, rows)}
	for i := range rows {
		if rows[i].Type != cloud.TypeLoadBalancer {
			continue
		}
		lb, err := lbOfRow(&rows[i])
		if err != nil {
			return err
		}
		id, err := h.lbUnreached(ctx, serviceID, ps, pool, lb, lb.ServerID, lb.Left)
		if err == nil && id != "" {
			err = fmt.Errorf("VM %s of load balancer %s is not in the project's pool as the portal's token sees it, and it is not known to be gone", id, lb.Name)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// teardownOutcome keeps a pass with retryable work in DELETE_IN_PROGRESS, without changing the original schedule.
func teardownOutcome(p *Project, retry bool) {
	if retry {
		p.Status = StatusDeleteInProgress
		return
	}
	p.Status = StatusDeleted
}

// teardownShares deletes everything the NAS holds for the project, cached or not, and archives the provider's rows.
// It returns the rows still to delete; a failure keeps the rows so a re-run retries.
func (h *Handler) teardownShares(ctx context.Context, p *Project, es *externalservice.ExternalService, rows []cloud.CloudResource) ([]cloud.CloudResource, error) {
	if err := h.checkShareOwner(ctx, p, es); err != nil {
		return rows, err
	}
	ts, err := es.TrueNASService()
	if err != nil {
		return rows, err
	}
	defer ts.C.Close()
	list, err := ts.List(ctx, p.ID)
	if err != nil {
		return rows, err
	}
	for i := range list {
		if err := ts.Delete(ctx, p.ID, list[i].Dataset); err != nil {
			return rows, fmt.Errorf("share %s: %w", list[i].Dataset, err)
		}
	}
	// One that the list left out is gone only when the NAS says so of it alone. It may be under an earlier parentDataset,
	// where Delete does not go.
	for i := range rows {
		id := rows[i].ExternalID
		if rows[i].ServiceID != es.ID || rows[i].Type != cloud.TypeShare || slices.ContainsFunc(list, func(s truenas.Share) bool { return s.Dataset == id }) {
			continue
		}
		if err := ts.Gone(ctx, id); err != nil {
			return rows, fmt.Errorf("share %s: %w", id, err)
		}
	}
	now := time.Now().UTC()
	var left []cloud.CloudResource
	for i := range rows {
		if rows[i].ServiceID != es.ID || h.cloud.DeleteAndArchive(ctx, &rows[i], now) != nil {
			left = append(left, rows[i])
		}
	}
	return left, nil
}

// contains is a tiny []string membership helper (avoids importing slices for one call site).
func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}
