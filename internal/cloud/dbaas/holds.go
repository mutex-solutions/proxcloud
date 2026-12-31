package dbaas

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// holds.go: the actions a database does not take now. Read from the live Application, in the read whose answer the
// change is written over, so nothing the caller read before decides.

// PatchDatabaseAction is PatchDatabaseValues for a customer's action: refused with 409 while the database does not
// take it.
func (s *Service) PatchDatabaseAction(ctx context.Context, dbID, action string, mutate func(values map[string]any) error) error {
	if action == "UPGRADE" || action == "RESTART" {
		_, release, err := s.imageChange(ctx, dbID)
		if err != nil {
			return err
		}
		defer release()
	}
	return s.PatchDatabaseApp(ctx, dbID, func(app map[string]any) error {
		values := appValues(app)
		if values == nil {
			return fmt.Errorf("dbaas: database %s: application carries no values", dbID)
		}
		switch action {
		case "SET_ALLOWED_CIDRS":
			if accessBusy(app) {
				return conflict(notAppliedYet)
			}
			return mutate(values)
		case "RESTART", "RESIZE", "SET_PARAMETERS", "UPGRADE":
			if mariaDBHeld(app) {
				return conflict("This restarts a MariaDB database with several instances, which can lose writes until database chart 0.6.2 or later is fully applied. Ask your platform operator to move the database to it, or wait if that was just done")
			}
		}
		waits := !changeApplied(app)
		if waits && action == "UPGRADE" {
			return conflict(notAppliedYet)
		}
		if action == "UPGRADE" {
			// Applied is not followed: pg_upgrade must not start while an instance still runs the old system image.
			updates, err := s.systemImageUpdates(ctx, app)
			if err != nil {
				return err
			}
			if updates {
				return conflict("The system image of this database is still being updated, or its primary instance is away. Wait until the database is ready, then try again")
			}
		}
		if err := mutate(values); err != nil {
			return err
		}
		// Parameters the operator refuses are never applied, and nothing but this action takes them back.
		if applied := parametersOf(lastApplied(app)); waits && action == "SET_PARAMETERS" && !reflect.DeepEqual(parametersOf(dig(app, "spec", "source")), applied) {
			text, _ := json.Marshal(applied)
			return conflict(notAppliedYet + ". Until then you can only set back the parameters that were applied last: " + string(text))
		}
		return nil
	})
}

// mariaDBBackupChart is the first chart that names a MariaDB's backup object after its schedule and its store.
// TestMariaDBBackupChartIsTheCharts holds it against the chart.
var mariaDBBackupChart = []int{0, 6, 4}

// backupBlockThere is the backup block the cluster has: of the last sync that succeeded, else the stored one; nil
// without backups.
func backupBlockThere(app map[string]any) map[string]any {
	applied, _ := dig(lastApplied(app), "helm", "valuesObject").(map[string]any)
	for _, values := range []map[string]any{applied, appValues(app)} {
		if b, _ := values["backup"].(map[string]any); b["enabled"] == true {
			return b
		}
	}
	return nil
}

// mariaDBSchedule is the backup schedule the cluster has for a MariaDB database. Before mariaDBBackupChart that is the one
// of its backup object, because a database whose schedule was changed right after the create may never have had a sync
// that succeeded; one without the object yet is about to get it with the schedule it has now.
func (s *Service) mariaDBSchedule(ctx context.Context, app map[string]any) (string, error) {
	has := digStr(backupBlockThere(app), "schedule")
	if mariaDBBackupFree(app) {
		return has, nil
	}
	plural, group, version := BackupCRFor(EngineMariaDB)
	objects, err := s.api.ListCRs(ctx, group, version, plural, digStr(app, "spec", "destination", "namespace"), "")
	for _, o := range objects {
		if digStr(o, "metadata", "name") == digStr(app, "metadata", "name")+"-backup" {
			has = digStr(o, "spec", "schedule", "cron")
		}
	}
	return has, err
}

// mariaDBBackupFree reports a database whose backup schedule and store can change: every one that is not a MariaDB with
// backups on a chart before mariaDBBackupChart.
func mariaDBBackupFree(app map[string]any) bool {
	return digStr(appValues(app), "engine") != EngineMariaDB || backupBlockThere(app) == nil ||
		chartAtLeast(digStr(app, "spec", "source", "targetRevision"), mariaDBBackupChart)
}

