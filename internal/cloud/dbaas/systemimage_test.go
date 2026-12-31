package dbaas

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

const superuserSecret = "s3cret-of-the-superuser"

// oldDatabase is a healthy database of three instances made on chart 0.5.3, with a parameter, on a provider that pins
// 0.6.2, and a check that finds nothing.
func oldDatabase(t *testing.T) (*Service, *fakeAPI, map[string]any, DatabaseSpec) {
	t.Helper()
	api, was, spec := newFakeAPI(), postgresTestConfig("0.5.3"), testSpec(EnginePostgreSQL, "17")
	spec.Replicas = 3
	values := BuildValues(was, spec)
	values["postgresql"] = map[string]any{"parameters": map[string]any{"max_connections": "200"}}
	applyLive(t, api, BuildApplication(was, spec, "svc", "", values))
	markApplied(api, spec.ID)
	app := api.apps[key("argocd", spec.ID)]
	app["status"].(map[string]any)["health"] = map[string]any{"status": "Healthy"}

	ns := NamespaceFor(spec.ProjectID)
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, k.Public(), k)
	if err != nil {
		t.Fatal(err)
	}
	api.secretData[key(ns, spec.ID+"-ca")] = map[string][]byte{"ca.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
	api.secretData[key(ns, spec.ID+"-superuser")] = map[string][]byte{"username": []byte("postgres"), "password": []byte(superuserSecret)}
	api.services[key(ns, spec.ID+"-lb")] = map[string]any{"status": map[string]any{"loadBalancer": map[string]any{"ingress": []any{map[string]any{"ip": "127.0.0.1"}}}}}
	api.crs["clusters"] = map[string]map[string]any{key(ns, spec.ID): {"metadata": map[string]any{"name": spec.ID},
		"spec":   map[string]any{"instances": 3.0, "postgresql": map[string]any{"parameters": map[string]any{"max_connections": "200"}}},
		"status": map[string]any{"phase": "Cluster in healthy state", "readyInstances": 3.0}}}
	api.ops = nil

	s := NewWithAPI(api, postgresTestConfig("0.6.2"), "svc")
	s.textOrder = func(_ context.Context, conn ConnInfo, _ *x509.CertPool, serverName, version string) (imageCheck, time.Time, error) {
		if conn.Password != superuserSecret || conn.Host != "127.0.0.1" || serverName != spec.ID+"-rw" || version != "17" {
			t.Errorf("the check got %s@%s, %s, %s", conn.Username, conn.Host, serverName, version)
		}
		return imageCheck{}, time.Date(2026, 12, 1, 10, 0, 1, 0, time.UTC), nil
	}
	return s, api, app, spec
}

// instancePod is one instance as CloudNativePG labels it; pulled false is an image the node cannot download.
func instancePod(api *fakeAPI, spec DatabaseSpec, name, role, image string, pulled bool) {
	status := map[string]any{"name": "postgres", "imageID": "sha256:1", "state": map[string]any{"running": map[string]any{}}}
	if !pulled {
		status = map[string]any{"name": "postgres", "state": map[string]any{"waiting": map[string]any{"reason": "ImagePullBackOff"}}}
	}
	ns := NamespaceFor(spec.ProjectID)
	api.pods[key(ns, name)] = map[string]any{
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": map[string]any{
			"cnpg.io/cluster": spec.ID, "cnpg.io/podRole": "instance", "cnpg.io/instanceRole": role}},
		"spec":   map[string]any{"containers": []any{map[string]any{"name": "postgres", "image": image}}},
		"status": map[string]any{"containerStatuses": []any{status}},
	}
}

