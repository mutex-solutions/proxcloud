package platformlife

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
)

const (
	mariadbApp = appsPath + ClusterName + "-mariadb-operator"
	mariadbNS  = seedNS + "mariadb-operator"
	mariadbCRD = crdsPath + "mariadbs.k8s.mariadb.com"
)

func withMariaDB() *DatabasesSpec { return &DatabasesSpec{Engines: []string{"mariadb"}} }

func sellsMariaDB() *DatabasesSpec {
	return &DatabasesSpec{Engines: []string{"mariadb"}, Offer: []string{"mariadb"}}
}

// databaseChart makes this build's BOM pin a version of the database chart for the rest of the test. What a test says of the
// sale must hold whatever the BOM pins on the day.
func databaseChart(t *testing.T, version string) Embedded {
	t.Helper()
	return withCurrentBOM(t, func(b *BOM) { b.TenantCharts.Database.Version = version })
}

// Every engine of databaseEngines has its component in the BOM, in the namespace the database chart's NetworkPolicy
// lets in, and its row on the allow-list an upgrade adds it through.
func TestDatabaseEnginesAreWired(t *testing.T) {
	b := embedded(t)
	raw, err := os.ReadFile("../../deploy/charts/database-cluster/templates/networkpolicy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range databaseEngines {
		c := b.Feature(e.feature)
		if c == nil {
			t.Errorf("%s: the BOM has no component of feature %s", e.engine, e.feature)
			continue
		}
		if databaseOperatorOf(c).engine != e.engine || !thirdPartyMove(c) {
			t.Errorf("%s: component %+v is not its operator, or not on thirdPartyMoves", e.engine, c)
		}
		if !strings.Contains(string(raw), "\n                  - "+c.Namespace+"\n") {
			t.Errorf("%s: the database chart's NetworkPolicy does not let namespace %s in", e.engine, c.Namespace)
		}
		if len((&DatabasesSpec{Engines: []string{e.engine}, Offer: []string{e.engine}}).problems()) != 0 {
			t.Errorf("%s is refused in spec.databases", e.engine)
		}
		if e.label == "" || !exactVersion.MatchString(e.chart) || e.version == "" || len(e.replicas) == 0 || dbaas.VersionRetired(e.engine, e.version) {
			t.Errorf("%s cannot be sold: %+v", e.engine, e)
		}
	}
}

