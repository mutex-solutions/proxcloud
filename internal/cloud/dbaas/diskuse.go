package dbaas

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

// diskuse.go: how full the disk of each instance is, said on the database's row before writes fail and when they do. A
// PostgreSQL whose tables cannot grow goes on running and stays healthy for its operator (diskfull.go is the later state,
// in which it has stopped). What cannot be read is "unknown": never "ok", and never "full".

// The states of a reading.
const (
	diskOK         = "ok"
	diskAlmostFull = "almost_full"
	diskFullState  = "full" // writes that need room fail
	diskUnknown    = "unknown"
)

const (
	// A warning begins at diskWarnFrom and ends under diskWarnUntil, so one at the border does not come and go.
	diskWarnFrom, diskWarnUntil = 85, 82
	// diskNothing is one page of PostgreSQL: with less left, no table grows.
	diskNothing = 8 << 10
	// diskLittle is one log file of PostgreSQL. A write that failed a moment ago fails again while no more than that is
	// free. With more, something gave room back since, or the write was a large one.
	diskLittle = 16 << 20
	// diskEasesAt is what has to be free before a full disk is called less than full: a checkpoint gives a little back,
	// and the next writes take it.
	diskEasesAt = 4 * diskLittle
	// writeFailedFor is how long a failed write in the log counts.
	writeFailedFor = 15 * time.Minute
	// growthSettles is how long the old volume can still be what is measured, and what writes fail on, after the size grew:
	// ArgoCD, the operator, the resize and the kubelet's own cache come first. Storage never shrinks, so nothing read in
	// this time may ask for a second growth: a reading is "ok" or "unknown" then.
	growthSettles = 10 * time.Minute
	// grownFor is how long a growth stays on the row: until no failed write from before growthSettles counts any more.
	grownFor = growthSettles + writeFailedFor
	// diskLogFor bounds the read of one log, so a slow one leaves time for the databases after it.
	diskLogFor = 5 * time.Second
)

// VolumeUse is what the file system of a volume says, in bytes. Free is what a database can still write: a reserve of the
// file system is in neither, as in df.
type VolumeUse struct{ Used, Free int64 }

func (v VolumeUse) percent() int { return int(100 * v.Used / max(v.Used+v.Free, 1)) }

// Volumes is the use of the volumes of a database cluster by "<namespace>/<claim>".
type Volumes map[string]VolumeUse

// Add notes the use of one claim. One without a size says nothing.
func (v Volumes) Add(ns, claim string, use VolumeUse) {
	if use.Used >= 0 && use.Free >= 0 && use.Used+use.Free > 0 {
		v[ns+"/"+claim] = use
	}
}

// MeasuresDisk reports whether the row of a database of this engine says how full its disk is.
func MeasuresDisk(engine string) bool {
	return engine == EnginePostgreSQL || engine == EngineFerretDB || engine == EngineMariaDB
}

// DiskDatabase is a database whose disk is looked at: Data is its row's, Was the reading before (CloudResource.DatabaseDisk).
type DiskDatabase struct {
	ID        string
	Data, Was map[string]any
}

// UnknownDisk is the reading of a database of which nothing could be read. It names the size and the number of instances
// that the row has, because a reading is of those alone (cloud.ShowDatabaseDisk), and keeps what the next one needs: that a
// warning stands, and since when the size is a new one.
func UnknownDisk(data, was map[string]any, now time.Time) map[string]any {
	db, _ := data["database"].(map[string]any)
	d := map[string]any{"read_at": stamp(now), "storage_gib": db["storage_gib"], "replicas": db["replicas"]}
	if !MeasuresDisk(digStr(db, "engine")) {
		return d // capacity only, no disk use on this engine
	}
	d["state"] = diskUnknown
	if was["warned"] == true {
		d["warned"] = true
	}
	if had := intAt(was, "storage_gib"); had > 0 && intAt(db, "storage_gib") > had {
		d["grown_at"] = stamp(now)
	} else if at := timeAt(was, "grown_at"); now.Sub(at) < grownFor {
		d["grown_at"] = stamp(at)
	}
	return d
}