func TestUpdateSystemImage(t *testing.T) {
	s, api, _, spec := oldDatabase(t)
	ctx, ns := t.Context(), NamespaceFor(spec.ProjectID)
	row := func() map[string]any {
		t.Helper()
		rows, err := s.SyncProvider("r", spec.ProjectID).List(ctx)
		if err != nil || len(rows) != 1 {
			t.Fatalf("%d rows, %v", len(rows), err)
		}
		return rows[0].Data["database"].(map[string]any)
	}
	if d := row(); d["system_image_update"] != true || !strings.Contains(digStr(d, "notice"), "Use Update system image") {
		t.Errorf("before: %v, %v", d["system_image_update"], d["notice"])
	}
	if err := s.UpdateSystemImage(ctx, spec.ProjectID, spec.ID); err != nil {
		t.Fatal(err)
	}
	if want := []string{"app:" + spec.ID}; !reflect.DeepEqual(api.ops, want) {
		t.Fatalf("wrote %v, want %v", api.ops, want)
	}
	app := api.apps[key("argocd", spec.ID)]
	cluster, _ := postgresCluster(t, appValues(app))
	if got := digStr(cluster, "spec", "imageName"); got != newPostgresImages["17"] {
		t.Errorf("imageName = %q", got)
	}
	if digStr(cluster, "spec", "postgresql", "parameters", "max_connections") != "200" || digStr(app, "spec", "source", "targetRevision") != "0.6.2" ||
		digStr(app, "metadata", "annotations", osBaseSinceAnnotation) != "2026-12-01T10:00:01Z" || digStr(app, "metadata", "annotations", backupPolicyAnnotation) == "" {
		t.Errorf("application = %v", app)
	}

	// A second click, or the other API replica.
	if err := s.UpdateSystemImage(ctx, spec.ProjectID, spec.ID); !isConflict(err) || !strings.Contains(err.Error(), "already has the newer system image") || len(api.ops) != 1 {
		t.Errorf("second: %v, wrote %v", err, api.ops)
	}

	// Within the hour after the look a database without a primary is one that is updated.
	since := func(t time.Time) {
		dig(app, "metadata", "annotations").(map[string]any)[osBaseSinceAnnotation] = t.UTC().Format(time.RFC3339)
	}
	since(time.Now())
	if d := row(); d["system_image_updating"] != true {
		t.Errorf("no pod right after the update: %v", d)
	}
	since(time.Date(2026, 12, 1, 10, 0, 1, 0, time.UTC))

	// Until the primary runs the new image and nobody the old one, the row says so, no major upgrade starts, and only a
	// restore to a time before the look is taken, on the old image.
	upgrade := func() error {
		return s.PatchDatabaseAction(ctx, spec.ID, "UPGRADE", func(map[string]any) error { return errAutoscaleNoop })
	}
	base := func(target string) (string, error) {
		from, err := s.restoreSourceSettings(ctx, RestoreSource{SourceID: spec.ID, TargetTime: target}, imageRebuild{})
		if err == nil && from.MaxConnections != "200" {
			t.Errorf("restore to %q: max_connections %q", target, from.MaxConnections)
		}
		return from.OSBase, err
	}
	markApplied(api, spec.ID)
	oldImage, newImage := frozenPostgresImages["17"], newPostgresImages["17"]
	for _, tc := range []struct {
		name              string
		pods              func()
		updating, restore bool
		away              bool // no primary runs, for another reason
	}{
		{"nothing moved", func() {
			instancePod(api, spec, spec.ID+"-1", "primary", oldImage, true)
			instancePod(api, spec, spec.ID+"-2", "replica", oldImage, true)
		}, true, false, false},
		{"a replica cannot pull", func() { instancePod(api, spec, spec.ID+"-2", "replica", newImage, false) }, true, false, false},
		{"the replica took over", func() {
			instancePod(api, spec, spec.ID+"-1", "replica", oldImage, true)
			instancePod(api, spec, spec.ID+"-2", "primary", newImage, true)
		}, true, false, false},
		{"done", func() { instancePod(api, spec, spec.ID+"-1", "replica", newImage, true) }, false, true, false},
		{"one instance that cannot pull", func() {
			delete(api.pods, key(ns, spec.ID+"-1"))
			instancePod(api, spec, spec.ID+"-2", "primary", newImage, false)
		}, true, true, false},
		{"away weeks later", func() { delete(api.pods, key(ns, spec.ID+"-2")) }, false, true, true},
	} {
		tc.pods()
		d := row()
		if (d["system_image_updating"] == true) != tc.updating || (digStr(d, "notice") == systemImageUpdating) != tc.updating || d["system_image_update"] != nil {
			t.Errorf("%s: row %v, %v", tc.name, d["system_image_updating"], d["notice"])
		}
		if err := upgrade(); isConflict(err) != (tc.updating || tc.away) || !isConflict(err) && !errors.Is(err, errAutoscaleNoop) {
			t.Errorf("%s: upgrade: %v", tc.name, err)
		}
		if got, err := base("2026-12-01T10:00:00Z"); got != "" || err != nil {
			t.Errorf("%s: restore to before: %q, %v", tc.name, got, err)
		}
		for _, target := range []string{"", "2026-12-01T10:00:01Z"} {
			if got, err := base(target); (err == nil) != tc.restore || tc.restore && got != PostgresOSBase || !tc.restore && !isConflict(err) {
				t.Errorf("%s: restore to %q: %q, %v", tc.name, target, got, err)
			}
		}
	}
}