func TestValidateDatabaseOperatorComponent(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*Component)
		want string
	}{
		"as shipped":         {func(*Component) {}, ""},
		"from the mirror":    {func(c *Component) { c.Chart.Repo = mirrorRepo }, ""},
		"no feature":         {func(c *Component) { c.Feature = "" }, `with feature "db-mariadb"`},
		"another feature":    {func(c *Component) { c.Feature = FeatureSandbox }, `with feature "db-mariadb"`},
		"another name":       {func(c *Component) { c.Name = "mariadb" }, "workload application mariadb-operator"},
		"the system group":   {func(c *Component) { c.Group = GroupSystem }, "in group dbaas"},
		"stateful":           {func(c *Component) { c.Stateful = true }, "not stateful"},
		"another namespace":  {func(c *Component) { c.Namespace = "databases" }, "must run in namespace mariadb-operator"},
		"another repository": {func(c *Component) { c.Chart.Repo = "https://charts.example.org" }, "from the chart mirror or its upstream repository"},
		"another chart":      {func(c *Component) { c.Chart.Name = "mariadb-cluster" }, "pinned mariadb-operator chart"},
		"a moving version":   {func(c *Component) { c.Chart.Version = "0.0.0+latest" }, "pinned mariadb-operator chart"},
		"an unknown engine's mark": {func(c *Component) {
			*c = Component{Name: "x", Cluster: c.Cluster, Wave: c.Wave, Install: c.Install, Namespace: "x", Chart: comp(t, embedded(t), ClusterWorkload, "cnpg").Chart, Feature: "db-x"}
		}, `unsupported feature "db-x"`},
	} {
		b := embedded(t)
		tc.edit(comp(t, b, ClusterWorkload, "mariadb-operator"))
		if err := b.Validate(); (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	b := embedded(t)
	comp(t, b, ClusterWorkload, "sandbox").Namespace = "mariadb-operator"
	if err := b.Validate(); err == nil || !strings.Contains(err.Error(), `mariadb-operator shares namespace "mariadb-operator" with workload component "sandbox"`) {
		t.Errorf("a shared namespace: %v", err)
	}
}

func TestValidateDatabases(t *testing.T) {
	for name, tc := range map[string]struct {
		spec *DatabasesSpec
		want string
	}{
		"no block":   {nil, ""},
		"no engine":  {&DatabasesSpec{}, ""},
		"mariadb":    {withMariaDB(), ""},
		"twice":      {&DatabasesSpec{Engines: []string{"mariadb", "mariadb"}}, "mariadb is listed twice"},
		"postgresql": {&DatabasesSpec{Engines: []string{"postgresql"}}, "postgresql is always there"},
		"not yet":    {&DatabasesSpec{Engines: []string{"mysql"}}, `"mysql" is not one of mariadb`},
		"empty":      {&DatabasesSpec{Engines: []string{""}}, `"" is not one of mariadb`},

		"on sale":                 {sellsMariaDB(), ""},
		"off sale":                {&DatabasesSpec{Engines: []string{"mariadb"}, Offer: []string{}}, ""},
		"sold without operator":   {&DatabasesSpec{Offer: []string{"mariadb"}}, `spec.databases.offer: "mariadb" is not in spec.databases.engines`},
		"sold twice":              {&DatabasesSpec{Engines: []string{"mariadb"}, Offer: []string{"mariadb", "mariadb"}}, "spec.databases.offer: mariadb is listed twice"},
		"postgresql put on sale":  {&DatabasesSpec{Engines: []string{"mariadb"}, Offer: []string{"postgresql"}}, "spec.databases.offer: postgresql is always on sale"},
		"another engine for sale": {&DatabasesSpec{Engines: []string{"mariadb"}, Offer: []string{"mysql"}}, `spec.databases.offer: "mysql" is not in spec.databases.engines`},
	} {
		in := validInstallation(t)
		in.Spec.Databases = tc.spec
		if err := in.Validate(); (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// A spec that asks for no engine renders the bytes it rendered before the BOM had one, on the BOM and on the site, and
// one that asks for MariaDB gets the operator's Application, its chart repository in the project, the room for the copies of
// a backup and the engine's entry on the databases provider, which is closed, and nothing else.
func TestDatabaseEngineRender(t *testing.T) {
	full := embedded(t)
	without := copyBOM(full)
	without.Components = slices.DeleteFunc(without.Components, func(c Component) bool { return c.Name == "mariadb-operator" })
	base := renderAll(t, without.For(Spec{}), renderInput())
	for name, d := range map[string]*DatabasesSpec{"no block": nil, "no engine": {}} {
		if got := renderAll(t, full.For(Spec{Databases: d}), renderInput()); !reflect.DeepEqual(got, base) {
			t.Errorf("%s: an installation that asks for no engine renders something else", name)
		}
	}

	got := renderAll(t, full.For(Spec{Databases: withMariaDB()}), renderInput())
	var added []map[string]any
	for _, a := range got.apps {
		if str(a, "metadata", "name") == ClusterName+"-mariadb-operator" {
			added = append(added, a)
		}
	}
	if len(added) != 1 || len(got.apps) != len(base.apps)+1 {
		t.Fatalf("%d operators in %d Applications, %d without the engine", len(added), len(got.apps), len(base.apps))
	}
	repos := dig(got.projects[0], "spec", "sourceRepos")
	golden(t, "render-databases-mariadb.golden.yaml", yamlDoc(t, map[string]any{"application": added[0], "sourceRepos": repos}))
	// The provider gets the room for the copies of a backup, half of a dbaas machine's disk, and the engine, which is not on sale.
	db := dig(got.dbBd, "config", "database").(map[string]any)
	for _, g := range renderInput().Cluster.NodeGroups {
		if g.Name == GroupDBaaS && (g.DiskGiB < 2 || db[StagingKey] != g.DiskGiB/2 || db[StagingRunKey] != g.DiskGiB/2) {
			t.Errorf("with a disk of %d GiB the provider says %v, written by the run: %v", g.DiskGiB, db[StagingKey], db[StagingRunKey])
		}
	}
	delete(db, StagingKey)
	delete(db, StagingRunKey)
	engines := db["engines"].(map[string]any)
	if want := map[string]any{"versions": []any{"11.8"}, "default": "11.8", "replicas": []any{1, 3}, "closed": true}; !reflect.DeepEqual(engines["mariadb"], want) {
		t.Errorf("the entry of an engine that is not on sale: %v", engines["mariadb"])
	}
	delete(engines, "mariadb")
	// Everything but the Application and the project's repository is what it was.
	got.apps = slices.DeleteFunc(got.apps, func(a map[string]any) bool { return str(a, "metadata", "name") == ClusterName+"-mariadb-operator" })
	got.projects[0]["spec"].(map[string]any)["sourceRepos"] = dig(base.projects[0], "spec", "sourceRepos")
	if !reflect.DeepEqual(got, base) {
		t.Error("the engine changed more than its operator's Application and the project's repositories")
	}
	providers, err := os.ReadFile("testdata/render-providers.golden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(yamlDoc(t, map[string]any{"kubernetes": got.k8sBody, "database": got.dbBd}), providers) {
		t.Error("the engine changed what the providers offer")
	}
}

// The published chart that this release pins for new databases has the repaired HAProxy in front of MariaDB.
func TestPinnedDatabaseChartRunsTheRepairedProxy(t *testing.T) {
	helm, c := helmBin(t), embedded(t).TenantCharts.Database
	out, err := exec.Command(helm, "template", "db", pinnedChart(t, c), "-n", "pc-demo", "-f", "../../deploy/charts/database-cluster/examples/values-mariadb.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	if want := "image: docker.io/library/haproxy:3.0.35-alpine@sha256:64918ebfb847619ea5017d8fda99a4da860684a1f02e371b56ae4b686298f174"; !strings.Contains(string(out), want) {
		t.Errorf("database chart %s does not run %s", c.Version, want)
	}
}

// The room for the copies of a MariaDB backup follows the disk of the dbaas machines on an adopted provider, as long as a run
// wrote the figure that is there. One set by hand stays, and one that was taken away is written again. A platform without
// MariaDB writes nothing.
func TestMariaDBStagingFollowsTheDisk(t *testing.T) {
	full, err := Current()
	if err != nil {
		t.Fatal(err)
	}
	body := func(disk int, engines *DatabasesSpec) map[string]any {
		_, db := ProviderBodies(full.BOM.For(Spec{Databases: engines}), RenderInput{ID: inID, Name: "lab", Region: "r1",
			Cluster: RenderCluster{NodeGroups: []RenderNodeGroup{{Name: GroupSystem, DiskGiB: 500}, {Name: GroupDBaaS, Count: 2, DiskGiB: disk}}}}, "KUBECONFIG")
		return db
	}
	for _, tc := range []struct {
		name    string
		has     string // config.database as the store has it
		disk    int
		engines *DatabasesSpec
		want    string
	}{
		{"never written", `{}`, 160, withMariaDB(), "80 80"},
		{"the smallest disk", `{}`, 20, withMariaDB(), "10 10"},
		{"by the run before, the disk grew", `{"mariadbStagingGi":20,"mariadbStagingGiByRun":20}`, 160, withMariaDB(), "80 80"},
		{"by hand, before any run wrote it", `{"mariadbStagingGi":60}`, 160, withMariaDB(), "60 <nil>"},
		{"by hand, after a run", `{"mariadbStagingGi":60,"mariadbStagingGiByRun":80}`, 320, withMariaDB(), "60 80"},
		{"taken away", `{"mariadbStagingGiByRun":80}`, 160, withMariaDB(), "80 80"},
		{"set to 0", `{"mariadbStagingGi":0,"mariadbStagingGiByRun":80}`, 40, withMariaDB(), "20 20"},
		{"no MariaDB", `{}`, 160, nil, "<nil> <nil>"},
	} {
		var db map[string]any
		if err := json.Unmarshal([]byte(tc.has), &db); err != nil {
			t.Fatal(err)
		}
		row, err := AdoptProvider([]map[string]any{{"_id": "svc-1", "config": map[string]any{"provider": "dbaas", ProviderMarker: inID, "database": db}}}, body(tc.disk, tc.engines))
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(dig(row, "config", "database", StagingKey), " ", dig(row, "config", "database", StagingRunKey)); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// An engine is on sale when the settings offer it and the release pins a database chart it is sold with, by that pin alone. A
// release that has the operator and an older chart is a valid one, whatever the settings say.
func TestDatabaseEngineIsSoldByThePinnedChart(t *testing.T) {
	for chart, sold := range map[string]bool{"0.6.2": false, "0.6.4": false, "0.6.99": false, "0.7.0": true, "0.7.0-rc.1": true, "0.10.0": true, "1.0.0": true} {
		cur := databaseChart(t, chart)
		if err := cur.BOM.Validate(); err != nil {
			t.Errorf("chart %s: the BOM is refused: %v", chart, err)
		}
		for name, tc := range map[string]struct {
			spec *DatabasesSpec
			want string
		}{
			"offered": {sellsMariaDB(), fmt.Sprint(!sold)}, "not offered": {withMariaDB(), "true"}, "no engine": {&DatabasesSpec{}, "<nil>"}, "no block": {nil, "<nil>"},
		} {
			_, body := ProviderBodies(cur.BOM.For(Spec{Databases: tc.spec}), RenderInput{ID: inID, Name: "lab", Region: "r1", Databases: tc.spec}, "KUBECONFIG")
			if got := fmt.Sprint(dig(body, "config", "database", "engines", "mariadb", "closed")); got != tc.want {
				t.Errorf("chart %s, %s: closed %s, want %s", chart, name, got, tc.want)
			}
		}
		in := validInstallation(t)
		in.Spec.Databases = sellsMariaDB()
		if got := in.DatabaseProblems(); (len(got) == 0) != sold || !sold && !strings.Contains(got[0], "spec.databases.offer: the platform's BOM (release "+cur.Release+") pins database chart "+chart+
			", and MariaDB is sold from chart 0.7.0 on. Leave it out of offer") {
			t.Errorf("chart %s: the save says %v", chart, got)
		}
		in.Spec.Databases = withMariaDB()
		if got := in.DatabaseProblems(); got != nil {
			t.Errorf("chart %s, not offered: %v", chart, got)
		}
	}
}

// The entry of an engine on the row of an adopted provider: written as a whole where there is none, and after that only `closed`,
// each time. The versions, the default and the replicas that an operator set stay, and so does every other engine.
func TestAdoptedCatalog(t *testing.T) {
	cur := databaseChart(t, "0.7.0")
	const written = `{"closed":%t,"default":"11.8","replicas":[1,3],"versions":["11.8"]}`
	for _, tc := range []struct {
		name string
		has  string // config.database.engines as the store has it
		spec *DatabasesSpec
		want string // of mariadb
	}{
		{"no entry, on sale", `{}`, sellsMariaDB(), fmt.Sprintf(written, false)},
		{"no entry, off sale", `{}`, withMariaDB(), fmt.Sprintf(written, true)},
		{"an entry without a version offers nothing", `{"mariadb":{"versions":[],"closed":true}}`, sellsMariaDB(), fmt.Sprintf(written, false)},
		{"no entry, no engine", `{}`, nil, `null`},
		{"by hand, put on sale", `{"mariadb":{"versions":["11.4","11.8"],"default":"11.4","replicas":[1],"closed":true}}`, sellsMariaDB(),
			`{"closed":false,"default":"11.4","replicas":[1],"versions":["11.4","11.8"]}`},
		{"by hand, taken off", `{"mariadb":{"versions":["11.8"],"replicas":[1]}}`, withMariaDB(), `{"closed":true,"replicas":[1],"versions":["11.8"]}`},
		{"by hand, on a platform without the engine", `{"mariadb":{"versions":["10.11"]}}`, nil, `{"versions":["10.11"]}`},
	} {
		var engines map[string]any
		if err := json.Unmarshal([]byte(tc.has), &engines); err != nil {
			t.Fatal(err)
		}
		engines["ferretdb"] = "the operator's"
		_, body := ProviderBodies(cur.BOM.For(Spec{Databases: tc.spec}), RenderInput{ID: inID, Name: "lab", Region: "r1", Databases: tc.spec}, "KUBECONFIG")
		row, err := AdoptProvider([]map[string]any{{"_id": "svc-1", "config": map[string]any{"provider": "dbaas", ProviderMarker: inID, "database": map[string]any{"engines": engines}}}}, body)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(dig(row, "config", "database", "engines", "mariadb"))
		if string(got) != tc.want || dig(row, "config", "database", "engines", "ferretdb") != "the operator's" || dig(row, "config", "database", "engines", "postgresql", "replicas") == nil {
			t.Errorf("%s: %s, want %s, among %v", tc.name, got, tc.want, dig(row, "config", "database", "engines"))
		}
	}
}

// The plan has one row for an engine that the apply puts on sale or takes off, with the price of it, and none when the provider
// already says what the settings say.
func TestPlanNamesTheSale(t *testing.T) {
	databaseChart(t, "0.7.0")
	entry := func(text string) map[string]any {
		var e map[string]any
		if err := json.Unmarshal([]byte(text), &e); err != nil {
			t.Fatal(err)
		}
		return map[string]any{"database": map[string]any{"engines": map[string]any{"mariadb": e}}}
	}
	open, closed := entry(`{"versions":["11.8"]}`), entry(`{"versions":["11.8"],"closed":true}`)
	old, both := entry(`{"versions":["10.6"],"closed":true}`), entry(`{"versions":["10.6","11.4"],"closed":true}`)
	const free, unread, goesOn = "matches MariaDB 11.8 databases, so they would be billed as zero", "was not checked", "Those that exist go on, with their backups"
	none, mariadb := map[string][]string{}, map[string][]string{"mariadb": {"11.8"}}
	for _, tc := range []struct {
		name     string
		spec     *DatabasesSpec
		config   map[string]any
		unpriced map[string][]string
		row      string
		says     string
		not      string
	}{
		{"a new one goes on sale", sellsMariaDB(), nil, none, "not on sale > on sale", "Customers can then create MariaDB databases", "Price plans"},
		{"the sale holds though the run fails later", sellsMariaDB(), nil, none, "not on sale > on sale", "also when a later step of it fails", ""},
		{"without a price", sellsMariaDB(), closed, mariadb, "not on sale > on sale", free, ""},
		{"the price is not known", sellsMariaDB(), closed, nil, "not on sale > on sale", unread, ""},
		{"it is on sale", sellsMariaDB(), open, mariadb, "", "", ""},
		{"it goes off sale", withMariaDB(), open, mariadb, "on sale > not on sale", goesOn, "billed as zero"},
		{"it is off sale", withMariaDB(), closed, mariadb, "", "", ""},
		{"only a retired version", sellsMariaDB(), old, mariadb, "not on sale > not on sale", "lists only versions that are out of support (10.6)", "billed as zero"},
		{"only a retired version, open", sellsMariaDB(), entry(`{"versions":["10.6"]}`), none, "not on sale > not on sale", "Add 11.8 to Engines", ""},
		{"only a retired version, and nobody sells it", withMariaDB(), old, none, "", "", ""},
		{"only a retired version, open, and nobody sells it", withMariaDB(), entry(`{"versions":["10.6"]}`), none, "", "", ""},
		{"a retired version beside a current one", sellsMariaDB(), both, none, "not on sale > on sale", "Customers can then create MariaDB databases", "out of support"},
		{"installed, never on sale", withMariaDB(), nil, nil, "", "", ""},
		{"an entry of an operator, on a platform without the engine", &DatabasesSpec{}, open, nil, "", "", ""},
	} {
		in := validInstallation(t)
		in.Spec.Databases = tc.spec
		plan, err := PlanFor(in, "")
		if err != nil {
			t.Fatal(err)
		}
		before := len(plan.Changes)
		plan.NeedSale(in, tc.config, tc.unpriced)
		rows := plan.Changes[before:]
		if tc.row == "" {
			if len(rows) != 0 {
				t.Errorf("%s: %+v", tc.name, rows)
			}
			continue
		}
		if len(rows) != 1 || rows[0].Name != "databases.mariadb" || rows[0].From+" > "+rows[0].To != tc.row || rows[0].Stage != stageRegister || rows[0].Class != ClassRecordOnly ||
			!strings.Contains(rows[0].Impact, tc.says) || tc.not != "" && strings.Contains(rows[0].Impact, tc.not) {
			t.Errorf("%s: %+v", tc.name, rows)
		}
	}
	// An installed platform that no build of ours can plan for gets no row either.
	in := validInstallation(t)
	in.Spec.Databases, in.Status.BOM = sellsMariaDB(), &BOMRef{Release: "9.9.9", SHA256: strings.Repeat("9", 64)}
	plan := Plan{Target: *in.Status.BOM}
	if plan.NeedSale(in, nil, nil); len(plan.Changes) != 0 {
		t.Errorf("on an unknown BOM: %+v", plan.Changes)
	}

	// The Check's row is there while the engine is on sale in the settings, and never fails.
	for _, tc := range []struct {
		spec     *DatabasesSpec
		config   map[string]any
		unpriced map[string][]string
		want     string
	}{
		{nil, nil, mariadb, "[]"}, {withMariaDB(), nil, mariadb, "[]"},
		{sellsMariaDB(), nil, none, "[{database-price ok A price rule matches MariaDB databases.}]"},
		{sellsMariaDB(), nil, mariadb, "[{database-price warn No price rule of an enabled public price plan matches MariaDB 11.8 databases, so they would be billed as zero."},
		{sellsMariaDB(), nil, nil, "[{database-price warn Whether a price rule matches MariaDB databases was not checked"},
		{sellsMariaDB(), old, none, "[{database-versions warn Customers can create no MariaDB database although the settings sell it"},
		{sellsMariaDB(), both, none, "[{database-price ok"},
	} {
		in.Spec.Databases = tc.spec
		if got := fmt.Sprint(in.DatabaseSale(tc.config, tc.unpriced)); !strings.HasPrefix(got, tc.want) {
			t.Errorf("the Check with %+v on %v, unpriced %v: %s, want %s", tc.spec, tc.config, tc.unpriced, got, tc.want)
		}
	}
	// What the price is asked of: what customers can create once it is on sale, which are the versions that a run keeps.
	for text, want := range map[string]string{`{}`: "[11.8]", `{"versions":[]}`: "[11.8]", `{"versions":["11.4"]}`: "[11.4]", `{"versions":["10.6","11.4"],"closed":true}`: "[11.4]", `{"versions":["10.6"]}`: "[]"} {
		if got := fmt.Sprint(SaleVersions(entry(text))["mariadb"]); got != want {
			t.Errorf("an entry %s sells %s, want %s", text, got, want)
		}
	}
}

// A save of a platform's databases provider does not sell an engine on a chart from before the one it is sold with, where the platform
// had set a newer one. What is there already, and an engine off sale, are not refused.
func TestSaleOnOlderChart(t *testing.T) {
	config := func(chart, entry string) map[string]any {
		var c map[string]any
		if err := json.Unmarshal(fmt.Appendf(nil, `{"argocd":{"chartVersion":%q},"database":{"engines":{"mariadb":%s}}}`, chart, entry), &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	const open, closed = `{"versions":["11.8"],"closed":false}`, `{"versions":["11.8"],"closed":true}`
	for _, tc := range []struct {
		was, next, entry string
		refused          bool
	}{
		{"0.7.0", "0.6.2", open, true}, {"0.7.0", "", open, true}, {"0.7.1", "0.7.0", open, false}, {"0.7.0", "0.8.0", open, false},
		{"0.7.0", "0.6.2", closed, false}, {"0.7.0", "0.6.2", `null`, false}, {"0.6.2", "0.6.4", open, false},
	} {
		if why := SaleOnOlderChart(config(tc.was, open), config(tc.next, tc.entry)); (why != "") != tc.refused || tc.refused && !strings.Contains(why, "chart 0.7.0 and sells MariaDB") {
			t.Errorf("from %s to %q with %s: %q", tc.was, tc.next, tc.entry, why)
		}
	}
}

// A Remove deletes the cluster with the engines' operators, so it takes their engines off sale, also on a provider that was disabled
// by hand: the next installation may not ask for them, and its run would not touch their entries. Its sale opens them again.
func TestRemoveTakesEnginesOffSale(t *testing.T) {
	databaseChart(t, "0.7.0")
	for _, status := range []string{"PUBLIC", "DISABLED"} {
		row := map[string]any{"_id": "svc-1", "name": "lab Databases", "status": status, "config": map[string]any{"provider": "dbaas", ProviderMarker: inID, "database": map[string]any{"engines": map[string]any{
			"postgresql": map[string]any{"versions": []any{"18"}}, "mariadb": map[string]any{"versions": []any{"11.4"}, "closed": false}}}}}
		if !DisableProvider(row) || DisableProvider(row) || str(row, "status") != "DISABLED" {
			t.Fatalf("%s: %v", status, row)
		}
		again := func(spec *DatabasesSpec) string {
			cur, _ := Current()
			_, body := ProviderBodies(cur.BOM.For(Spec{Databases: spec}), RenderInput{ID: inID, Name: "lab", Region: "r1", Databases: spec}, "KUBECONFIG")
			got, err := AdoptProvider([]map[string]any{row}, body)
			if err != nil || str(got, "status") != status {
				t.Fatalf("%s: %v %v", status, got, err)
			}
			if dig(got, "config", "database", "engines", "postgresql", "closed") != nil {
				t.Errorf("%s: PostgreSQL is off sale", status)
			}
			raw, _ := json.Marshal(dig(got, "config", "database", "engines", "mariadb"))
			return string(raw)
		}
		if got := again(nil); got != `{"closed":true,"versions":["11.4"]}` {
			t.Errorf("%s, installed again without the engine: %s", status, got)
		}
		if got := again(sellsMariaDB()); got != `{"closed":false,"versions":["11.4"]}` {
			t.Errorf("%s, installed again with the engine on sale: %s", status, got)
		}
	}
}

// Stage register writes the databases provider before the providers that come after it. When one of them fails the run, the sale has
// begun or ended all the same, as the plan and the console say.
func TestSaleHoldsWhenALaterRegistrationFails(t *testing.T) {
	databaseChart(t, "0.7.0")
	p := registryPlatform(t)
	registryAnswers(t, time.Now().AddDate(0, 2, 0), nil)
	register := p.r.Register
	p.r.Register = func(ctx context.Context, body map[string]any) (string, error) {
		if str(body, "config", "provider") == "registry" {
			return "", fmt.Errorf("%w: refused", ErrProviderConflict)
		}
		return register(ctx, body)
	}
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Spec.Databases = sellsMariaDB() })
	p.registryApplyEnds(t, "fail:"+CodeProviderConflict)
	last := p.registers[len(p.registers)-1]
	if str(last, "config", "provider") != "dbaas" || dig(last, "config", "database", "engines", "mariadb", "closed") != false {
		t.Errorf("the last provider registered: %v", last["config"])
	}
}

// The pinned chart with the values a run gives it: every pod it makes goes to the dbaas group and tolerates its taint,
// the CRDs the database chart uses come with it, and the webhook's certificate is cert-manager's. With more than one
// machine in the group the operator and its webhook run twice, each pod on a machine of its own; with one machine, or a
// group that may shrink to one, once, so that no pod waits for a machine that never comes.
func TestMariaDBOperatorChart(t *testing.T) {
	for _, machines := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(machines, " machines"), func(t *testing.T) { mariaDBOperatorChart(t, machines) })
	}
}

func mariaDBOperatorChart(t *testing.T, machines int) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is required in CI, or this test proves nothing")
		}
		t.Skip("helm not installed")
	}
	b := embedded(t)
	c := comp(t, b, ClusterWorkload, "mariadb-operator")
	in := renderInput()
	for i := range in.Cluster.NodeGroups {
		if g := &in.Cluster.NodeGroups[i]; g.Name == GroupDBaaS {
			g.Count, g.Max = machines, 4 // Count is the minimum of a group that autoscales
		}
	}
	p, err := componentPart(b, *c, in)
	if err != nil {
		t.Fatal(err)
	}
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, yamlDoc(t, evictAfter(*c, p.values)), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(helm, "template", c.Name, pinnedChart(t, c.Chart), "-n", c.Namespace, "-f", values, "--kube-version", b.Kubernetes.Version).Output()
	if err != nil {
		t.Fatal(err)
	}
	kinds, crds, databases := map[string]int{}, []string{}, false
	for _, o := range yamlObjects(t, out) {
		kind := str(o, "kind")
		kinds[kind]++
		switch kind {
		case "CustomResourceDefinition":
			crds = append(crds, str(o, "spec", "names", "kind"))
			databases = databases || str(o, "metadata", "name") == databaseOperatorOf(c).crd
		case "Deployment":
			name := str(o, "metadata", "name")
			pod := dig(o, "spec", "template", "spec").(map[string]any)
			want := placementValues(GroupDBaaS)
			tolerations, _ := pod["tolerations"].([]any)
			if !reflect.DeepEqual(pod["nodeSelector"], want["nodeSelector"]) || len(tolerations) == 0 || !reflect.DeepEqual(tolerations[:1], want["tolerations"]) {
				t.Errorf("Deployment %s: nodeSelector %v, tolerations %v", name, pod["nodeSelector"], tolerations)
			}
			args := fmt.Sprint(dig(pod["containers"].([]any)[0], "args"))
			if machines == 1 {
				if len(tolerations) != 3 || dig(o, "spec", "replicas") != nil || pod["affinity"] != nil || strings.Contains(args, "leader-elect") {
					t.Errorf("Deployment %s on one machine: replicas %v, affinity %v, tolerations %v, args %s", name, dig(o, "spec", "replicas"), pod["affinity"], tolerations, args)
				}
				continue
			}
			rules, _ := dig(pod, "affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution").([]any)
			if len(rules) != 1 || dig(rules[0], "topologyKey") != "kubernetes.io/hostname" {
				t.Fatalf("Deployment %s: two pods can share a machine: %v", name, pod["affinity"])
			}
			for k, v := range dig(rules[0], "labelSelector", "matchLabels").(map[string]any) {
				if v != dig(o, "spec", "template", "metadata", "labels", k) {
					t.Errorf("Deployment %s: the rule keeps it off pods with %s=%v, its own have %v", name, k, v, dig(o, "spec", "template", "metadata", "labels", k))
				}
			}
			// With a third pod during a rollout, or none stopped first, two machines would hold it for ever.
			if rollout := fmt.Sprint(dig(o, "spec", "replicas"), dig(o, "spec", "strategy", "rollingUpdate")); rollout != "2 map[maxSurge:0 maxUnavailable:1]" {
				t.Errorf("Deployment %s: replicas %v, strategy %v", name, dig(o, "spec", "replicas"), dig(o, "spec", "strategy"))
			}
			if len(tolerations) != 3 || strings.Count(fmt.Sprint(tolerations), "tolerationSeconds:30") != 2 {
				t.Errorf("Deployment %s: leaves a lost machine late: %v", name, tolerations)
			}
			if !strings.HasSuffix(name, "-webhook") && !strings.Contains(args, "--leader-elect") {
				t.Errorf("two controllers without an election: %s", args)
			}
		case "DaemonSet", "StatefulSet", "Job", "ServiceMonitor":
			t.Errorf("the chart renders a %s: place it, or check its CRD", kind)
		}
	}
	if kinds["Deployment"] != 2 || kinds["Certificate"] != 1 || kinds["ValidatingWebhookConfiguration"] != 1 {
		t.Errorf("objects %v, want the controller, the webhook and its certificate", kinds)
	}
	if want := 2 * min(machines-1, 1); kinds["PodDisruptionBudget"] != want {
		t.Errorf("%d disruption budgets, want %d", kinds["PodDisruptionBudget"], want)
	}
	if !databases {
		t.Errorf("the chart brings no CRD %s, by which a run finds an operator installed by hand", databaseOperatorOf(c).crd)
	}
	// Every kind of the operator's API the database chart renders.
	templates, err := filepath.Glob("../../deploy/charts/database-cluster/templates/mariadb/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	used := 0
	for _, f := range templates {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`(?m)^apiVersion: k8s\.mariadb\.com/v1alpha1\nkind: (\w+)$`).FindAllSubmatch(raw, -1) {
			if used++; !slices.Contains(crds, string(m[1])) {
				t.Errorf("%s renders a %s, which the operator's chart brings no CRD for: %v", filepath.Base(f), m[1], crds)
			}
		}
	}
	if used == 0 {
		t.Error("the database chart renders no object of the operator: the check above proves nothing")
	}
}

// On a platform whose installed BOM has no operator the engine is refused at the save and in the Check, with the way
// there; a PUT without the block keeps it; and an engine a run took on stays in the settings, also after a first
// install that failed.
func TestDatabasesOnAnInstalledPlatform(t *testing.T) {
	old, ok := Lookup(previousSHA256["0.15.3"])
	if !ok {
		t.Fatal("this build does not embed the 0.15.3 BOM")
	}
	cur, _ := Current()
	in := validInstallation(t)
	in.Spec.Databases = withMariaDB()
	if got := in.DatabaseProblems(); got != nil {
		t.Errorf("a new installation: %v", got)
	}
	ref := refOf(old)
	in.Status.BOM = &ref
	if got := in.DatabaseProblems(); len(got) != 1 || !strings.Contains(got[0], "(release 0.15.3) has no operator for mariadb. Upgrade the platform to release "+cur.Release+" first") {
		t.Errorf("a platform of 0.15.3: %v", got)
	}
	in.Spec.Databases = nil
	if got := in.DatabaseProblems(); got != nil {
		t.Errorf("no engine on 0.15.3: %v", got)
	}

	// 0.17.1 has the operator and a chart from before the sale. The engine stays installed there, and to sell it the platform
	// needs the release that has the chart.
	cur = databaseChart(t, "0.7.0")
	v0171, ok := Lookup(previousSHA256["0.17.1"])
	if !ok {
		t.Fatal("this build does not embed the 0.17.1 BOM")
	}
	ref = refOf(v0171)
	if in.Spec.Databases = withMariaDB(); in.DatabaseProblems() != nil {
		t.Errorf("the engine on 0.17.1: %v", in.DatabaseProblems())
	}
	in.Spec.Databases = sellsMariaDB()
	if got := in.DatabaseProblems(); len(got) != 1 || !strings.Contains(got[0], "spec.databases.offer: the platform's BOM (release 0.17.1) pins database chart 0.6.2, and MariaDB is sold from chart 0.7.0 on. "+
		"Upgrade the platform to release "+cur.Release+" first") {
		t.Errorf("the sale on 0.17.1: %v", got)
	}

	stored, next := Spec{Databases: withMariaDB()}, Spec{}
	if KeepDatabases(&stored, &next); !reflect.DeepEqual(next.Databases, withMariaDB()) {
		t.Errorf("a spec without the block: %+v", next.Databases)
	}
	next = Spec{Databases: &DatabasesSpec{}}
	if KeepDatabases(&stored, &next); len(next.Databases.engines()) != 0 {
		t.Errorf("an empty block keeps %v", next.Databases.Engines)
	}
	stored, next = Spec{Databases: sellsMariaDB()}, Spec{}
	if KeepDatabases(&stored, &next); !reflect.DeepEqual(next.Databases, sellsMariaDB()) {
		t.Errorf("a spec without the block on a platform that sells the engine: %+v", next.Databases)
	}

	for _, installed := range []bool{true, false} {
		had, want := validInstallation(t), validInstallation(t)
		had.Spec.Databases = withMariaDB()
		if installed {
			had.Status.BOM = &BOMRef{Release: cur.Release, SHA256: cur.SHA256}
		}
		if got := FixedChanges(had, want); len(got) != 0 {
			t.Errorf("an engine no run took on goes (installed %t): %v", installed, got)
		}
		had.Status.DatabaseEngines = []string{"mariadb"}
		if got := FixedChanges(had, want); len(got) != 1 || !strings.Contains(got[0], "spec.databases.engines (mariadb") {
			t.Errorf("an engine a run took on (installed %t): %v", installed, got)
		}
		if want.Spec.Databases = withMariaDB(); len(FixedChanges(had, want)) != 0 {
			t.Errorf("the same engines (installed %t): %v", installed, FixedChanges(had, want))
		}
		if had.Spec.Databases = sellsMariaDB(); len(FixedChanges(had, want)) != 0 || len(FixedChanges(want, had)) != 0 {
			t.Errorf("an engine cannot go on sale or off it (installed %t): %v", installed, FixedChanges(had, want))
		}
	}
}

// The capacity row counts an engine's operator on every node of the dbaas group, and only there.
func TestDatabaseOperatorMemory(t *testing.T) {
	in := validInstallation(t)
	for i := range in.Spec.Clusters[0].NodeGroups {
		g := &in.Spec.Clusters[0].NodeGroups[i]
		if g.Nodes, g.Count = []string{"pve-" + g.Name}, 1; g.Name == GroupDBaaS {
			g.Nodes, g.Count = []string{"pve-db1", "pve-db2"}, 2
		}
	}
	before, spareBefore := in.PlannedMemoryMiB()
	in.Spec.Databases = withMariaDB()
	need, spare := in.PlannedMemoryMiB()
	for node := range need {
		want := before[node]
		if strings.HasPrefix(node, "pve-db") {
			want += databaseOperatorMiB
		}
		if need[node] != want {
			t.Errorf("%s: %d MiB, want %d", node, need[node], want)
		}
	}
	if !reflect.DeepEqual(spare, spareBefore) {
		t.Errorf("the operator changed the spares: %v, before %v", spare, spareBefore)
	}
}

// The operator's own later move, which no pair of BOMs has yet: class chart from a version its entry lists, refused
// from one it does not.
func TestDatabaseOperatorMove(t *testing.T) {
	from, to := embedded(t), embedded(t)
	was := comp(t, from, ClusterWorkload, "mariadb-operator").Chart.Version
	c := comp(t, to, ClusterWorkload, "mariadb-operator")
	c.Chart.Version, c.Chart.Digest = "99.0.0", "sha256:"+strings.Repeat("f", 64)
	if rows := Classify(from, to); len(rows) != 1 || rows[0].Class != ClassRefused || !strings.Contains(rows[0].Blocking, "is not in upgradeFrom") {
		t.Errorf("a version the entry does not list: %+v", rows)
	}
	c.UpgradeFrom = []string{was}
	if rows := Classify(from, to); len(rows) != 1 || rows[0].Class != ClassChart || rows[0].Blocking != "" || rows[0].Stage != stageWorkloadPlatform {
		t.Errorf("a version the entry lists: %+v", rows)
	}
}

// An engine added to an installed platform: the plan names the operator, the apply installs it after every other
// component and records it, and the plan has no row after that. The engine is not on sale before the settings say so and an
// apply has succeeded, goes off sale and on again in the same way, and keeps what an operator set in its entry.
func TestApplyAddsADatabaseOperator(t *testing.T) {
	databaseChart(t, "0.7.0")
	p := newPlatform(t, RunApply)
	// The row of the databases provider as the store keeps it, in place of the fake's list of bodies.
	var row map[string]any
	register := p.r.Register
	p.r.Register = func(ctx context.Context, body map[string]any) (string, error) {
		if str(body, "config", "provider") == "dbaas" {
			next, rows := body, []map[string]any{}
			if row != nil {
				rows = append(rows, row)
			}
			if found, err := AdoptProvider(rows, body); err != nil {
				return "", err
			} else if found != nil {
				next = found
			}
			raw, err := json.Marshal(next)
			if err != nil {
				return "", err
			}
			row = nil
			if err := json.Unmarshal(raw, &row); err != nil {
				return "", err
			}
		}
		return register(ctx, body)
	}
	entry := func() string {
		raw, _ := json.Marshal(dig(row, "config", "database", "engines", "mariadb"))
		return string(raw)
	}
	p.upTo(stageSeedPlatform)
	if end := p.until(30); end != "complete" {
		t.Fatalf("the installing run: %s", end)
	}
	_, in, _ := p.state.snapshot()
	if p.seed.obj(mariadbApp) != nil || in.Status.DatabaseEngines != nil {
		t.Fatalf("an installation without the engine: %v", in.Status.DatabaseEngines)
	}
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Spec.Databases = withMariaDB() })
	_, in, _ = p.state.snapshot()
	plan, err := PlanFor(in, "")
	if err != nil || len(plan.Changes) != 1 {
		t.Fatalf("the plan: %+v %v", plan, err)
	}
	c := comp(t, embedded(t), ClusterWorkload, "mariadb-operator")
	if r := plan.Changes[0]; r.Name != c.Name || r.Class != ClassAdded || r.To != c.Chart.Version || r.Stage != stageWorkloadPlatform || r.Wave == nil || *r.Wave != c.Wave ||
		!strings.Contains(r.Impact, "It does not put MariaDB on sale") {
		t.Errorf("the row: %+v", r)
	}
	if entry() != "null" {
		t.Errorf("the provider before the apply: %s", entry())
	}
	p.start(t, "", "")
	if end := p.until(30); end != "complete" {
		t.Fatalf("the apply: %s: %+v", end, p.stage(stageWorkloadPlatform))
	}
	_, in, _ = p.state.snapshot()
	if p.seed.obj(mariadbApp) == nil || !slices.Equal(in.Status.DatabaseEngines, []string{"mariadb"}) ||
		!slices.ContainsFunc(in.Status.Components, func(s ComponentStatus) bool { return s.Name == c.Name && s.Version == c.Chart.Version }) {
		t.Errorf("engines %v, components %+v", in.Status.DatabaseEngines, in.Status.Components)
	}
	if last := p.seed.applied[len(p.seed.applied)-1]; last != ClusterName+"-mariadb-operator@"+c.Chart.Version {
		t.Errorf("the operator is not the last Application applied: %v", p.seed.applied)
	}
	if plan, err := PlanFor(in, ""); err != nil || len(plan.Changes) != 0 {
		t.Errorf("the plan after the apply: %+v %v", plan.Changes, err)
	}
	if want := `{"closed":true,"default":"11.8","replicas":[1,3],"versions":["11.8"]}`; entry() != want {
		t.Errorf("installed and not on sale: %s, want %s", entry(), want)
	}
	// On sale, off again and on again: an apply each, and an operator's own choice of versions and replicas stays.
	dig(row, "config", "database", "engines", "mariadb").(map[string]any)["replicas"] = []any{1.0}
	for _, sale := range []struct {
		spec *DatabasesSpec
		want string
	}{{sellsMariaDB(), `"closed":false`}, {withMariaDB(), `"closed":true`}, {sellsMariaDB(), `"closed":false`}} {
		p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Spec.Databases = sale.spec })
		p.wl.put(mariadbNS, meta("mariadb-operator", nil))
		p.start(t, "", "")
		if end := p.until(30); end != "complete" {
			t.Fatalf("the apply of %+v: %s: %+v", sale.spec, end, p.stage(stageWorkloadPlatform))
		}
		if want := `{` + sale.want + `,"default":"11.8","replicas":[1],"versions":["11.8"]}`; entry() != want {
			t.Errorf("with %+v: %s, want %s", sale.spec, entry(), want)
		}
	}
	// Applied again with its own namespace there: the record says whose it is.
	p.wl.put(mariadbNS, meta("mariadb-operator", nil))
	p.start(t, "", "")
	if end := p.until(30); end != "complete" {
		t.Errorf("an apply over the platform's own operator: %s: %+v", end, p.stage(stageWorkloadPlatform))
	}
}

