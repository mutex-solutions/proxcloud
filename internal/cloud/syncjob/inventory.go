package syncjob

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// One sync invocation only: visibility failure must suppress its dependent
// destructive passes, without leaving sticky process-wide failure state.
type inventoryFailures struct {
	mu                  sync.Mutex
	providers, projects map[string]bool
}
type inventoryFailuresKey struct{}

func withInventoryFailures(ctx context.Context) context.Context {
	if _, ok := ctx.Value(inventoryFailuresKey{}).(*inventoryFailures); ok {
		return ctx
	}
	return context.WithValue(ctx, inventoryFailuresKey{}, &inventoryFailures{providers: map[string]bool{}, projects: map[string]bool{}})
}
func markInventoryFailure(ctx context.Context, serviceID, projectID string) {
	if s, ok := ctx.Value(inventoryFailuresKey{}).(*inventoryFailures); ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.providers[serviceID], s.projects[projectID] = true, true
	}
}
func inventoryFailed(ctx context.Context, serviceID, projectID string) bool {
	if s, ok := ctx.Value(inventoryFailuresKey{}).(*inventoryFailures); ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		return serviceID != "" && s.providers[serviceID] || projectID != "" && s.projects[projectID]
	}
	return false
}

// runAnswers holds, for one run of the services sync, which Proxmox providers answered at their first use. A dead cluster
// otherwise costs every project attached to it its own wait, and the run is over before the projects of the others.
type runAnswersKey struct{}

func withRunAnswers(ctx context.Context) context.Context {
	ctx = providers.WithBucketSync(ctx)
	ctx = context.WithValue(ctx, runZonesKey{}, map[string]*zoneList{})
	ctx = context.WithValue(ctx, runImportsKey{}, map[string][]pve.ImportFile{})
	return context.WithValue(ctx, runAnswersKey{}, map[string]bool{})
}

// runZonesKey holds, for one run of the services sync, the zones of each PowerDNS provider as its first project read them:
// the API gives the zones of the whole server only, however many projects ask. The same rules as for runAnswers.
type runZonesKey struct{}

type zoneList struct {
	at    time.Time // before the read
	zones []powerdns.Zone
	err   error
}

// zonesOf reads the provider's zones once in a run, within the HTTP client's own time limit. A server that does not answer
// is logged once, and what is stored of it stays for the run.
func (j *Job) zonesOf(ctx context.Context, ds *powerdns.Service, es *externalservice.ExternalService) (*zoneList, error) {
	lists, _ := ctx.Value(runZonesKey{}).(map[string]*zoneList)
	if l := lists[es.ID]; l != nil {
		return l, l.err
	}
	l := &zoneList{at: j.now()}
	l.zones, l.err = ds.All(ctx)
	if ctx.Err() != nil {
		return l, ctx.Err() // cut off by a limit of the caller: nothing is known of the server
	}
	if l.err != nil {
		j.log.Error("syncjob: the PowerDNS server does not list its zones; left out for the rest of this run, what is stored of it stays",
			"serviceId", es.ID, "service", es.Name, "err", l.err)
	}
	if lists != nil {
		lists[es.ID] = l
	}
	return l, l.err
}

// runImportsKey holds, for one run of the services sync, the files on each Proxmox provider's import store as the first
// project read them: a store on the nodes' own disks costs a request for each node. The same rules as for runAnswers.
type runImportsKey struct{}

// importsOf lists the provider's import store once in a run. What could not be read, or not within the limit of the project
// that came first, waits for the next run: its files are old and nobody uses them.
func (j *Job) importsOf(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) []pve.ImportFile {
	lists, _ := ctx.Value(runImportsKey{}).(map[string][]pve.ImportFile)
	files, known := lists[es.ID]
	if known {
		return files
	}
	files, err := ps.ImportFiles(ctx, es.PVEImportStorage())
	if err != nil {
		j.log.Warn("syncjob: look for the files of image imports that were cut, retrying on the next sync", "serviceId", es.ID, "err", err)
	}
	if lists != nil {
		lists[es.ID] = files
	}
	return files
}

// askProviders asks the Proxmox providers of p that this run has not used yet whether they answer, and the PowerDNS
// providers for their zones. Run does it before a project's time limit starts: the wait for a dead cluster or a slow DNS
// server is the run's, and must neither leave the project's other providers without time nor be made again for the next
// project. What fails here is for syncProject to report.
func (j *Job) askProviders(ctx context.Context, p *project.Project, esCache map[string]*externalservice.ExternalService) {
	for _, id := range p.ServiceIDs() {
		es, err := j.cachedService(ctx, id, esCache)
		if err != nil || es.Type != externalservice.TypeCloud {
			continue
		}
		if syncsPowerDNS(es) {
			if ds, err := es.PowerDNSService(); err == nil {
				_, _ = j.zonesOf(ctx, ds, es)
			}
		}
		if !syncsProxmox(es) {
			continue
		}
		if ps, err := j.pveFor(es); err == nil {
			j.answers(ctx, ps, es)
		}
	}
}

// answers reports whether the provider answers in this run, by one read of /version. A run walks its projects one after
// the other, so the map needs no lock. A provider left out here is not marked by markInventoryFailure, on purpose:
// nothing was read, so no row changed, and what is computed from the rows (a project's file share exports) stays right.
func (j *Job) answers(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) bool {
	answered, ok := ctx.Value(runAnswersKey{}).(map[string]bool)
	if !ok {
		return true
	}
	if a, known := answered[es.ID]; known {
		return a
	}
	err := noAnswer(ctx, ps)
	if ctx.Err() != nil {
		return false // cut off by a limit of the caller, which says nothing about the cluster
	}
	if err != nil {
		j.log.Error("syncjob: the Proxmox cluster does not answer; left out for the rest of this run, what is stored of it stays",
			"serviceId", es.ID, "service", es.Name, "err", err)
	}
	answered[es.ID] = err == nil
	return err == nil
}

// noAnswer is why no address of the cluster answered: the connection failed or ran out of time. It is nil when one did,
// if only with a refusal: that is for the reads that follow to report. The read has the client's own limits: a connection
// to one dead address alone takes 5 seconds, so a shorter limit here would call a cluster dead whose first address is down.
func noAnswer(ctx context.Context, ps *pve.Service) error {
	_, err := ps.C.Version(ctx)
	var unreached net.Error // the HTTP client's errors are all of this kind, a refused certificate too
	if errors.As(err, &unreached) {
		return err
	}
	return nil
}