// Every refusal leaves the database as it was.
func TestUpdateSystemImageRefuses(t *testing.T) {
	values := func(app map[string]any) map[string]any { return appValues(app) }
	backup := func(phase string, age time.Duration) func(*Service, *fakeAPI, map[string]any, DatabaseSpec) {
		return func(_ *Service, api *fakeAPI, _ map[string]any, spec DatabaseSpec) {
			obj := map[string]any{"metadata": map[string]any{"name": spec.ID + "-x", "namespace": NamespaceFor(spec.ProjectID),
				"creationTimestamp": time.Now().UTC().Add(-age).Format(time.RFC3339)}, "status": map[string]any{"phase": phase}}
			_ = api.ApplyCR(t.Context(), "", "", "backups", obj)
			api.ops = nil
		}
	}
	check := func(found []string, err error) func(*Service, *fakeAPI, map[string]any, DatabaseSpec) {
		return func(s *Service, _ *fakeAPI, _ map[string]any, _ DatabaseSpec) {
			s.textOrder = func(context.Context, ConnInfo, *x509.CertPool, string, string) (imageCheck, time.Time, error) {
				return imageCheck{blockers: found}, time.Now(), err
			}
		}
	}
	both := func(app map[string]any, f func(source map[string]any)) { // the Application and what is applied
		f(dig(app, "spec", "source").(map[string]any))
		f(dig(app, "status", "sync", "comparedTo", "source").(map[string]any))
	}
	status := func(field string, value any) func(*Service, *fakeAPI, map[string]any, DatabaseSpec) { // of the Cluster, which ArgoCD has not seen yet
		return func(_ *Service, api *fakeAPI, _ map[string]any, spec DatabaseSpec) {
			api.crs["clusters"][key(NamespaceFor(spec.ProjectID), spec.ID)]["status"].(map[string]any)[field] = value
		}
	}
	many := make([]string, 25)
	for i := range many {
		many[i] = "index i"
	}
	for name, tc := range map[string]struct {
		change func(*Service, *fakeAPI, map[string]any, DatabaseSpec)
		want   string // "" = taken
	}{
		"clean":              {func(*Service, *fakeAPI, map[string]any, DatabaseSpec) {}, ""},
		"found":              {check([]string{"index public.i (collation en-x-icu) in app"}, nil), "index public.i (collation en-x-icu) in app. Drop"},
		"found many":         {check(many, nil), "; and more"},
		"no look":            {check(nil, errors.New("query failed")), "could not look into this database"},
		"connection timeout": {check(nil, errConnectTimeout), unreachableDatabase},
		"another major":      {check(nil, errOtherMajor), "not applied yet"},
		"no CA": {func(_ *Service, api *fakeAPI, _ map[string]any, spec DatabaseSpec) {
			delete(api.secretData, key(NamespaceFor(spec.ProjectID), spec.ID+"-ca"))
		}, "could not look into"},
		"no address": {func(_ *Service, api *fakeAPI, _ map[string]any, _ DatabaseSpec) { api.services = nil }, "could not look into"},
		"not ready": {func(_ *Service, _ *fakeAPI, app map[string]any, _ DatabaseSpec) {
			app["status"].(map[string]any)["health"] = map[string]any{"status": "Degraded"}
		}, "only while the database is ready"},
		"disk full": {func(s *Service, api *fakeAPI, app map[string]any, spec DatabaseSpec) {
			app["status"].(map[string]any)["health"] = map[string]any{"status": "Progressing"}
			status("phase", phaseDiskFull)(s, api, app, spec)
		}, "Grow the storage first"},
		"disk full, and a size waits": {func(s *Service, api *fakeAPI, app map[string]any, spec DatabaseSpec) {
			values(app)["storage"].(map[string]any)["sizeGi"] = 40
			status("phase", phaseDiskFull)(s, api, app, spec)
		}, "Grow the storage first"},
		"disk full meanwhile": {func(s *Service, api *fakeAPI, app map[string]any, spec DatabaseSpec) {
			s.textOrder = func(context.Context, ConnInfo, *x509.CertPool, string, string) (imageCheck, time.Time, error) {
				status("phase", phaseDiskFull)(s, api, app, spec)
				return imageCheck{}, time.Now(), nil
			}
		}, "Grow the storage first"},
		"is restored":       {status("phase", "Setting up primary"), "only while the database is ready"},
		"is scaled":         {status("phase", "Creating a new replica"), "only while the database is ready"},
		"is upgraded":       {status("phase", "Upgrading Postgres major version"), "only while the database is ready"},
		"an instance away":  {status("readyInstances", 2.0), "only while the database is ready"},
		"no Cluster":        {func(_ *Service, api *fakeAPI, _ map[string]any, _ DatabaseSpec) { delete(api.crs, "clusters") }, "only while the database is ready"},
		"a scale-out waits": {func(_ *Service, _ *fakeAPI, app map[string]any, _ DatabaseSpec) { values(app)["instances"] = 5 }, "not applied yet"},
		"mariadb": {func(_ *Service, _ *fakeAPI, app map[string]any, _ DatabaseSpec) {
			values(app)["engine"] = EngineMariaDB
		}, "no newer system image"},
		"a change waits": {func(_ *Service, _ *fakeAPI, app map[string]any, _ DatabaseSpec) { values(app)["restartedAt"] = "x" }, "not applied yet"},
		"14":             {func(_ *Service, _ *fakeAPI, app map[string]any, _ DatabaseSpec) { values(app)["engineVersion"] = "14" }, "out of support"},
		"another engine": {func(_ *Service, _ *fakeAPI, app map[string]any, _ DatabaseSpec) {
			values(app)["engine"] = EngineFerretDB
		}, "no newer system image"},
		"old provider chart":   {func(s *Service, _ *fakeAPI, _ map[string]any, _ DatabaseSpec) { s.cfg.ChartVersion = "0.5.3" }, "no newer system image"},
		"own store, old chart": {func(s *Service, _ *fakeAPI, _ map[string]any, _ DatabaseSpec) { s.cfg.Backup.PlatformManaged = false }, "current chart first"},
		"unreadable pin": {func(_ *Service, _ *fakeAPI, app map[string]any, _ DatabaseSpec) {
			both(app, func(source map[string]any) { source["targetRevision"] = "v0.5.3" })
		}, "current chart first"},
		"backup runs":       {backup("running", time.Minute), "is not complete"},
		"backup just made":  {backup("", time.Minute), "is not complete"},
		"backup complete":   {backup("completed", time.Minute), ""},
		"backup left there": {backup("pending", 25*time.Hour), ""},
		"changed meanwhile": {func(s *Service, _ *fakeAPI, app map[string]any, _ DatabaseSpec) {
			s.textOrder = func(context.Context, ConnInfo, *x509.CertPool, string, string) (imageCheck, time.Time, error) {
				both(app, func(source map[string]any) {
					dig(source, "helm", "valuesObject").(map[string]any)["engineVersion"] = "18"
				})
				return imageCheck{}, time.Now(), nil
			}
		}, "changed while"},
		"made again meanwhile": {func(s *Service, _ *fakeAPI, app map[string]any, _ DatabaseSpec) {
			s.textOrder = func(context.Context, ConnInfo, *x509.CertPool, string, string) (imageCheck, time.Time, error) {
				app["metadata"].(map[string]any)["uid"] = "another"
				return imageCheck{}, time.Now(), nil
			}
		}, "changed while"},
	} {
		s, api, app, spec := oldDatabase(t)
		tc.change(s, api, app, spec)
		err := s.UpdateSystemImage(t.Context(), spec.ProjectID, spec.ID)
		if tc.want == "" {
			if err != nil || len(api.ops) != 1 {
				t.Errorf("%s: %v, wrote %v", name, err, api.ops)
			}
			continue
		}
		if !isConflict(err) || !strings.Contains(err.Error(), tc.want) || len(api.ops) != 0 {
			t.Errorf("%s: %v, wrote %v, want %q", name, err, api.ops, tc.want)
		}
		if digStr(values(app), "postgresql", "osBase") != "" || digStr(app, "metadata", "annotations", osBaseSinceAnnotation) != "" {
			t.Errorf("%s: the Application was changed", name)
		}
	}
}