// An operator that does not come up holds the run at its own wave: every other component is applied and passed.
func TestApplyWaitsForTheDatabaseOperator(t *testing.T) {
	p := newPlatform(t, RunApply)
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Spec.Databases = withMariaDB() })
	p.upTo(stageSeedPlatform)
	p.seed.mu.Lock()
	p.seed.unsynced = map[string]bool{ClusterName + "-mariadb-operator": true}
	p.seed.mu.Unlock()
	for range 10 {
		p.once()
	}
	s := p.stage(stageWorkloadPlatform)
	if s.State == StageDone || !strings.Contains(s.Message, "Waiting for "+ClusterName+"-mariadb-operator") || strings.Contains(s.Message, "-kamaji") {
		t.Fatalf("stage %+v", s)
	}
	// The record is there before the operator is: a run that ends here leaves the engine in the settings.
	if _, in, _ := p.state.snapshot(); !slices.Equal(in.Status.DatabaseEngines, []string{"mariadb"}) {
		t.Errorf("engines %v", in.Status.DatabaseEngines)
	}
}

// An operator installed by hand is not taken over: its namespace, or its CRD when it runs in another one, is there and
// no run made it, so the run stops before any Application of the platform cluster and records nothing.
func TestApplyRefusesAForeignDatabaseOperator(t *testing.T) {
	for name, tc := range map[string]struct{ path, object, want string }{
		"its namespace":     {mariadbNS, "mariadb-operator", "Namespace mariadb-operator is on the platform cluster already"},
		"another namespace": {mariadbCRD, "mariadbs.k8s.mariadb.com", "CustomResourceDefinition mariadbs.k8s.mariadb.com is on the platform cluster already"},
	} {
		t.Run(name, func(t *testing.T) { refusesForeignOperator(t, tc.path, tc.object, tc.want) })
	}
}

