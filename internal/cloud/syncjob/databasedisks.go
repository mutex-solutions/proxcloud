package syncjob

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// databasedisks.go: volume capacity and disk use on the database row (dbaas/diskuse.go). A job of its own beside
// the services sync: a slow answer here holds back no list. File system metrics are read once per provider;
// capacity comes from a get of each instance's volume claim.
//
// The volumes are measured by the kubelets, and who can ask them depends on the site. On a managed-services platform the
// portal asks the kubelets with the admin credential that it runs the platform with, also when the provider has a
// Prometheus, which need not have the figures of the volumes. The provider's own credential may not, and gets no right for
// it: nodes/proxy, or pods/proxy across the cluster, reaches far more than databases. On any other cluster the provider's
// Prometheus (config.metrics) has them, and disk autoscale reads them there too. Elsewhere the use is not known, and only
// the database's log tells a write that failed.

const (
	databaseVolumesFor = 20 * time.Second // to read the volumes of one provider
	databaseDisksFor   = time.Minute      // for all that is read of one provider
	databaseDisksAt    = 8                // providers, and projects of each, at once
)

// WithPlatformVolumes wires the volumes of a managed-services installation (nil = not known there).
func (j *Job) WithPlatformVolumes(f func(ctx context.Context, installationID string) (dbaas.Volumes, error)) *Job {
	j.platformVolumes = f
	return j
}

// RunDatabaseDisks reads the disks of every database once. What fails is not known on the rows it concerns, and logged.
func (j *Job) RunDatabaseDisks(ctx context.Context) error {
	services, err := j.services.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return err
	}
	var g errgroup.Group
	g.SetLimit(databaseDisksAt)
	for i := range services {
		if es := &services[i]; es.IsDbaas() && !es.IsDisabled() {
			g.Go(func() error {
				if err := j.databaseDisks(ctx, es); err != nil {
					j.log.Error("syncjob: database disks", "serviceId", es.ID, "err", err)
				}
				return nil
			})
		}
	}
	return g.Wait()
}

func (j *Job) databaseDisks(ctx context.Context, es *externalservice.ExternalService) error {
	rows, err := j.cloud.FindByServiceAndType(ctx, es.ID, cloud.TypeDatabaseCluster)
	if err != nil {
		return err
	}
	ds, unavailable := j.dbaasFor(es)
	var errs []error
	projects := map[string][]*cloud.CloudResource{}
	dbs := map[string][]dbaas.DiskDatabase{}
	measureUse := false
	for i := range rows {
		d, _ := rows[i].Data["database"].(map[string]any)
		engine, _ := d["engine"].(string)
		// Every engine has volume claims. Only some also report file system use.
		measureUse = measureUse || dbaas.MeasuresDisk(engine)
		if unavailable != nil {
			errs = append(errs, j.cloud.SetDatabaseDisk(ctx, &rows[i], dbaas.UnknownDisk(rows[i].Data, rows[i].DatabaseDisk, j.now())))
			continue
		}
		p := rows[i].ProjectID
		projects[p] = append(projects[p], &rows[i])
		dbs[p] = append(dbs[p], dbaas.DiskDatabase{ID: rows[i].ExternalID, Data: rows[i].Data, Was: rows[i].DatabaseDisk})
	}
	if len(errs) > 0 { // the client could not be built
		return errors.Join(append(errs, unavailable)...)
	}
	if len(projects) == 0 {
		return nil
	}
	reading, cancel := context.WithTimeout(ctx, databaseDisksFor)
	defer cancel()
	var volumes dbaas.Volumes
	if measureUse {
		volumes, err = j.databaseVolumes(reading, es)
		if err != nil {
			j.log.Warn("syncjob: the use of some or all database volumes could not be read; it is not known on their databases", "serviceId", es.ID, "err", err)
		}
	}
	var g errgroup.Group
	g.SetLimit(databaseDisksAt)
	for p, of := range projects {
		g.Go(func() error {
			var errs []error
			for i, disk := range ds.DiskUse(reading, p, dbs[p], volumes, j.now()) {
				errs = append(errs, j.cloud.SetDatabaseDisk(ctx, of[i], disk))
			}
			return errors.Join(errs...)
		})
	}
	return g.Wait()
}

// databaseVolumes reads the volumes of a provider's databases. An error can come with the volumes that were read. None
// and no error: nothing measures them here.
func (j *Job) databaseVolumes(ctx context.Context, es *externalservice.ExternalService) (dbaas.Volumes, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseVolumesFor)
	defer cancel()
	if id := es.OwningInstallation(); id != "" && j.platformVolumes != nil {
		return j.platformVolumes(ctx, id)
	}
	if es.MetricsSource() != externalservice.MetricsSourcePrometheus {
		return nil, nil
	}
	prom, err := metrics.NewPrometheus(es.PrometheusMetricsConfig())
	if err != nil {
		return nil, err
	}
	// One claim can have two series for some minutes after its pod moved: the fuller one counts.
	ask := func(of, stat string) (map[string]float64, error) {
		return prom.InstantValues(ctx, fmt.Sprintf(
			`label_join(%s by (namespace, persistentvolumeclaim) (kubelet_volume_stats_%s_bytes{namespace=~"%s.+"}), "volume", "/", "namespace", "persistentvolumeclaim")`,
			of, stat, dbaas.NamespaceFor("")), "volume")
	}
	used, err := ask("max", "used")
	if err != nil {
		return nil, err
	}
	free, err := ask("min", "available")
	if err != nil {
		return nil, err
	}
	out := dbaas.Volumes{}
	for volume, n := range used {
		if left, ok := free[volume]; ok {
			ns, claim, _ := strings.Cut(volume, "/")
			out.Add(ns, claim, dbaas.VolumeUse{Used: int64(n), Free: int64(left)})
		}
	}
	return out, nil
}