// CloudNativePG refuses a new image together with new parameters where a replica takes over, and charts 0.6.3 and 0.6.4
// bring some. So they come along only when the Cluster has them already, and the chart in this tree says which.
func TestSystemImageBringsNoParameters(t *testing.T) {
	keepalive := map[string]any{"tcp_keepalives_idle": "60", "tcp_keepalives_interval": "10", "tcp_keepalives_count": "3"}
	with := func(limit string) map[string]any {
		out := maps.Clone(keepalive)
		out[slotLimitParam] = limit
		return out
	}
	limit := SlotWALLimit(fmt.Sprintf("%dGi", testSpec(EnginePostgreSQL, "17").StorageGiB))
	for name, tc := range map[string]struct {
		chart     string
		instances int
		live      map[string]any
		own       string // a keepalive the customer set
		want      string // the chart it has then, "" = refused
	}{
		"nothing is there":                {"0.5.3", 3, nil, "", ""},
		"the platform upgrade wrote them": {"0.5.3", 3, with(limit), "", "0.6.4"},
		"no limit":                        {"0.5.3", 3, keepalive, "", ""},
		"the limit of another size":       {"0.5.3", 3, with("77MB"), "", ""},
		"its own keepalive":               {"0.5.3", 3, with(limit), "300", "0.6.4"},
		"one instance":                    {"0.5.3", 1, nil, "", "0.6.4"},
		"a chart that has the image":      {"0.6.2", 3, nil, "", "0.6.2"},
		"that chart, and all is there":    {"0.6.2", 3, with(limit), "", "0.6.4"},
	} {
		s, api, app, spec := oldDatabase(t)
		s.cfg.ChartVersion = "0.6.4"
		c := api.crs["clusters"][key(NamespaceFor(spec.ProjectID), spec.ID)]
		live := dig(c, "spec", "postgresql", "parameters").(map[string]any)
		maps.Copy(live, tc.live)
		c["status"].(map[string]any)["readyInstances"] = float64(tc.instances)
		dig(app, "spec", "source").(map[string]any)["targetRevision"] = tc.chart
		appValues(app)["instances"] = tc.instances
		if tc.own != "" {
			live["tcp_keepalives_idle"] = tc.own
			dig(appValues(app), "postgresql", "parameters").(map[string]any)["tcp_keepalives_idle"] = tc.own
		}
		health := app["status"].(map[string]any)["health"]
		markApplied(api, spec.ID)
		app["status"].(map[string]any)["health"] = health

		err := s.UpdateSystemImage(t.Context(), spec.ProjectID, spec.ID)
		app = api.apps[key("argocd", spec.ID)]
		if tc.want == "" {
			if !isConflict(err) || !strings.Contains(err.Error(), "current chart first") || len(api.ops) != 0 {
				t.Errorf("%s: %v, wrote %v", name, err, api.ops)
			}
			continue
		}
		if got := digStr(app, "spec", "source", "targetRevision"); err != nil || got != tc.want || postgresOSBase(app) != PostgresOSBase {
			t.Errorf("%s: %v, chart %s, want %s", name, err, got, tc.want)
		}
		if tc.want != "0.6.4" && tc.instances > 1 {
			// The image went alone because the chart brings a parameter: a bump must not send it after the image either.
			if err := s.SetChartVersion(t.Context(), spec.ID, "0.6.4"); !isConflict(err) || !strings.Contains(err.Error(), "not applied yet") {
				t.Errorf("%s: the chart before the image is there: %v", name, err)
			}
		}
		if tc.want != "0.6.4" || tc.instances == 1 {
			continue
		}
		cluster, _ := postgresCluster(t, appValues(app))
		if got := dig(cluster, "spec", "postgresql", "parameters"); !reflect.DeepEqual(got, any(live)) {
			t.Errorf("%s: the chart renders %v over %v", name, got, live)
		}
		// Until the cluster has the image, nothing that moves a parameter follows it (holdForImage).
		if err := s.ResizeStorage(t.Context(), spec.ProjectID, spec.ID, 400); !isConflict(err) || !strings.Contains(err.Error(), "not applied yet") {
			t.Errorf("%s: a larger disk before the image is there: %v", name, err)
		}
	}
}