// mariaDBBackupHeld refuses another schedule or another store on an older chart. mariadb-operator does not let either
// change on the object that chart keeps for good, and a refused change stops every later one of the database. The schedule
// that object has is always taken: that is how a database gets free on which such a change was written before.
func (s *Service) mariaDBBackupHeld(ctx context.Context, app map[string]any, schedule string, store map[string]any) error {
	if mariaDBBackupFree(app) {
		return nil
	}
	has, err := s.mariaDBSchedule(ctx, app)
	if err != nil {
		return err
	}
	if !sameStore(wiredStore(app), store) {
		return mariaDBRefusal(http.StatusConflict, "The backup store of this location has changed, and this database cannot follow before your platform operator moves it to database chart 0.6.4 or later. Until then its backup settings stay as they are, and its backups go to the store it has")
	}
	if has == schedule {
		return nil
	}
	keeps := "with the schedule " + strconv.Quote(has)
	if has == "" {
		keeps = "and no schedule (on demand only)"
	}
	return mariaDBRefusal(http.StatusConflict, "The backup schedule of this database cannot change before your platform operator moves it to database chart 0.6.4 or later. Until then only the retention can, "+keeps)
}

func conflict(msg string) error {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, msg)
}

func appValues(app map[string]any) map[string]any {
	values, _ := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)
	return values
}

// mariaDBSettingsChart is the first chart whose own update restarts a MariaDB of several instances: it brings an image and
// settings in the wave before the grant that haChart changes.
var mariaDBSettingsChart = []int{0, 7, 0}

// mariaDBHeld reports a MariaDB of several instances whose `app` user may still write on a read-only server. While its
// operator moves the primary, such writes land on the old one and are lost. The chart that ends it (haChart) counts once
// a sync with it succeeded, not when it is pinned: the same sync would restart the database before it changes the grant.
// That sync ends only once the proxies are replaced, which closes the connections that still hold the old right
// (mariadb/haproxy-deployment.yaml in the chart). So the health of the database is not asked, neither now nor later: one
// that is down takes the change that repairs it.
func mariaDBHeld(app map[string]any) bool {
	values, applied := appValues(app), lastApplied(app)
	before, _ := dig(applied, "helm", "valuesObject").(map[string]any)
	if digStr(values, "engine") != EngineMariaDB || max(intAt(values, "instances"), intAt(before, "instances")) < 2 {
		return false
	}
	return !chartAtLeast(digStr(app, "spec", "source", "targetRevision"), haChart) || !chartAtLeast(digStr(applied, "targetRevision"), haChart)
}

// mariaDBNotWhole refuses the change that brings a MariaDB of several instances the repair of its replicas together with
// new settings (the move to mariaDBSettingsChart, backups turned on there), while an instance of it is not ready or cannot
// follow the primary: right after an error such a replica still counts as ready. When the new settings reach the
// StatefulSet before the operator has begun the repair, neither ends: the restart waits for that instance, the repair for a
// backup, and the operator takes no backup while a restart is pending. On a local cluster six of 47 such moves did not end.
// The refusal has a reason, so that the Backups tab shows its sentence.
func (s *Service) mariaDBNotWhole(ctx context.Context, app map[string]any) error {
	want := intAt(appValues(app), "instances")
	if digStr(appValues(app), "engine") != EngineMariaDB || want < 2 {
		return nil
	}
	object, err := s.mariaDBObject(ctx, app)
	if err != nil {
		return err
	}
	status, _ := object["status"].(map[string]any)
	ready := intAt(status, "replicas") // the operator writes the ready ones there, and leaves 0 out
	if ready < want {
		return mariaDBUnready(fmt.Sprintf("Only %d of the %d instances of this MariaDB database are ready, and this change restarts them. Wait until all are, or have the platform operator repair the one that is not, then try again", ready, want))
	}
	replicas, _ := dig(status, "replication", "replicas").(map[string]any)
	for name, raw := range replicas {
		if replica, _ := raw.(map[string]any); replicaStopped(replica) {
			return mariaDBUnready(fmt.Sprintf("The instance %s of this MariaDB database cannot follow the primary, and this change restarts the instances. If it has backups, have the platform operator repair the instance, then try again. If not, copy the data with a dump into a new database", name))
		}
	}
	return nil
}

func mariaDBUnready(msg string) error {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, msg).WithDetails(map[string]any{"reason": "mariadb_not_ready"})
}

// replicaStopped reports an error of a replica that waiting does not end. One of the connection (2000 and up) goes when the
// primary answers again.
func replicaStopped(replica map[string]any) bool {
	io := intAt(replica, "lastIOErrno")
	return intAt(replica, "lastSQLErrno") != 0 || io != 0 && io < 2000
}