// GrownDisk is the reading right after the storage grew to sizeGi. It is written with the growth, so that also a database
// that no reading was made of yet has it.
func GrownDisk(data, was map[string]any, sizeGi int, now time.Time) map[string]any {
	d := UnknownDisk(data, was, now)
	d["storage_gib"], d["grown_at"] = sizeGi, stamp(now)
	return d
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func timeAt(m map[string]any, key string) time.Time {
	t, _ := time.Parse(time.RFC3339, digStr(m, key))
	return t
}

// diskInstances is what the operator's object says of a database: the claim of each instance by the instance's name, and
// the instance that takes the writes, "" while that is not known or moves to another one.
type diskInstances struct {
	claims  map[string]string
	primary string
	stopped bool
}

// DiskUse is the reading for each database, in order. List each kind of object once per project to find the instances
// and their claims. Only a disk that is nearly full or not known needs a log. ctx bounds the whole project.
func (s *Service) DiskUse(ctx context.Context, projectID string, dbs []DiskDatabase, volumes Volumes, now time.Time) []map[string]any {
	ns := NamespaceFor(projectID)
	read := map[string]map[string]map[string]any{}
	object := func(group, version, plural, name string) map[string]any { // listed once per project
		if read[plural] == nil {
			read[plural] = s.crsByName(ctx, group, version, plural, ns)
		}
		return read[plural][name]
	}
	pods := sync.OnceValues(func() ([]map[string]any, error) { return s.api.ListPods(ctx, ns, "") })
	out := make([]map[string]any, 0, len(dbs))
	for _, db := range dbs {
		engine := digStr(db.Data, "database", "engine")
		of := instancesOf(engine, db.ID, object, pods)
		out = append(out, s.diskUse(ctx, ns, db, engine, of, volumes, now))
	}
	return out
}

// instancesOf finds the instances of one database with their claims. object reads an operator's object by its name.
func instancesOf(engine, id string, object func(group, version, plural, name string) map[string]any, pods func() ([]map[string]any, error)) diskInstances {
	of := diskInstances{claims: map[string]string{}}
	if !MeasuresDisk(engine) {
		if list, err := pods(); err == nil {
			of.claims = podClaims(list, engine, id)
		}
	} else if engine == EngineMariaDB {
		if c := object("k8s.mariadb.com", "v1alpha1", "mariadbs", id); c != nil {
			want, _ := dig(c, "spec", "replicas").(float64)
			for i := range int(want) {
				name := fmt.Sprintf("%s-%d", id, i)
				of.claims[name] = "storage-" + name
			}
			of.primary = digStr(c, "status", "currentPrimary")
			if to, ok := dig(c, "spec", "replication", "primary", "podIndex").(float64); ok && of.primary != fmt.Sprintf("%s-%d", id, int(to)) {
				of.primary = "" // it moves
			}
			if want == 1 {
				of.primary = id + "-0"
			}
		}
	} else if c := object("postgresql.cnpg.io", "v1", "clusters", cnpgClusterName(engine, id)); c != nil {
		for _, name := range instanceNames(c) {
			of.claims[name] = name
		}
		of.primary, of.stopped = steadyPrimary(c), diskFull(c)
	}
	return of
}

// volumesHave reports whether the volume of every instance has sizeGi. One that is missing or cannot be read is an error.
// There can be more than were asked for, while a smaller number waits to be applied.
func (s *Service) volumesHave(ctx context.Context, ns, engine, id string, instances, sizeGi int) (bool, error) {
	of := instancesOf(engine, id, func(group, version, plural, name string) map[string]any {
		return s.crsByName(ctx, group, version, plural, ns)[name]
	}, func() ([]map[string]any, error) { return s.api.ListPods(ctx, ns, "") })
	d := map[string]any{"storage_gib": sizeGi, "replicas": max(instances, len(of.claims))}
	s.readCapacity(ctx, ns, engine, DiskDatabase{ID: id}, of.claims, d, time.Now())
	has, ok := dig(d, "capacity", "actual_gib").(float64)
	if !ok {
		return false, errors.New("the volume claims of its instances cannot all be read")
	}
	return has >= float64(sizeGi), nil
}

// podClaims reads the single data claim of each instance on engines without a Cluster or MariaDB object. Ignore
// proxies, backup jobs and the OpenSearch bootstrap pod. Never guess which of several claims holds the data.
func podClaims(pods []map[string]any, engine, id string) map[string]string {
	label, _, _ := strings.Cut(PodSelectorFor(engine, id), "=")
	prefix, container := PodNamePrefixFor(engine, id)+"-", LogContainerFor(engine)
	claims := map[string]string{}
	for _, pod := range pods {
		name := digStr(pod, "metadata", "name")
		if !strings.HasPrefix(name, prefix) || digStr(pod, "metadata", "labels", label) != id || dig(pod, "metadata", "deletionTimestamp") != nil ||
			engine == EngineOpenSearch && digStr(pod, "metadata", "labels", "opensearch.org/opensearch-nodepool") != "nodes" {
			continue
		}
		containers, _ := dig(pod, "spec", "containers").([]any)
		if !slices.ContainsFunc(containers, func(raw any) bool {
			c, _ := raw.(map[string]any)
			return container != "" && c["name"] == container
		}) {
			continue
		}
		volumes, _ := dig(pod, "spec", "volumes").([]any)
		for _, raw := range volumes {
			v, _ := raw.(map[string]any)
			if claim := digStr(v, "persistentVolumeClaim", "claimName"); claim != "" {
				if claims[name] != "" {
					return nil
				}
				claims[name] = claim
			}
		}
	}
	return claims
}

// readCapacity needs every instance. A request is not a capacity, and the usable space the kubelet reports excludes
// file system overhead. Use only bound claims' status, even when a larger request has already been accepted.
func (s *Service) readCapacity(ctx context.Context, ns, engine string, db DiskDatabase, claims map[string]string, d map[string]any, now time.Time) {
	stored := intAt(d, "storage_gib")
	if stored <= 0 || len(claims) == 0 || len(claims) != intAt(d, "replicas") {
		return
	}
	smallest, missing := math.Inf(1), 0.0
	seen := map[string]bool{}
	for _, name := range claims {
		if seen[name] {
			return
		}
		seen[name] = true
		pvc, err := s.api.GetCore(ctx, "persistentvolumeclaims", ns, name)
		if err != nil || digStr(pvc, "status", "phase") != "Bound" || dig(pvc, "metadata", "deletionTimestamp") != nil {
			return
		}
		if (engine == EnginePostgreSQL || engine == EngineFerretDB) && digStr(pvc, "metadata", "labels", "cnpg.io/cluster") != cnpgClusterName(engine, db.ID) {
			return
		}
		gi, err := parseGiQty(digStr(pvc, "status", "capacity", "storage"))
		if err != nil || gi <= 0 || math.IsNaN(gi) || math.IsInf(gi, 0) {
			return
		}
		smallest = min(smallest, gi)
		// Billing counts each instance separately. Surplus on one volume cannot fill another volume's shortfall.
		missing += max(float64(stored)-gi, 0)
	}
	capacity := map[string]any{"actual_gib": smallest}
	d["capacity"] = capacity
	if smallest >= float64(stored) {
		return
	}
	// A first reading, a different target or a gap in readings starts a new grace period. Only a fresh reading
	// can raise the warning, not the passage of time while the cluster is unreachable.
	now = now.Truncate(time.Second) // read_at and since are stored to the second
	was := db.Was
	previous, _ := was["capacity"].(map[string]any)
	since := timeAt(previous, "since")
	if since.IsZero() || was["storage_gib"] != d["storage_gib"] || was["replicas"] != d["replicas"] || now.Sub(timeAt(was, "read_at")) > growthSettles {
		since = now
	}
	capacity["since"] = stamp(since)
	if now.Sub(since) >= growthSettles {
		capacity["missing_gib"] = missing
		capacity["message"] = fmt.Sprintf("Storage expansion is incomplete. The smallest volume is %g GiB. Billing uses %d GiB per instance. Ask your operator to check storage limits and your bill before requesting more space.", smallest, stored)
	}
}

func (s *Service) diskUse(ctx context.Context, ns string, db DiskDatabase, engine string, of diskInstances, volumes Volumes, now time.Time) map[string]any {
	d := UnknownDisk(db.Data, db.Was, now)
	s.readCapacity(ctx, ns, engine, db, of.claims, d, now)
	if !MeasuresDisk(engine) {
		return d
	}
	row, _ := db.Data["database"].(map[string]any)
	limit, replicas := diskWarnFrom, max(intAt(row, "replicas"), 1)
	if d["warned"] == true {
		limit = diskWarnUntil
	}
	grown := timeAt(d, "grown_at")
	settling := now.Sub(grown) < growthSettles

	worst, fullest, instances := -1, "", []any{}
	names := make([]string, 0, len(of.claims))
	for name := range of.claims {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		use, ok := volumes[ns+"/"+of.claims[name]]
		if !ok {
			continue
		}
		p := use.percent()
		if instances = append(instances, map[string]any{"name": name, "used_percent": p}); p > worst {
			worst, fullest = p, name
		}
	}
	state, message, fill := diskUnknown, "", fmt.Sprintf("The disk is %d %% full.", worst)
	if replicas > 1 {
		fill = fmt.Sprintf("The disk of instance %s is %d %% full.", fullest, worst)
	}
	switch {
	case !of.stopped && worst >= 0 && worst < limit && len(instances) == len(names) && len(names) >= replicas:
		state = diskOK
	case worst >= limit && !settling:
		state, message = diskAlmostFull, fill+" Grow the storage before writes fail."
	}
	if state != diskOK && !settling {
		vol, measured := volumes[ns+"/"+of.claims[of.primary]]
		var failed time.Time
		if engine != EngineMariaDB && of.primary != "" && !of.stopped && (!measured || vol.percent() >= limit) {
			since := now.Add(-writeFailedFor)
			if settled := grown.Add(growthSettles); settled.After(since) {
				since = settled // what failed before it can have failed on the smaller disk
			}
			failed = s.writeFailed(ctx, ns, of.primary, since)
		}
		at := failed.UTC().Format("2006-01-02 15:04")
		switch {
		case of.stopped:
			// The row says it with disk_full, and what to do. A sentence here would outlive that by minutes when the
			// database goes on, and ask for storage that it no longer needs.
			state, message = diskFullState, ""
		case !failed.IsZero() && !measured:
			state, message = diskFullState, fmt.Sprintf("A write failed at %s UTC because the disk had no room left. How much is free now is not known here. Grow the storage.", at)
		case !failed.IsZero() && vol.Free < diskLittle:
			state, message = diskFullState, fmt.Sprintf("The disk is full: a write failed at %s UTC because it had no room left. Grow the storage.", at)
		case measured && vol.Free < diskNothing:
			state, message = diskFullState, "The disk is full: writes that need more room fail, reads still work. Grow the storage."
		case measured && vol.Free < diskEasesAt && digStr(db.Was, "state") == diskFullState:
			state, message = diskFullState, "The disk was full, and almost nothing is free yet: writes that need more room can fail again. Grow the storage."
		case !failed.IsZero() && state == diskAlmostFull:
			message = fmt.Sprintf("A write failed at %s UTC because the disk had no room left for it. %s Grow the storage before more of them fail.", at, fill)
		}
	}
	d["state"] = state
	if message != "" {
		d["message"] = message
	}
	switch state {
	case diskOK:
		delete(d, "warned")
	case diskAlmostFull, diskFullState:
		d["warned"] = true
	}
	if len(instances) > 0 && !(settling && worst >= limit) { // else most likely still the volume from before the growth
		d["instances"] = instances
		if state != diskUnknown {
			d["used_percent"] = worst
		}
	}
	return d
}

// writeFailed is when PostgreSQL last logged, after since, that a write found no room on the disk: SQLSTATE 53100, its
// disk_full. Zero when it did not, or its log cannot be read. A sort that runs out of room gives it back when
// it fails (pgsql_tmp), so that says nothing about the disk now.
func (s *Service) writeFailed(ctx context.Context, ns, pod string, since time.Time) time.Time {
	ctx, cancel := context.WithTimeout(ctx, diskLogFor)
	defer cancel()
	text, err := s.api.PodLogs(ctx, ns, pod, LogContainerFor(EnginePostgreSQL), followLogTail)
	if err != nil {
		return time.Time{}
	}
	for _, line := range slices.Backward(strings.Split(text, "\n")) {
		stamp, rest, _ := strings.Cut(line, " ")
		if at, err := time.Parse(time.RFC3339, stamp); err == nil && at.After(since) &&
			strings.Contains(rest, `"sql_state_code":"53100"`) && !strings.Contains(rest, "pgsql_tmp") {
			return at
		}
	}
	return time.Time{}
}