// Neither the answer nor the log has the password, or what the customer's server says.
func TestSystemImageCheckKeepsThePassword(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)
	for name, check := range map[string]textOrderCheck{
		"nobody listens": func(ctx context.Context, conn ConnInfo, roots *x509.CertPool, serverName, version string) (imageCheck, time.Time, error) {
			conn.Port = 1
			return pgTextOrder(ctx, conn, roots, serverName, version)
		},
		"the server refuses": func(_ context.Context, conn ConnInfo, _ *x509.CertPool, _, _ string) (imageCheck, time.Time, error) {
			return imageCheck{}, time.Time{}, &pgconn.PgError{Code: "28P01", Message: "you sent " + conn.Password}
		},
	} {
		s, _, _, spec := oldDatabase(t)
		s.textOrder = check
		log.Reset()
		err := s.UpdateSystemImage(t.Context(), spec.ProjectID, spec.ID)
		if !isConflict(err) || log.Len() == 0 || strings.Contains(err.Error()+log.String(), superuserSecret) {
			t.Errorf("%s: answer %v, log %s", name, err, log.String())
		}
	}
}

// Every change names the object and the revision it was read at, also without the platform's backup store: one that read
// the Application before the image was updated would put the old image back.
func TestStaleChangeIsRefusedWithoutAStore(t *testing.T) {
	api, cfg, spec := newFakeAPI(), testConfig(), testSpec(EnginePostgreSQL, "17")
	applyLive(t, api, BuildApplication(cfg, spec, "svc", "", BuildValues(cfg, spec)))
	stale := &staleAPI{fakeAPI: api}
	err := NewWithAPI(stale, cfg, "svc").PatchDatabaseValues(t.Context(), spec.ID, func(v map[string]any) error { v["restartedAt"] = "x"; return nil })
	if !isConflict(err) || digStr(stale.applied, "metadata", "resourceVersion") != "opaque-rv" || digStr(stale.applied, "metadata", "uid") != "fixture-id" {
		t.Errorf("%v with %v", err, stale.applied["metadata"])
	}
}

