package dbaas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// lateAPI answers a listing with a copy, as a cluster does, and lets a test act between two calls of the sweep.
type lateAPI struct {
	*fakeAPI
	onGetApp, onGetMarker func()
	refuseMarker          error // what a read of a Secret answers
}

func (l *lateAPI) ListSecrets(ctx context.Context, ns, sel string) (out []map[string]any, err error) {
	live, _ := l.fakeAPI.ListSecrets(ctx, ns, sel)
	raw, err := json.Marshal(live)
	if err != nil {
		return nil, err
	}
	return out, json.Unmarshal(raw, &out)
}

func (l *lateAPI) GetApplication(ctx context.Context, ns, name string) (map[string]any, error) {
	if act := l.onGetApp; act != nil {
		l.onGetApp = nil
		act()
	}
	return l.fakeAPI.GetApplication(ctx, ns, name)
}

func (l *lateAPI) GetCore(ctx context.Context, plural, ns, name string) (out map[string]any, err error) {
	if plural == "secrets" && l.refuseMarker != nil {
		return nil, l.refuseMarker
	}
	live, err := l.fakeAPI.GetCore(ctx, plural, ns, name)
	if err != nil || live == nil {
		return nil, err
	}
	raw, err := json.Marshal(live)
	if err != nil {
		return nil, err
	}
	if act := l.onGetMarker; act != nil && plural == "secrets" {
		l.onGetMarker = nil
		act()
	}
	return out, json.Unmarshal(raw, &out)
}