func refusesForeignOperator(t *testing.T, path, object, want string) {
	p := newPlatform(t, RunApply)
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Spec.Databases = withMariaDB() })
	p.wl.put(path, meta(object, nil))
	p.upTo(stageSeedPlatform)
	end := p.until(30)
	s := p.stage(stageWorkloadPlatform)
	if end != "fail:"+CodeComponentUnhealthy || !strings.Contains(s.Message, want) {
		t.Fatalf("end %s, stage %+v", end, s)
	}
	_, in, _ := p.state.snapshot()
	if p.seed.obj(mariadbApp) != nil || p.seed.obj(appsPath+ClusterName+"-cilium") != nil || in.Status.DatabaseEngines != nil {
		t.Errorf("the run wrote past the refusal: engines %v, applied %v", in.Status.DatabaseEngines, p.seed.applied)
	}
	// The object gone, a Retry installs it.
	p.wl.mu.Lock()
	delete(p.wl.objs, path)
	p.wl.mu.Unlock()
	p.again(stageWorkloadPlatform)
	if end := p.until(30); end != "complete" || p.seed.obj(mariadbApp) == nil {
		t.Errorf("after the object went: %s: %+v", end, p.stage(stageWorkloadPlatform))
	}
}

// An upgrade run waits between waves and units for the operator of a selected engine that a run installed, as for
// CloudNativePG's, and not for a Deployment in that namespace on a platform without the engine, nor for an operator no
// run has finished installing.
func TestUpgradeWaitsForTheDatabaseOperator(t *testing.T) {
	p := newPlatform(t, RunApply)
	tenants{p}.deployment("mariadb-operator", "mariadb-operator", 0)
	run, in, sec := p.state.snapshot()
	x := &acq{run: run, in: in, sec: sec, from: embedded(t)}
	seed, err := x.seed()
	if err != nil {
		t.Fatal(err)
	}
	wl, err := x.workload(context.Background(), seed)
	if err != nil {
		t.Fatal(err)
	}
	x.bom = embedded(t).For(Spec{})
	if err := x.tenantGate(context.Background(), wl, false); err != nil {
		t.Errorf("without the engine: %v", err)
	}
	x.bom = embedded(t).For(Spec{Databases: withMariaDB()})
	if err := x.tenantGate(context.Background(), wl, false); err != nil {
		t.Errorf("with the engine and no run that installed its operator: %v", err)
	}
	x.in.Status.Components = append(x.in.Status.Components, ComponentStatus{Name: "mariadb-operator", Cluster: ClusterWorkload})
	if err := x.tenantGate(context.Background(), wl, false); err == nil || !strings.Contains(err.Error(), "Operator mariadb-operator/mariadb-operator (0 of 1 replicas available)") {
		t.Errorf("with the engine: %v", err)
	}
	tenants{p}.deployment("mariadb-operator", "mariadb-operator", 1)
	if err := x.tenantGate(context.Background(), wl, false); err != nil {
		t.Errorf("the operator is back: %v", err)
	}
	// Run twice, one works. A run that takes the group from two machines to one passes here before it changes the operator.
	p.wl.put("/apis/apps/v1/deployments/mariadb-operator.mariadb-operator", map[string]any{
		"metadata": map[string]any{"namespace": "mariadb-operator", "name": "mariadb-operator", "generation": 3}, "spec": map[string]any{"replicas": 2},
		"status": map[string]any{"observedGeneration": 3, "replicas": 2, "availableReplicas": 1}})
	if err := x.tenantGate(context.Background(), wl, false); err != nil {
		t.Errorf("one of two pods: %v", err)
	}
	// CloudNativePG's and Kamaji's hold the run as before.
	for _, ns := range []string{"cnpg-system", "kamaji-system"} {
		p.wl.put("/apis/apps/v1/deployments/"+ns+".twice", map[string]any{
			"metadata": map[string]any{"namespace": ns, "name": "twice", "generation": 3}, "spec": map[string]any{"replicas": 2},
			"status": map[string]any{"observedGeneration": 3, "replicas": 2, "availableReplicas": 1}})
		if err := x.tenantGate(context.Background(), wl, false); err == nil || !strings.Contains(err.Error(), "Operator "+ns+"/twice (1 of 2 replicas available)") {
			t.Errorf("one of two pods in %s: %v", ns, err)
		}
	}
}