type staleAPI struct {
	*fakeAPI
	applied map[string]any
}

func (f *staleAPI) MergePatchCR(_ context.Context, _, _, _, _, _ string, patch map[string]any) (map[string]any, error) {
	f.applied = patch
	return nil, &kamajik8s.APIError{Status: 409, Message: "the object has been modified"}
}

func TestImageRebuildConsent(t *testing.T) {
	a := IndexName{Database: "one", Name: `"odd.schema"."search"`}
	b := IndexName{Database: "two", Name: a.Name}
	check := imageCheck{indexes: []imageIndex{{indexPreview: indexPreview{IndexName: a}}, {indexPreview: indexPreview{IndexName: b}}}}
	if err := check.refusal([]IndexName{b, a}); err != nil {
		t.Fatal(err)
	}
	for _, names := range [][]IndexName{nil, {a}, {a, a}, {a, b, b}, {b, {Database: "one", Name: "search"}}} {
		if err := check.refusal(names); !isConflict(err) {
			t.Errorf("approved %v: %v", names, err)
		}
	}
	if err := (imageCheck{}).refusal([]IndexName{a}); !isConflict(err) {
		t.Errorf("stale consent on a clean database: %v", err)
	}
	check.blockers = []string{"unique index"}
	if err := check.refusal([]IndexName{a, b}); !isConflict(err) || !strings.Contains(err.Error(), "unique index") {
		t.Errorf("mixed blockers: %v", err)
	}
}