// mariaDBObject is the MariaDB of the database as its operator sees it, nil when there is none yet.
func (s *Service) mariaDBObject(ctx context.Context, app map[string]any) (map[string]any, error) {
	objects, err := s.api.ListCRs(ctx, "k8s.mariadb.com", "v1alpha1", "mariadbs", digStr(app, "spec", "destination", "namespace"), "")
	for _, o := range objects {
		if digStr(o, "metadata", "name") == digStr(app, "metadata", "name") {
			object, _ := plainJSON(o).(map[string]any)
			return object, err
		}
	}
	return nil, err
}

// repairAfter is the age from which mariadb-operator repairs an error of a replica that is not 1236 (its default for
// replication.replica.recovery.errorDurationThreshold, which the chart leaves alone), and half a minute for clocks that
// differ.
const repairAfter = 5*time.Minute + 30*time.Second

// holdForRepair is called before a change of app, and what it returns after it: a refusal when the change restarts a
// MariaDB, or grows its volumes, between the error of a replica and the start of its repair. mariadb-operator begins that
// at once only when the primary no longer has the log (1236), and five minutes after any other error. A change it gets
// before then waits until that replica is ready, the repair waits for a backup, and the operator takes none while a
// change waits: on a local cluster five of five never ended. Once the repair has begun the operator keeps a change until
// it is over, so nothing is refused then: the change can be the one that repairs the database. But not while a second
// replica has an error that is younger than those five minutes: the repair that runs is over before the operator counts
// that one in, the change starts in between, and the second repair never begins (measured, errors 150 s apart). Nor is
// anything refused while another change waits or runs: the repair cannot begin before that is over, so a refusal would
// last, and a wrong parameter has to go back.
// An error of the connection holds nothing either (replicaStopped). A restart that met the repair all the same is for the platform operator ("A repair that a restart stopped" in docs/managed-dbaas.md).
func (s *Service) holdForRepair(ctx context.Context, app map[string]any) func() error {
	restarts := func() string {
		values := appValues(app)
		raw, _ := json.Marshal([]any{dig(app, "spec", "source", "targetRevision"), values["resources"], values["storage"], values["restartedAt"], dig(values, "mariadb", "parameters"), dig(values, "mariadb", "plugins"), dig(values, "mariadb", "localesPlugin")})
		return string(raw)
	}
	was := restarts()
	return func() error {
		if digStr(appValues(app), "engine") != EngineMariaDB || intAt(appValues(app), "instances") < 2 || restarts() == was {
			return nil
		}
		object, err := s.mariaDBObject(ctx, app)
		if err != nil || dig(object, "spec", "replication", "replica", "recovery", "enabled") != true {
			return err
		}
		begun := false
		conditions, _ := dig(object, "status", "conditions").([]any)
		for _, raw := range conditions {
			if c, _ := raw.(map[string]any); c["status"] == "False" && c["type"] == "Updated" {
				return nil // a change is on its way to the instances
			} else if c["status"] == "False" && c["type"] == "ReplicaRecovered" {
				begun = true
			}
		}
		replicas, _ := dig(object, "status", "replication", "replicas").(map[string]any)
		for name, raw := range replicas {
			replica, _ := raw.(map[string]any)
			since, _ := time.Parse(time.RFC3339, digStr(replica, "lastErrorTransitionTime"))
			if begun && (intAt(replica, "lastIOErrno") == 1236 || time.Since(since) > repairAfter) {
				continue // the repair that runs takes this one along
			}
			if replicaStopped(replica) {
				return conflict(fmt.Sprintf("The instance %s of this MariaDB database cannot follow the primary, and its repair begins by itself about five minutes after the error. This change restarts the instances, and before then it would stop the repair for good. "+
					"Try again in a few minutes. If it is still refused after ten, ask your platform operator", name))
			}
		}
		return nil
	}
}

// lastApplied is the source of the last sync that succeeded, nil when none did.
func lastApplied(app map[string]any) map[string]any {
	history, _ := dig(app, "status", "history").([]any)
	if len(history) == 0 {
		return nil
	}
	last, _ := history[len(history)-1].(map[string]any)
	source, _ := last["source"].(map[string]any)
	return source
}

// changeApplied reports that the cluster got the database as the Application has it now: ArgoCD found it Synced when it
// compared this very source, not the one before the last change, or its last sync was of this source and succeeded (an
// object an operator changes later is OutOfSync, and no change waits for it). CloudNativePG refuses a new image together
// with new parameters when it switches over (primaryUpdateMethod), so one must have reached it before the other is
// written: together they would never be applied. Applied is not healthy: a database that is down takes the change that
// repairs it.
func changeApplied(app map[string]any) bool {
	source := plainJSON(dig(app, "spec", "source"))
	isSource := func(keys ...string) bool {
		return source != nil && reflect.DeepEqual(source, plainJSON(dig(app, keys...)))
	}
	return digStr(app, "status", "sync", "status") == "Synced" && isSource("status", "sync", "comparedTo", "source") ||
		digStr(app, "status", "operationState", "phase") == "Succeeded" && isSource("status", "operationState", "syncResult", "source")
}

