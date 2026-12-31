package dbaas

import (
	"cmp"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"
	"golang.org/x/mod/semver"
)

// PostgresRuntimeOption is a location's pin for PostgreSQL 18 standard-trixie on amd64.
// Only the SQL version is public. An empty image means the library ships in the base image.
type PostgresRuntimeOption struct {
	SQLVersion string
	Image      string
}

// postgresPackages are the packages that the chart can mount, with the SQL version it was checked with
// (postgresql.extensions in deploy/charts/database-cluster).
var postgresPackages = map[string]string{"postgis": "3.7.1", "pg_cron": "1.6"}

func pinnedImage(image string) bool {
	ref, err := reference.ParseNamed(image)
	pin, pinned := ref.(reference.Digested)
	return err == nil && pinned && pin.Digest().Algorithm() == "sha256"
}

// placesOnAMD64 reports that no node selector of the provider keeps a database off Linux amd64, the only platform of the
// packages.
func (c Config) placesOnAMD64() bool {
	for _, selector := range []map[string]string{c.NodeSelector, c.NamespacePlacement.NodeSelector} {
		arch, os := selector["kubernetes.io/arch"], selector["kubernetes.io/os"]
		if (arch != "" && arch != "amd64") || (os != "" && os != "linux") {
			return false
		}
	}
	return true
}

// ResolvePostgresRuntime reads the operator's database block after catalog and placement decoding.
// A missing or incompatible option takes only that offer off sale, not the database service.
func (c Config) ResolvePostgresRuntime(db map[string]any) map[string]PostgresRuntimeOption {
	runtime, _ := dig(db, "engines", EnginePostgreSQL, "runtime").(map[string]any)
	offer := c.Engines[EnginePostgreSQL]
	if runtime["profile"] != "pg18-standard-trixie-amd64" || offer.Closed || !slices.Contains(offer.Versions, "18") ||
		exactChart(c.ChartVersion) == "" || !chartAtLeast(c.ChartVersion, []int{0, 8, 0}) {
		return nil
	}
	if !c.placesOnAMD64() {
		return nil
	}
	options := map[string]PostgresRuntimeOption{}
	if runtime["pgaudit"] == true {
		options["pgaudit"] = PostgresRuntimeOption{SQLVersion: "18.1"}
	}
	volume, _ := runtime["imageVolume"].(map[string]any)
	if !supportsImageVolume(volume) {
		return options
	}
	for name, version := range postgresPackages {
		image := digStr(runtime, name, "image")
		if pinnedImage(image) && digStr(runtime, name, "sqlVersion") == version {
			options[name] = PostgresRuntimeOption{SQLVersion: version, Image: image}
		}
	}
	return options
}

// The operator supplies the lowest Kubernetes and node runtime versions in the tested pool.
// ImageVolume is on by default from 1.35, but a site may still disable it.
func supportsImageVolume(volume map[string]any) bool {
	kube := "v" + strings.TrimPrefix(digStr(volume, "kubernetesVersion"), "v")
	gate, set := volume["featureGate"]
	if !set {
		gate = semver.Compare(kube, "v1.35.0") >= 0
	}
	if gate != true || semver.Major(kube) != "v1" || semver.Compare(kube, "v1.33.0") < 0 {
		return false
	}
	name, version, _ := strings.Cut(digStr(volume, "containerRuntime"), "://")
	v := "v" + strings.TrimPrefix(version, "v")
	return name == "containerd" && semver.Compare(v, "v2.1.0") >= 0 ||
		name == "cri-o" && semver.Compare(v, "v1.31.0") >= 0
}

// postgresRuntime is what a PostgreSQL database loads beside its image: the statistics, pgAudit and the packages with
// their pins. It comes from the database's own values, never from today's offer. Whether the jobs of pg_cron are paused
// is not part of it: no data needs that.
func postgresRuntime(values map[string]any) map[string]any {
	runtime := map[string]any{}
	if digStr(values, "engine") != EnginePostgreSQL {
		return runtime
	}
	for _, key := range []string{"queryStatistics", "pgaudit"} {
		if dig(values, "postgresql", key) == true {
			runtime[key] = true
		}
	}
	if packages, _ := plainJSON(dig(values, "postgresql", "extensions")).(map[string]any); len(packages) > 0 {
		if cron, _ := packages["pg_cron"].(map[string]any); cron != nil {
			delete(cron, "paused")
		}
		runtime["extensions"] = packages
	}
	return runtime
}