func TestImageRebuildOwes(t *testing.T) {
	name := func(n string) imageIndex {
		return imageIndex{indexPreview: indexPreview{IndexName: IndexName{"app", n}}}
	}
	built, failing, gone, out := name("built"), name("failing"), name("gone"), name("out")
	built.Done, built.Image = true, "new"
	failing.Failure, out.Failure = "the disk is full", "the disk is full"
	gone.failed(errTableGone)
	r := imageRebuild{UID: "u", Phase: "create", Indexes: []imageIndex{built, failing, gone, out}, LeftOut: []IndexName{out.IndexName}}
	if built.pending() || !failing.pending() || gone.pending() {
		t.Error("only the failed build should still be pending")
	}
	names := func(list []imageIndex) (n string) {
		for _, ix := range list {
			n += ix.Name + " "
		}
		return n
	}
	if got := names(r.missing()); got != "failing gone " {
		t.Errorf("missing: %s", got)
	}
	// The SQL is there also for one that was dropped and waits for the image, and at the end only for what could not come back.
	waits, there := name("waits"), name("there")
	waits.Dropped = true
	all := imageRebuild{Indexes: []imageIndex{built, failing, gone, out, waits, there}, LeftOut: r.LeftOut}
	if got := names(all.absent()); got != "failing gone waits " {
		t.Errorf("absent: %s", got)
	}
	for i := range all.Indexes {
		all.Indexes[i].Definition = "SQL"
	}
	all.forget()
	for _, ix := range all.Indexes {
		if (ix.Definition != "") != (ix.Name == "gone") {
			t.Errorf("%s keeps %q", ix.Name, ix.Definition)
		}
	}
	// The next update takes over what is still owed, unless its own look found it.
	for _, tc := range []struct {
		uid, phase string
		found      []imageIndex
		owed, gone string
	}{{"u", "create", nil, "failing ", "gone "}, {"u", "create", []imageIndex{failing, gone}, "", ""}, {"u", "done", nil, "", "gone "}, {"other", "create", nil, "", ""}} {
		r.Phase = tc.phase
		if owed, gone := r.owed(tc.uid, tc.found); names(owed) != tc.owed || names(gone) != tc.gone {
			t.Errorf("%+v: owed %q, gone %q", tc, names(owed), names(gone))
		}
	}
	r.Switched = time.Now()
	for phase, holds := range map[string]bool{"": false, "drop": true, "switch": true, "wait": true, "create": false, "done": false} {
		if r.Phase = phase; r.imagePart() != holds {
			t.Errorf("%q holds: %t", phase, !holds)
		}
	}
}