// The backups of a deleted database go once the days it kept them for have passed again, whatever its engine: only when
// the delete was asked for, and again and again until the store has the rule.
func TestDeletedDatabaseBackupsExpire(t *testing.T) {
	type rule struct {
		folders string
		days    int
	}
	setup := func(t *testing.T, engine, version string) (svc *Service, api *lateAPI, spec DatabaseSpec, rules *[]rule, answer *error) {
		cfg := platformRetentionFixture()
		rules, answer = &[]rule{}, new(error)
		cfg.ExpireBackups = func(ctx context.Context, projectID string, folders []string, at time.Time) error {
			if end, ok := ctx.Deadline(); !ok || time.Until(end) > storeWait || projectID != "p1" {
				t.Errorf("project %q, the store has until %v (%t)", projectID, end, ok)
			}
			if *answer == nil {
				*rules = append(*rules, rule{strings.Join(folders, " "), int(time.Until(at).Round(time.Hour).Hours() / 24)})
			}
			return *answer
		}
		api = &lateAPI{fakeAPI: newFakeAPI()}
		svc = NewWithAPI(api, cfg, "test")
		svc.finalizeGrace = 0
		spec = testSpec(engine, version)
		spec.BetaAck = engine == EngineValkey
		if _, err := svc.CreateDatabase(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		return svc, api, spec, rules, answer
	}
	secrets := func(api *lateAPI, id string) (out []string) {
		for k := range api.secrets {
			if name, ok := strings.CutPrefix(k, "pc-db-p1/"+id); ok {
				out = append(out, name)
			}
		}
		return out
	}
	notes := func(api *lateAPI, id string) map[string]any {
		return dig(api.secrets[key("pc-db-p1", MarkerSecretName(id))], "metadata", "annotations").(map[string]any)
	}
	sweep := func(t *testing.T, svc *Service) {
		t.Helper()
		if pending, err := svc.FinalizeOrphans(t.Context(), "p1"); pending != 0 || err != nil {
			t.Fatal(pending, err)
		}
	}

	for engine, tc := range map[string]struct{ version, folder string }{
		EnginePostgreSQL: {"17", "%s/"}, EngineFerretDB: {"2.7", "%s/"}, EngineMariaDB: {"11.8", "proxcloud/%s"}, EngineMySQL: {"8.4", "proxcloud/%s"},
	} {
		t.Run(engine, func(t *testing.T) {
			svc, api, spec, rules, answer := setup(t, engine, tc.version)
			appValues(api.apps[key("argocd", spec.ID)])["backup"].(map[string]any)["retentionDays"] = 3.0
			if err := svc.DeleteDatabase(t.Context(), "p1", spec.ID); err != nil {
				t.Fatal(err)
			}
			*answer = errors.New("connection refused")
			if pending, err := svc.FinalizeOrphans(t.Context(), "p1"); pending != 1 || err == nil {
				t.Fatalf("the store is away: %d pending, %v", pending, err)
			}
			if left := secrets(api, spec.ID); !slices.Equal(left, []string{markerSuffix}) {
				t.Fatalf("the store is away: %q are left, want the marker only", left)
			}
			*answer = nil
			for range 2 { // the second finds nothing to do
				sweep(t, svc)
			}
			if left := secrets(api, spec.ID); len(left) != 0 || !slices.Equal(*rules, []rule{{fmt.Sprintf(tc.folder, spec.ID), 3}}) {
				t.Errorf("left %q, rules %v", left, *rules)
			}
		})
	}
	// The delete comes after the sweep has listed the markers, and is through before the sweep asks for the Application.
	t.Run("deleted during a sweep", func(t *testing.T) {
		svc, api, spec, rules, _ := setup(t, EnginePostgreSQL, "17")
		api.onGetApp = func() {
			if err := svc.DeleteDatabase(t.Context(), "p1", spec.ID); err != nil {
				t.Error(err)
			}
		}
		sweep(t, svc)
		if len(*rules) != 1 || (*rules)[0].days != 7 || len(secrets(api, spec.ID)) != 0 {
			t.Errorf("rules %v, left %q", *rules, secrets(api, spec.ID))
		}
	})
	// The Application was lost, and the customer deletes the database just as a sweep takes its marker away.
	t.Run("asked for while the marker goes", func(t *testing.T) {
		svc, api, spec, rules, _ := setup(t, EnginePostgreSQL, "17")
		delete(api.apps, key("argocd", spec.ID))
		api.onGetMarker = func() {
			if err := svc.DeleteDatabase(t.Context(), "p1", spec.ID); err != nil {
				t.Error(err)
			}
		}
		if pending, err := svc.FinalizeOrphans(t.Context(), "p1"); pending != 1 || err != nil || len(*rules) != 0 {
			t.Fatalf("%d pending, %v, rules %v: want the marker to wait for the next sweep", pending, err, *rules)
		}
		sweep(t, svc)
		if want := []rule{{spec.ID + "/", 30}}; !slices.Equal(*rules, want) { // its days are not known any more
			t.Errorf("rules %v, want %v", *rules, want)
		}
	})
	t.Run("without the days and the engine", func(t *testing.T) { // an old marker, with a note that an operator wrote
		svc, api, spec, rules, _ := setup(t, EnginePostgreSQL, "17")
		if err := svc.DeleteDatabase(t.Context(), "p1", spec.ID); err != nil {
			t.Fatal(err)
		}
		delete(notes(api, spec.ID), AnnotationBackupRetention)
		delete(notes(api, spec.ID), AnnotationEngine)
		sweep(t, svc)
		if want := []rule{{spec.ID + "/ proxcloud/" + spec.ID, 30}}; !slices.Equal(*rules, want) {
			t.Errorf("rules %v, want %v", *rules, want)
		}
	})
	t.Run("gone without a delete", func(t *testing.T) {
		svc, api, spec, rules, _ := setup(t, EnginePostgreSQL, "17")
		delete(api.apps, key("argocd", spec.ID))
		sweep(t, svc)
		if len(*rules) != 0 || len(secrets(api, spec.ID)) != 0 {
			t.Errorf("rules %v, left %q", *rules, secrets(api, spec.ID))
		}
	})
	// A database without backups has nothing in the store, so its delete does not wait for one that is away.
	for name, prepare := range map[string]func(t *testing.T) (*Service, *lateAPI, DatabaseSpec, *error){
		"an engine without backups": func(t *testing.T) (*Service, *lateAPI, DatabaseSpec, *error) {
			svc, api, spec, _, answer := setup(t, EngineValkey, "9")
			return svc, api, spec, answer
		},
		"an engine without backups, its Application lost": func(t *testing.T) (*Service, *lateAPI, DatabaseSpec, *error) {
			svc, api, spec, _, answer := setup(t, EngineValkey, "9")
			delete(api.apps, key("argocd", spec.ID))
			return svc, api, spec, answer
		},
		"backups that were never turned on": func(t *testing.T) (*Service, *lateAPI, DatabaseSpec, *error) {
			svc, api, spec, _, answer := setup(t, EnginePostgreSQL, "17")
			delete(appValues(api.apps[key("argocd", spec.ID)]), "backup")
			return svc, api, spec, answer
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, api, spec, answer := prepare(t)
			*answer = errors.New("the store was asked")
			if err := svc.DeleteDatabase(t.Context(), "p1", spec.ID); err != nil {
				t.Fatal(err)
			}
			sweep(t, svc)
			if left := secrets(api, spec.ID); len(left) != 0 {
				t.Errorf("left %q", left)
			}
		})
	}
}