// An upgrade that is the first run to install an operator does not count it among what the tenants had: with its
// Deployment down, the looks after the first, the deadline and a Retry all reach the operator's own wave, where the run
// applies its Application again and names it.
func TestUpgradeThatInstallsADatabaseOperatorReachesItsWave(t *testing.T) {
	op := *comp(t, embedded(t), ClusterWorkload, "mariadb-operator")
	p, _, _ := upgrading(t)
	cur, err := Current()
	if err != nil {
		t.Fatal(err)
	}
	cur.BOM.Components = append(cur.BOM.Components, op)
	cur.BOM.TenantCharts.Database.Version = "0.7.0" // with it the engine could be on sale
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Spec.Databases = withMariaDB() })
	p.seed.unsynced[ClusterName+"-"+op.Name] = true
	waits := func(when string) {
		t.Helper()
		if end := p.until(30); end != "defer:waiting_workload_platform" {
			t.Fatalf("%s: end %s: %+v", when, end, p.stage(stageWorkloadPlatform))
		}
		if s := p.stage(stageWorkloadPlatform); s.Code != CodeComponentUnhealthy || !strings.Contains(s.Message, "Waiting for "+ClusterName+"-"+op.Name) {
			t.Fatalf("%s: stage %+v", when, s)
		}
	}
	waits("the look that applies the operator")
	tenants{p}.deployment(op.Namespace, op.Name, 0) // what its Application made
	waits("the next look")
	p.mutate(func(run *Run, _ *Installation, _ *Secrets) {
		for i := range run.Stages {
			if past := time.Now().Add(-time.Second); run.Stages[i].ID == stageWorkloadPlatform {
				run.Stages[i].Deadline = &past
			}
		}
	})
	if end := p.once(); end != "fail:"+CodeComponentUnhealthy {
		t.Fatalf("after the deadline: %s: %+v", end, p.stage(stageWorkloadPlatform))
	}
	p.start(t, "", "")
	waits("the Retry")
	if want := ClusterName + "-" + op.Name + "@" + op.Chart.Version; !slices.Contains(p.appliedRevisions(), want) {
		t.Errorf("the Retry did not apply %s: %v", want, p.appliedRevisions())
	}
	delete(p.seed.unsynced, ClusterName+"-"+op.Name)
	tenants{p}.deployment(op.Namespace, op.Name, 1)
	if end := p.until(30); end != "complete" {
		t.Fatalf("the operator is up: %s: %+v", end, p.stage(stageWorkloadPlatform))
	}
	if _, in, _ := p.state.snapshot(); version(in, ClusterWorkload, op.Name) != op.Chart.Version {
		t.Errorf("components %+v", in.Status.Components)
	}
	// Nobody asked to sell the engine, so the upgrade does not.
	for _, body := range p.registers {
		if e := dig(body, "config", "database", "engines", "mariadb"); e != nil && dig(e, "closed") != true {
			t.Errorf("the upgrade put the engine on sale: %v", e)
		}
	}
	if last := p.registers[len(p.registers)-1]; dig(last, "config", "database", "engines", "mariadb", "closed") != true {
		t.Errorf("the entry after the upgrade: %v", dig(last, "config", "database", "engines"))
	}
}