// imageWaits reports that a version or a chart was stored, either of which can bring another image, and the cluster has not
// got it yet. That is asked of the CloudNativePG Cluster alone: a sync also waits until the database is healthy, and one
// with a full disk is not. With full, a sync that was tried and failed holds nothing: waiting does not help there, and the
// disk has to grow.
func imageWaits(app map[string]any, full bool) bool {
	image := func(source map[string]any) [3]string {
		values, _ := dig(source, "helm", "valuesObject").(map[string]any)
		return [3]string{digStr(source, "targetRevision"), digStr(values, "engineVersion"), digStr(values, "postgresql", "osBase")}
	}
	source, _ := dig(app, "spec", "source").(map[string]any)
	applied := lastApplied(app)
	if applied == nil || image(applied) == image(source) || changeApplied(app) {
		return false
	}
	now := plainJSON(source)
	if reflect.DeepEqual(now, plainJSON(dig(app, "status", "sync", "comparedTo", "source"))) {
		resources, _ := dig(app, "status", "resources").([]any)
		for _, raw := range resources {
			if r, _ := raw.(map[string]any); digStr(r, "group") == "postgresql.cnpg.io" && digStr(r, "kind") == "Cluster" && digStr(r, "status") == "Synced" {
				return false
			}
		}
	}
	return !full || !syncFailed(app)
}

// syncFailed reports that ArgoCD tried the database as the Application has it now, and could not.
func syncFailed(app map[string]any) bool {
	return slices.Contains([]string{"Failed", "Error"}, digStr(app, "status", "operationState", "phase")) &&
		reflect.DeepEqual(plainJSON(dig(app, "spec", "source")), plainJSON(dig(app, "status", "operationState", "syncResult", "source")))
}

// holdForImage is called before a change of app, and what it returns after it: a refusal when the change moves the limit of
// the log (chartSlotLimit: the storage, a second instance, backups turned on) or the chart while a new image has not
// reached the cluster. See changeApplied for why the two must not arrive together. Not when one instance is left, which
// CloudNativePG restarts without a switchover, and not for MariaDB: one on a chart whose sync failed takes the chart that
// repairs it.
func holdForImage(app map[string]any, full bool) func() error {
	if digStr(appValues(app), "engine") == EngineMariaDB {
		return func() error { return nil }
	}
	parameters := func() [2]string {
		return [2]string{chartSlotLimit(app), digStr(app, "spec", "source", "targetRevision")}
	}
	waits, was := imageWaits(app, full), parameters()
	return func() error {
		if waits && parameters() != was && intAt(appValues(app), "instances") > 1 {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "A new version of this database is not applied yet. Wait until it is, then try again").
				WithDetails(map[string]any{"reason": "version_waits"}) // the Backups tab shows the sentence of a refusal with a reason
		}
		return nil
	}
}

// parametersArrive reports that another chart brings a PostgreSQL parameter to a database of several instances, or another
// value of one, that its Cluster c does not have yet: such a chart must not arrive together with a new image either
// (changeApplied). bump-chart brings them first, and the upgrade of a platform writes them on every Cluster it finds
// (platformlife, shortDatabaseStops). What the database sets itself is there: the caller has asked changeApplied.
func parametersArrive(app, c map[string]any, chart string) bool {
	if intAt(appValues(app), "instances") < 2 {
		return false
	}
	next, _ := plainJSON(app).(map[string]any)
	dig(next, "spec", "source").(map[string]any)["targetRevision"] = chart
	brings := map[string]string{slotLimitParam: chartSlotLimit(next)}
	if chartAtLeast(chart, keepaliveChart) {
		maps.Copy(brings, Keepalive)
	}
	own := parametersOf(dig(app, "spec", "source"))
	for name, value := range brings {
		if value != "" && own[name] == nil && digStr(c, "spec", "postgresql", "parameters", name) != value {
			return true
		}
	}
	return false
}

// parametersOf is the parameters in an Application source, empty when it has none.
func parametersOf(source any) map[string]any {
	src, _ := plainJSON(source).(map[string]any)
	engine := digStr(src, "helm", "valuesObject", "engine")
	params, _ := dig(src, "helm", "valuesObject", ParamBlockFor(engine), "parameters").(map[string]any)
	if params == nil {
		return map[string]any{}
	}
	return params
}

// plainJSON is a copy of v as JSON decodes it, so that two documents compare whatever Go types built them.
func plainJSON(v any) (out any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	_ = json.Unmarshal(raw, &out)
	return out
}