// The job asks for the rules on every bucket, also after one that failed. A store of the operator's own is left alone, and
// a process that cannot set rules on the platform's says so.
func TestExpireOldBackups(t *testing.T) {
	var asked []string
	cfg := platformRetentionFixture()
	cfg.BackupProjects = func(context.Context) ([]string, error) { return []string{"p1", "p2", "p3"}, nil }
	cfg.ExpireBackups = func(_ context.Context, projectID string, folders []string, _ time.Time) error {
		asked = append(asked, projectID+strings.Join(folders, ""))
		if projectID == "p2" {
			return errors.New("refused")
		}
		return nil
	}
	err := NewWithAPI(newFakeAPI(), cfg, "test").ExpireOldBackups(t.Context())
	if slices.Sort(asked); err == nil || !strings.Contains(err.Error(), "p2") || !slices.Equal(asked, []string{"p1", "p2", "p3"}) {
		t.Errorf("asked for %q, %v", asked, err)
	}
	if err := NewWithAPI(newFakeAPI(), testConfig(), "test").ExpireOldBackups(t.Context()); err != nil {
		t.Error(err)
	}
	if err := NewWithAPI(newFakeAPI(), platformRetentionFixture(), "test").ExpireOldBackups(t.Context()); err == nil {
		t.Error("nothing was set on the platform's store, without a word")
	}
}

// With a store so slow that a run gets to 24 of 30 buckets only, every one has its turn, and a run ends with its time.
func TestExpireOldBackupsReachesEveryBucket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, had := platformRetentionFixture(), map[string]bool{}
		cfg.BackupProjects = func(context.Context) (all []string, _ error) {
			for i := range 30 {
				all = append(all, fmt.Sprintf("p%02d", i))
			}
			return all, nil
		}
		late := 0
		cfg.ExpireBackups = func(ctx context.Context, projectID string, _ []string, _ time.Time) error {
			if ctx.Err() != nil {
				late++
			}
			select {
			case <-time.After(4900 * time.Millisecond):
				had[projectID] = true
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		runs := 0
		for ; len(had) < 30 && runs < 200; runs++ { // a bucket is left out of all of them once in 10 to the 138
			began := time.Now()
			// A service of its own for each run, as the job builds it.
			if err := NewWithAPI(newFakeAPI(), cfg, "test").ExpireOldBackups(t.Context()); err == nil || time.Since(began) > 2*time.Minute {
				t.Fatalf("a run of %s that left buckets out: %v", time.Since(began), err)
			}
		}
		if len(had) != 30 || late != 0 {
			t.Errorf("%d of 30 buckets after %d runs, %d requests after the time was up", len(had), runs, late)
		}
	})
}

// Where the chart lets each engine write on the platform's own store, and so what the rule for a deleted database takes.
func TestChartBackupFolders(t *testing.T) {
	for engine, version := range map[string]string{EnginePostgreSQL: "17", EngineFerretDB: "2.7", EngineMariaDB: "11.8", EngineMySQL: "8.4"} {
		cfg := platformRetentionFixture()
		spec := testSpec(engine, version)
		spec.Replicas = 3
		bucket, found := cfg.Backup.BucketFor(spec.ProjectID), 0
		for _, doc := range renderChart(t, BuildValues(cfg, spec)) {
			folder := ""
			switch doc["kind"] {
			case "ObjectStore":
				folder = strings.TrimPrefix(digStr(doc, "spec", "configuration", "destinationPath"), "s3://"+bucket+"/")
			case "PhysicalBackup", "PointInTimeRecovery":
				folder = digStr(doc, "spec", "storage", "s3", "prefix")
			case "PerconaServerMySQL":
				folder = digStr(doc, "spec", "backup", "storages", "proxcloud", "s3", "prefix")
			default:
				continue
			}
			found++
			if !strings.HasPrefix(folder+"/", backupFolders(engine, spec.ID)[0]) {
				t.Errorf("%s: %v writes to %q, which no rule takes", engine, doc["kind"], folder)
			}
		}
		if found == 0 {
			t.Errorf("%s: no object with a backup folder", engine)
		}
	}
}