// postgresRuntimeFits reports whether an image and a chart can start a database with this runtime.
func postgresRuntimeFits(runtime map[string]any, major, base, chart string) bool {
	if len(runtime) == 0 {
		return true
	}
	if base != PostgresOSBase || !SupportsQueryStatistics(EnginePostgreSQL, major, chart) ||
		(runtime["pgaudit"] != nil || runtime["extensions"] != nil) && !chartAtLeast(chart, []int{0, 8, 0}) {
		return false
	}
	packages, _ := runtime["extensions"].(map[string]any)
	for name := range packages {
		if version := digStr(packages, name, "sqlVersion"); version == "" || version != postgresPackages[name] || !pinnedImage(digStr(packages, name, "image")) {
			return false
		}
	}
	if database := dig(packages, "pg_cron", "database"); database != nil && database != "" {
		name, _ := database.(string)
		return identRE.MatchString(name) // as in the chart
	}
	return true
}

// runtimeHistoryAnnotation on the Application keeps since when a PostgreSQL database has had which runtime. The values
// know only today's, and a restore to an earlier time needs the one of that time.
const runtimeHistoryAnnotation = "proxcloud.io/postgresql-runtime-history"

// runtimeRecord is what is known of a database's runtime from its creation on. Only a sync of ArgoCD that succeeded
// changes it, never the values alone: they may not have reached the database.
type runtimeRecord struct {
	LastSync   int64          `json:"lastSync"` // the id of the last sync in it, -1 for none
	LastSyncAt time.Time      `json:"lastSyncAt,omitzero"`
	Epochs     []runtimeEpoch `json:"epochs"` // the oldest first
}

type runtimeEpoch struct {
	Since   time.Time      `json:"since,omitzero"` // the first has none: from the creation on
	Runtime map[string]any `json:"runtime,omitzero"`
	Unknown bool           `json:"unknown,omitempty"` // instead of Runtime
}

func (r runtimeRecord) valid() bool {
	if len(r.Epochs) == 0 || r.LastSync < -1 || (r.LastSync == -1) != r.LastSyncAt.IsZero() {
		return false
	}
	for i, epoch := range r.Epochs {
		if (i == 0) != epoch.Since.IsZero() || i > 0 && epoch.Since.Before(r.Epochs[i-1].Since) || epoch.Unknown != (epoch.Runtime == nil) {
			return false
		}
		values := map[string]any{"engine": EnginePostgreSQL, "postgresql": epoch.Runtime}
		if !epoch.Unknown && !reflect.DeepEqual(epoch.Runtime, postgresRuntime(values)) {
			return false // a key or a value that nothing here writes
		}
	}
	return true
}

func (r *runtimeRecord) add(epoch runtimeEpoch) {
	if n := len(r.Epochs); n == 0 || r.Epochs[n-1].Unknown != epoch.Unknown || !reflect.DeepEqual(r.Epochs[n-1].Runtime, epoch.Runtime) {
		r.Epochs = append(r.Epochs, epoch)
	}
}

func (r runtimeRecord) annotation() string {
	raw, _ := json.Marshal(r) // times and values that came from JSON
	return string(raw)
}

// neverMounted reports that a database with this source has not had pgAudit or a package before either: its chart knows
// neither, and a chart never goes back. The query statistics change only through SetPostgresOptions, which notes them here first.
func neverMounted(source map[string]any) bool {
	values, _ := dig(source, "helm", "valuesObject").(map[string]any)
	runtime, chart := postgresRuntime(values), digStr(source, "targetRevision")
	return values != nil && exactChart(chart) != "" && !chartAtLeast(chart, []int{0, 8, 0}) && runtime["pgaudit"] == nil && runtime["extensions"] == nil
}