// An upgrade gives the customers' CloudNativePG databases a short next restart before its first wave: 5 seconds for open
// connections, and with several instances a switchover, each only where the field has CloudNativePG's default and each by
// itself (own set its timeout by hand and still gets the switchover). TCP keepalive goes on where the Cluster names
// none of it, and the limit of the log kept for a replica on one that has replicas and backups and names none. Only a database of the product is written to, and
// an apply that is no upgrade writes to none.
func TestUpgradeShortensDatabaseStopsFirst(t *testing.T) {
	const clusters = "/apis/postgresql.cnpg.io/v1/namespaces/pc-db-1/clusters/"
	names := []string{"unset", "default", "nobackup", "own", "manual", "foreign"}
	plugins := []any{map[string]any{"name": "barman-cloud.cloudnative-pg.io", "isWALArchiver": true}}
	put := func(p *platform) {
		for name, spec := range map[string]map[string]any{
			"unset":    {"instances": 0.0},
			"default":  {"instances": 3.0, "smartShutdownTimeout": 180.0, "primaryUpdateMethod": "restart", "storage": map[string]any{"size": "20Gi"}, "plugins": plugins},
			"nobackup": {"instances": 3.0, "smartShutdownTimeout": 5.0, "primaryUpdateMethod": "switchover", "storage": map[string]any{"size": "20Gi"}},
			"own": {"instances": 3.0, "smartShutdownTimeout": 60.0, "storage": map[string]any{"size": "20Gi"}, "plugins": plugins,
				"postgresql": map[string]any{"parameters": map[string]any{"max_slot_wal_keep_size": "1GB"}}},
			"manual": {"instances": 1.0, "smartShutdownTimeout": 60.0, "primaryUpdateMethod": "restart", "storage": map[string]any{"size": "20Gi"}, "plugins": plugins,
				"postgresql": map[string]any{"parameters": map[string]any{"tcp_keepalives_idle": "300", "work_mem": "8MB"}}},
			"foreign": {"instances": 3.0, "smartShutdownTimeout": 180.0},
		} {
			c := meta(name, map[string]any{"app.kubernetes.io/managed-by": "proxcloud"})
			c["metadata"].(map[string]any)["namespace"], c["spec"] = "pc-db-1", spec
			if name == "foreign" {
				delete(c["metadata"].(map[string]any), "labels")
			}
			p.wl.put(clusters+name, c)
		}
	}
	stops := func(p *platform) string {
		var out []string
		for _, name := range names {
			c := p.wl.obj(clusters + name)
			params := dig(c, "spec", "postgresql", "parameters")
			one := strings.TrimSuffix(fmt.Sprintf("%v %v %v/%v", dig(c, "spec", "smartShutdownTimeout"), dig(c, "spec", "primaryUpdateMethod"),
				dig(params, "tcp_keepalives_idle"), dig(params, "tcp_keepalives_count")), " <nil>/<nil>")
			if limit := dig(params, "max_slot_wal_keep_size"); limit != nil {
				one += fmt.Sprint(" ", limit)
			}
			out = append(out, one)
		}
		return strings.Join(out, ", ")
	}
	waves := func(p *platform) []string {
		return slices.DeleteFunc(p.appliedRevisions(), func(r string) bool { return !strings.HasPrefix(r, ClusterName+"-") })
	}
	const before = "<nil> <nil>, 180 restart, 5 switchover, 60 <nil> 1GB, 60 restart 300/<nil>, 180 <nil>"
	const after = "5 <nil> 60/3, 5 switchover 60/3 5120MB, 5 switchover 60/3, 60 switchover 60/3 1GB, 60 restart 300/3, 180 <nil>"

	p := newPlatform(t, RunApply)
	put(p)
	p.upTo(stageSeedPlatform)
	if end := p.until(30); end != "complete" || stops(p) != before {
		t.Fatalf("an apply that is no upgrade: %s, %s", end, stops(p))
	}

	p, _, _ = upgrading(t)
	put(p)
	broken := denial{http.StatusInternalServerError, "failed calling webhook"}
	p.wl.refuse = map[string]denial{"PATCH " + clusters + "unset": broken}
	if end := p.until(3); end != "defer:retry_workload_platform" || len(waves(p)) != 0 || !strings.Contains(p.stage(stageWorkloadPlatform).Message, "pc-db-1/unset") {
		t.Fatalf("a patch that fails: %s, applied %v: %+v", end, waves(p), p.stage(stageWorkloadPlatform))
	}
	p.wl.refuse = nil
	if end := p.until(30); end != "complete" || stops(p) != after || len(waves(p)) == 0 {
		t.Fatalf("the upgrade: %s, %s, applied %v: %+v", end, stops(p), waves(p), p.stage(stageWorkloadPlatform))
	}

	// The operator admits the patch: one that was down before the upgrade must not keep the run from repairing it. Its
	// wave brings it back, and the same look then asks again.
	p, _, _ = upgrading(t)
	put(p)
	tenants{p}.cnpg(0)
	down := map[string]denial{}
	for _, name := range names {
		down["PATCH "+clusters+name] = broken
	}
	p.wl.refuse = down
	p.seed.argo = func(app map[string]any) map[string]map[string]any {
		if str(app, "metadata", "name") == "pc-platform-cnpg" {
			p.wl.mu.Lock()
			defer p.wl.mu.Unlock()
			p.wl.refuse = nil
		}
		return nil
	}
	if end := p.once(); end != "complete" || stops(p) != after {
		t.Fatalf("with the operator down before: %s, %s: %+v", end, stops(p), p.stage(stageWorkloadPlatform))
	}

	// Back, and it still refuses: the run says so and does not count as done.
	p, _, _ = upgrading(t)
	put(p)
	tenants{p}.cnpg(0)
	p.wl.refuse = down
	if end := p.until(3); end != "defer:retry_workload_platform" || !slices.Contains(waves(p), "pc-platform-cnpg@0.29.1") || !strings.Contains(p.stage(stageWorkloadPlatform).Message, "database pc-db-1/") {
		t.Fatalf("with an operator that keeps refusing: %s, applied %v: %+v", end, waves(p), p.stage(stageWorkloadPlatform))
	}
}