func TestImageRebuildAllInstances(t *testing.T) {
	_, api, app, spec := oldDatabase(t)
	appValues(app)["instances"] = 2
	image := frozenPostgresImages["17"]
	instancePod(api, spec, "one", "primary", image, true)
	check := func(want bool) {
		t.Helper()
		pods, _ := api.ListPods(t.Context(), NamespaceFor(spec.ProjectID), "")
		if _, _, all := systemImageState(app, pods); all != want {
			t.Fatalf("all = %t: %v", all, pods)
		}
	}
	check(false) // missing replica
	instancePod(api, spec, "two", "replica", image, false)
	check(false) // still pulling
	instancePod(api, spec, "two", "replica", newPostgresImages["17"], true)
	check(false) // still rolling back
	instancePod(api, spec, "two", "replica", image, true)
	check(true)
	status := dig(api.pods[key(NamespaceFor(spec.ProjectID), "two")], "status", "containerStatuses").([]any)[0].(map[string]any)
	status["imageID"] = "sha256:2"
	check(false) // same tag, different contents
	status["imageID"] = "sha256:1"
	status["image"] = newPostgresImages["17"]
	check(false) // the spec has changed but the running container has not
	status["image"] = image
	delete(status, "state")
	check(false) // pulled but not running
}

func TestSystemImageHoldsWhileOldImageStillRuns(t *testing.T) {
	for _, role := range []string{"primary", "replica"} {
		t.Run(role, func(t *testing.T) {
			s, api, _, spec := oldDatabase(t)
			ctx, ns := t.Context(), NamespaceFor(spec.ProjectID)
			if err := s.UpdateSystemImage(ctx, spec.ProjectID, spec.ID); err != nil {
				t.Fatal(err)
			}
			markApplied(api, spec.ID)
			app := api.apps[key("argocd", spec.ID)]
			app["status"].(map[string]any)["health"] = map[string]any{"status": "Healthy"}
			newImage := newPostgresImages["17"]
			instancePod(api, spec, "primary", "primary", newImage, true)
			instancePod(api, spec, "replica", "replica", newImage, true)
			statuses := dig(api.pods[key(ns, role)], "status", "containerStatuses").([]any)
			status := statuses[0].(map[string]any)
			status["image"] = frozenPostgresImages["17"] // container is still running the old image under the new pod spec
			status["imageID"] = "sha256:old"

			upgrade := func() error {
				return s.PatchDatabaseAction(ctx, spec.ID, "UPGRADE", func(map[string]any) error { return errAutoscaleNoop })
			}
			extensions := func() error {
				_, err := s.extensionApp(ctx, spec.ProjectID, spec.ID)
				return err
			}
			restore := func() (string, error) {
				from, err := s.restoreSourceSettings(ctx, RestoreSource{SourceID: spec.ID}, imageRebuild{})
				return from.OSBase, err
			}
			if err := upgrade(); !isConflict(err) {
				t.Errorf("major upgrade reached the mutation while the old image was running: %v", err)
			}
			if err := extensions(); !isConflict(err) {
				t.Errorf("extensions allowed while the old image was running: %v", err)
			}
			if base, err := restore(); !isConflict(err) {
				t.Errorf("restore allowed while the old image was running: base %q, %v", base, err)
			}

			status["image"], status["imageID"] = newImage, "sha256:1"
			if err := upgrade(); !errors.Is(err, errAutoscaleNoop) {
				t.Errorf("major upgrade still held after the image switched: %v", err)
			}
			if err := extensions(); err != nil {
				t.Errorf("extensions still held after the image switched: %v", err)
			}
			if base, err := restore(); err != nil || base != PostgresOSBase {
				t.Errorf("restore after the image switched: base %q, %v", base, err)
			}
		})
	}
}