// runtimeHistory is the record on the Application, continued with the syncs of ArgoCD, which also have a change that an
// operator made on the Application itself. ArgoCD keeps ten: the time of those it has dropped since is unknown. Without
// epochs when there is neither a record nor a sync.
func runtimeHistory(app map[string]any) (runtimeRecord, error) {
	record := runtimeRecord{LastSync: -1}
	unreadable := conflict("The record of this database's PostgreSQL runtime options cannot be read. Ask your platform operator to repair it")
	if raw := digStr(app, "metadata", "annotations", runtimeHistoryAnnotation); raw != "" {
		record = runtimeRecord{}
		if err := json.Unmarshal([]byte(raw), &record); err != nil || !record.valid() {
			return runtimeRecord{}, unreadable
		}
	}
	syncs, _ := dig(app, "status", "history").([]any)
	for _, raw := range syncs {
		sync, _ := raw.(map[string]any)
		number, ok := sync["id"].(float64)
		id := int64(number)
		// A sync ends only once the database is healthy, long after the change reached it.
		at, err := time.Parse(time.RFC3339, cmp.Or(digStr(sync, "deployStartedAt"), digStr(sync, "deployedAt")))
		if !ok || err != nil || id > record.LastSync && at.Before(record.LastSyncAt) {
			return runtimeRecord{}, unreadable
		}
		if id <= record.LastSync && !at.After(record.LastSyncAt) {
			continue
		}
		source, _ := sync["source"].(map[string]any)
		next, n := runtimeEpoch{Since: at, Unknown: true}, len(record.Epochs)
		if values, _ := dig(source, "helm", "valuesObject").(map[string]any); values != nil {
			next.Runtime, next.Unknown = postgresRuntime(values), false
		}
		switch {
		case id == record.LastSync+1, neverMounted(source) && (n == 0 || reflect.DeepEqual(record.Epochs[n-1].Runtime, next.Runtime)):
			if n == 0 {
				next.Since = time.Time{}
			}
		case record.LastSync == -1:
			record.Epochs = []runtimeEpoch{{Unknown: true}}
		default:
			record.add(runtimeEpoch{Since: record.LastSyncAt, Unknown: true})
		}
		record.add(next)
		record.LastSync, record.LastSyncAt = id, at
	}
	// A sync that runs, failed or was ended may have reached the database, and ArgoCD's history never has it.
	operation, _ := dig(app, "status", "operationState").(map[string]any)
	values, _ := dig(operation, "syncResult", "source", "helm", "valuesObject").(map[string]any)
	at, err := time.Parse(time.RFC3339, digStr(operation, "startedAt"))
	if n := len(record.Epochs); n > 0 && values != nil && err == nil && digStr(operation, "phase") != "Succeeded" && !at.Before(record.LastSyncAt) &&
		!reflect.DeepEqual(record.Epochs[n-1].Runtime, postgresRuntime(values)) {
		record.add(runtimeEpoch{Since: at, Unknown: true})
	}
	return record, nil
}

// postgresRuntimeAt is the runtime that the contents of the source need at a time, "" for the end of its log. A package
// was mounted after its change was written and its objects were dropped before it was taken out, so the runtime of that
// time always has the libraries of the contents. Refused when it is not known.
func postgresRuntimeAt(source map[string]any, targetTime string) (map[string]any, error) {
	current := postgresRuntime(appValues(source))
	target, err := time.Parse(time.RFC3339, targetTime)
	if targetTime == "" || err == nil && target.After(time.Now()) {
		return current, nil
	}
	if err != nil {
		return nil, err // Validate has refused it
	}
	record, err := runtimeHistory(source)
	if err != nil {
		return nil, err
	}
	unknown := conflict("restore: it is not known which PostgreSQL packages the source database had at that time, so nothing was created. Restore to another time or to the latest state")
	if len(record.Epochs) == 0 {
		if app, _ := dig(source, "spec", "source").(map[string]any); neverMounted(app) {
			return current, nil
		}
		return nil, unknown
	}
	i := len(record.Epochs) - 1
	for i > 0 && record.Epochs[i].Since.After(target) {
		i--
	}
	epoch := record.Epochs[i]
	if epoch.Unknown || i == len(record.Epochs)-1 && !reflect.DeepEqual(epoch.Runtime, current) { // changed since, nobody knows when
		return nil, unknown
	}
	return epoch.Runtime, nil
}

// recordRuntime writes down on the Application what the syncs of ArgoCD say before it forgets them. A record that cannot
// be read stays as it is: it holds a restore to an earlier time, not the change that is written.
func recordRuntime(app map[string]any) {
	record, err := runtimeHistory(app)
	if err != nil || len(record.Epochs) == 0 || digStr(appValues(app), "engine") != EnginePostgreSQL {
		return
	}
	meta := app["metadata"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	if annotations == nil {
		annotations = map[string]any{}
		meta["annotations"] = annotations
	}
	annotations[runtimeHistoryAnnotation] = record.annotation()
}
