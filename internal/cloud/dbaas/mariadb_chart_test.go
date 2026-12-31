package dbaas

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// mariaDBChart renders a MariaDB and returns its objects by "Kind name-without-the-id".
func mariaDBChart(t *testing.T, version string, instances int, change func(cfg *Config, values map[string]any)) map[string]map[string]any {
	t.Helper()
	cfg, spec := testConfig(), chartSpec(EngineMariaDB, instances)
	spec.Version, spec.MemoryGiB, spec.StorageGiB = version, 4, 40
	cfg.Backup = BackupConfig{Endpoint: "https://s3.example.com", Bucket: "backups"}
	values := BuildValues(cfg, spec)
	values["databases"] = []any{map[string]any{"name": "shop"}}
	values["users"] = []any{map[string]any{"name": "shop_writer", "databases": []any{"shop"}}}
	if change != nil {
		change(&cfg, values)
	}
	out := map[string]map[string]any{}
	for _, d := range renderChart(t, values) {
		out[digStr(d, "kind")+" "+strings.TrimPrefix(digStr(d, "metadata", "name"), spec.ID)] = d
	}
	return out
}

// myCnf reads spec.myCnf of a rendered MariaDB, and fails on a setting that is there twice.
func myCnf(t *testing.T, db map[string]any) map[string]string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(digStr(db, "spec", "myCnf")), "\n")
	if lines[0] != "[mariadb]" {
		t.Fatalf("myCnf is %q", lines)
	}
	out := map[string]string{}
	for _, l := range lines[1:] {
		k, v, _ := strings.Cut(l, "=")
		if _, twice := out[k]; twice {
			t.Errorf("%s is there twice", k)
		}
		out[k] = v
	}
	return out
}

// The number of connections is max_connections and nothing before it (chart 0.7.0): no limit on app or on a customer's own
// user, where the operator has 20 and 10, and a proxy that takes as many as max_connections can be set to.
func TestChartMariaDBConnections(t *testing.T) {
	objects := mariaDBChart(t, "11.8", 3, nil)
	for user, want := range map[string]map[string]any{
		// name, host and the reference are the ones the operator makes this object with; the first two cannot change.
		"-user":          {"name": "app", "host": "%", "secret": "pc-d-abc12345-auth"},
		"-u-shop-writer": {"name": "shop_writer", "host": "%", "secret": "pc-d-abc12345-u-shop-writer"},
	} {
		u := objects["User "+user]
		got := map[string]any{"name": digStr(u, "spec", "name"), "host": digStr(u, "spec", "host"), "secret": digStr(u, "spec", "passwordSecretKeyRef", "name")}
		if asJSON(t, got) != asJSON(t, want) || dig(u, "spec", "maxUserConnections") != 0 {
			t.Errorf("the User %s is %v", user, u)
		}
		if wave := digStr(u, "metadata", "annotations", "argocd.argoproj.io/sync-wave"); wave != "1" {
			t.Errorf("the User %s is in wave %q: before the database is ready the operator has not made it", user, wave)
		}
	}
	most := slices.IndexFunc(ParamsFor(EngineMariaDB), func(p Param) bool { return p.Name == "max_connections" })
	if cfg := digStr(objects["ConfigMap -haproxy"], "data", "haproxy.cfg"); !strings.Contains(cfg, "\n  maxconn "+ParamsFor(EngineMariaDB)[most].Max+"\n") {
		t.Errorf("the proxy does not take the %s connections that max_connections can be set to:\n%s", ParamsFor(EngineMariaDB)[most].Max, cfg)
	} else if strings.Contains(cfg, "tune.") {
		t.Errorf("a fixed size of the network buffers slows a load from afar down, from 10 ms away to 8 MiB a second instead of 300:\n%s", cfg)
	}
}

// The settings a MariaDB has without its owner (chart 0.7.0): half its memory for the buffer pool, and with several
// instances and backups binary logs that go after three days or at a fifth of the disk. The limit in size has the prefix
// with which an older server starts although it does not know it. Without backups the logs stay as on 0.6.4: nothing could
// make a replica again that needs one of them. What the owner sets stays.
func TestChartMariaDBSettings(t *testing.T) {
	for _, version := range chartVersions[EngineMariaDB] {
		one, three := myCnf(t, mariaDBChart(t, version, 1, nil)["MariaDB "]), myCnf(t, mariaDBChart(t, version, 3, nil)["MariaDB "])
		if want := map[string]string{"innodb_buffer_pool_size": "2048M"}; asJSON(t, one) != asJSON(t, want) {
			t.Errorf("%s, one instance: %v", version, one)
		}
		if want := map[string]string{"innodb_buffer_pool_size": "2048M", "binlog_expire_logs_seconds": "259200", "max_binlog_size": "128M", "loose_max_binlog_total_size": "8192M"}; asJSON(t, three) != asJSON(t, want) {
			t.Errorf("%s, three instances: %v", version, three)
		}
		bare := mariaDBChart(t, version, 3, func(_ *Config, values map[string]any) { values["backup"] = map[string]any{"enabled": false} })["MariaDB "]
		if got := myCnf(t, bare); asJSON(t, got) != asJSON(t, one) || dig(bare, "spec", "replication", "replica") != nil {
			t.Errorf("%s, three instances without backups: %v, %v", version, got, dig(bare, "spec", "replication"))
		}
	}
	db := mariaDBChart(t, "11.8", 3, func(_ *Config, values map[string]any) {
		values["mariadb"] = map[string]any{"parameters": map[string]any{"innodb_buffer_pool_size": "1G", "max_connections": "300"}}
	})["MariaDB "]
	if got := myCnf(t, db); got["innodb_buffer_pool_size"] != "1G" || got["max_connections"] != "300" || got["binlog_expire_logs_seconds"] != "259200" {
		t.Errorf("with settings of the owner: %v", got)
	}
	// The system tables follow a newer series. The operator's helpers in the pods do not follow a newer operator by themselves:
	// that would restart every database with an upgrade of the platform.
	if got := asJSON(t, dig(db, "spec", "updateStrategy")); got != `{"mariadbAutoUpgradeEnabled":true}` {
		t.Errorf("updateStrategy %s", got)
	}
}

func TestChartMariaDBPlugins(t *testing.T) {
	for _, instances := range []int{1, 3} {
		t.Run(fmt.Sprint(instances), func(t *testing.T) {
			configure := func(legacy bool, plugins []string) func(*Config, map[string]any) {
				return func(_ *Config, values map[string]any) {
					block := map[string]any{"localesPlugin": legacy, "parameters": map[string]string{"max_connections": "300"}}
					if plugins != nil {
						block["plugins"] = plugins
					}
					values["mariadb"] = block
					values["scheduling"] = map[string]any{"nodeSelector": map[string]string{"env": "database"}}
				}
			}
			render := func(legacy bool, plugins []string) map[string]map[string]any {
				return mariaDBChart(t, "11.8", instances, configure(legacy, plugins))
			}
			before := render(false, nil)
			legacy := render(true, nil)
			if !reflect.DeepEqual(legacy, render(false, []string{"locales"})) {
				t.Fatal("legacy setting and locales profile disagree")
			}
			if got := myCnf(t, legacy["MariaDB "])["plugin_load_add"]; got != "locales" {
				t.Fatalf("legacy startup option = %q", got)
			}
			after := render(true, []string{"query_response_time", "metadata_lock_info"})
			db := after["MariaDB "]
			params := myCnf(t, db)
			if params["plugin_load_add"] != "locales;metadata_lock_info;query_response_time" || params["max_connections"] != "300" ||
				params["query_response_time_stats"] != "ON" || dig(db, "spec", "replicas") != instances || digStr(db, "spec", "image") != mariaDBPluginImage {
				t.Fatalf("plugin config: %v; replicas: %v", params, dig(db, "spec", "replicas"))
			}
			selector := dig(db, "spec", "nodeSelector").(map[string]any)
			if selector["kubernetes.io/arch"] != "amd64" || selector["env"] != "database" || len(selector) != 2 {
				t.Fatalf("nodeSelector = %v", selector)
			}
			check := dig(db, "spec", "sidecarContainers").([]any)[0].(map[string]any)
			args := check["args"].([]any)
			if check["name"] != "plugin-check" || args[2] != "locales,metadata_lock_info,query_response_time" ||
				args[3] != "LOCALES,METADATA_LOCK_INFO,QUERY_RESPONSE_TIME,QUERY_RESPONSE_TIME_AUDIT,QUERY_RESPONSE_TIME_READ,QUERY_RESPONSE_TIME_READ_WRITE,QUERY_RESPONSE_TIME_WRITE" {
				t.Fatalf("probe profile: %v", args[1:])
			}
			removed := render(false, []string{})["MariaDB "]
			removedArgs := dig(removed, "spec", "sidecarContainers").([]any)[0].(map[string]any)["args"].([]any)
			if removedArgs[2] != "" || removedArgs[3] != "" || !reflect.DeepEqual(myCnf(t, removed), myCnf(t, before["MariaDB "])) {
				t.Fatal("empty profile must remove startup options but still verify removal")
			}
			delete(selector, "kubernetes.io/arch")
			spec := db["spec"].(map[string]any)
			delete(spec, "sidecarContainers")
			spec["myCnf"] = dig(before["MariaDB "], "spec", "myCnf")
			if asJSON(t, after) != asJSON(t, before) {
				t.Fatal("opt-in changed resources beyond the selector, startup options and per-instance check")
			}
		})
	}
}

func TestChartMariaDBPluginsRejectUnsupportedValues(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	for _, tc := range []struct {
		name, engine, version, arch, want string
		legacy, plugins                   any
		parameters                        map[string]string
	}{
		{name: "other engine", engine: EnginePostgreSQL, version: "18", legacy: true, want: "require the MariaDB engine"},
		{name: "other series", engine: EngineMariaDB, version: "11.4", legacy: true, want: "require the chart's verified MariaDB 11.8.10 image"},
		{name: "other architecture", engine: EngineMariaDB, version: "11.8", arch: "arm64", legacy: true, want: "require kubernetes.io/arch=amd64"},
		{name: "nonboolean legacy", engine: EngineMariaDB, version: "11.8", legacy: "true", want: "must be true or false"},
		{name: "arbitrary plugin", engine: EngineMariaDB, version: "11.8", plugins: []string{"auth_ed25519"}, want: "unsupported plugin profile"},
		{name: "non-list", engine: EngineMariaDB, version: "11.8", plugins: "locales", want: "must be a list"},
		{name: "duplicates", engine: EngineMariaDB, version: "11.8", plugins: []string{"locales", "locales"}, want: "duplicate plugin profile"},
		{name: "load reset", engine: EngineMariaDB, version: "11.8", legacy: true, parameters: map[string]string{"plugin-load": "auth_ed25519"}, want: "cannot be combined with plugin startup settings"},
		{name: "disable alias", engine: EngineMariaDB, version: "11.8", legacy: true, parameters: map[string]string{"loose_skip_locales": "1"}, want: "cannot be combined with plugin startup settings"},
		{name: "statistics alias", engine: EngineMariaDB, version: "11.8", plugins: []string{"query_response_time"}, parameters: map[string]string{"loose-query_response_time_stats": "OFF"}, want: "cannot be combined with plugin startup settings"},
		{name: "extra line", engine: EngineMariaDB, version: "11.8", legacy: true, parameters: map[string]string{"max_connections": "300\nplugin_load=auth_ed25519"}, want: "cannot be combined with plugin startup settings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := BuildValues(testConfig(), testSpec(tc.engine, tc.version))
			block := map[string]any{"plugins": tc.plugins, "parameters": tc.parameters}
			if tc.legacy != nil {
				block["localesPlugin"] = tc.legacy
			}
			values["mariadb"] = block
			if tc.arch != "" {
				values["scheduling"] = map[string]any{"nodeSelector": map[string]string{"kubernetes.io/arch": tc.arch}}
			}
			cmd := exec.CommandContext(t.Context(), helm, "template", "t", chartDir, "-f", "-")
			cmd.Stdin = strings.NewReader(asJSON(t, values))
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), tc.want) {
				t.Fatalf("helm template = %v, %s; want %q", err, out, tc.want)
			}
		})
	}
}

// Every copy of a backup, a restore or a replica's repair on a machine's system disk has a limit (chart 0.7.0). Each job
// asks for all the room of the provider (mariadb.stagingGi), so one runs after the other, and a backup may take 45 % of it,
// so that it can be restored within it. The repair is there for several instances with backups only. Its template is in
// the MariaDB's sync wave: ArgoCD applies a later one only once the MariaDB is ready, and with a broken replica it never is
// before the operator has the template.
func TestChartMariaDBStaging(t *testing.T) {
	type limit struct{ request, limit, volume string }
	jobs := func(instances, staging int, backups bool) (map[string]limit, map[string]map[string]any) {
		objects := mariaDBChart(t, "11.8", instances, func(cfg *Config, values map[string]any) {
			cfg.MariaDBStagingGi = staging
			cfg.setStaging(values)
			values["backup"].(map[string]any)["enabled"] = backups
		})
		got := map[string]limit{}
		read := func(job string, resources, volume any) {
			r, _ := resources.(map[string]any)
			got[job] = limit{digStr(r, "requests", "ephemeral-storage"), digStr(r, "limits", "ephemeral-storage"), fmt.Sprint(volume)}
			if digStr(r, "limits", "memory") == "" || digStr(r, "limits", "cpu") == "" {
				t.Errorf("%s has no limit of memory or CPU: %v", job, r)
			}
		}
		for _, o := range objects {
			if o["kind"] == "PhysicalBackup" {
				job := "backup"
				if dig(o, "spec", "schedule", "suspend") == true {
					job = "repair"
					if dig(o, "spec", "schedule", "cron") != nil || dig(o, "spec", "schedule", "onDemand") != nil || dig(o, "spec", "schedule", "immediate") != false {
						t.Errorf("the template takes backups: %v", dig(o, "spec", "schedule"))
					}
					wave := func(o map[string]any) string {
						w, _ := dig(o, "metadata", "annotations").(map[string]any)["argocd.argoproj.io/sync-wave"].(string)
						return cmp.Or(w, "0")
					}
					if wave(o) != wave(objects["MariaDB "]) {
						t.Errorf("the template is in wave %s, the MariaDB in %s", wave(o), wave(objects["MariaDB "]))
					}
				}
				read(job, dig(o, "spec", "resources"), dig(o, "spec", "stagingStorage", "volume", "emptyDir", "sizeLimit"))
				if o["spec"].(map[string]any)["timeout"] != "12h" {
					t.Errorf("%s: timeout %v", job, dig(o, "spec", "timeout"))
				}
				// A job that is killed must not leave the replica that it reads stopped, and must fit on a machine that is full.
				if args, _ := dig(o, "spec", "args").([]any); !slices.Contains(args, any("--skip-safe-slave-backup")) || dig(o, "spec", "resources", "requests", "memory") != "1Mi" {
					t.Errorf("%s: args %v, asks for %v", job, args, dig(o, "spec", "resources", "requests"))
				}
			}
		}
		if replica, _ := dig(objects["MariaDB "], "spec", "replication", "replica").(map[string]any); replica != nil {
			if dig(replica, "recovery", "enabled") != true {
				t.Errorf("the repair is off: %v", replica)
			}
			// Without it a primary that is left alone takes back answered commits after a power cut.
			if on := dig(objects["MariaDB "], "spec", "replication", "syncBinlog"); fmt.Sprint(on) != "1" {
				t.Errorf("a commit is answered before its log is on the disk: syncBinlog %v", on)
			}
			asks, _ := dig(replica, "bootstrapFrom", "restoreJob", "resources").(map[string]any)
			read("repair's restore", asks, "")
			// The replica's pod stays on the machine, with its room, while the job runs beside it.
			if digStr(asks, "requests", "memory") != "1Mi" {
				t.Errorf("a repair needs the room of the database twice: %v", asks)
			}
		}
		return got, objects
	}
	got, _ := jobs(3, 0, true) // the chart's own figure, for a disk of 40 GiB
	if want := map[string]limit{"backup": {"20Gi", "20Gi", "9216Mi"}, "repair": {"20Gi", "20Gi", "20480Mi"}, "repair's restore": {"20Gi", "20Gi", ""}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("three instances: %v", got)
	}
	if got, _ = jobs(1, 80, true); fmt.Sprint(got) != fmt.Sprint(map[string]limit{"backup": {"80Gi", "80Gi", "36864Mi"}}) {
		t.Errorf("one instance on machines with 160 GiB: %v", got)
	}
	// The jobs of a backup run on the machine of an instance, behind the same taints. Without any nothing is written.
	taint := `[{"effect":"NoSchedule","key":"dedicated","operator":"Exists"}]`
	for _, want := range []string{taint, "null"} {
		for name, o := range mariaDBChart(t, "11.8", 3, func(_ *Config, values map[string]any) {
			if want == taint {
				values["scheduling"] = map[string]any{"tolerations": []any{map[string]any{"key": "dedicated", "operator": "Exists", "effect": "NoSchedule"}}}
			}
		}) {
			if k := digStr(o, "kind"); (k == "PhysicalBackup" || k == "MariaDB") && asJSON(t, dig(o, "spec", "tolerations")) != want {
				t.Errorf("%s has the tolerations %s, want %s", name, asJSON(t, dig(o, "spec", "tolerations")), want)
			}
		}
	}
	if got, objects := jobs(3, 80, false); len(got) != 0 || dig(objects["MariaDB "], "spec", "replication", "enabled") != true {
		t.Errorf("without backups: %v", got)
	}
}

// A proxy asks a machine for little, so that one that moves leaves an instance there the room it needs to come back
// (chart 0.7.3). The portal sets none of it. A key of the charts before, where somebody set it, is still the request and the
// limit, a 0 too. Values kept from such a chart (helm --reuse-values) have its two keys and no resources.
func TestChartMariaDBProxyResources(t *testing.T) {
	for name, c := range map[string]struct {
		set  map[string]any
		want string
	}{
		"nothing set":              {nil, `{"limits":{"cpu":"2","memory":"3Gi"},"requests":{"cpu":"100m","memory":"64Mi"}}`},
		"the old memoryGi":         {map[string]any{"memoryGi": 2}, `{"limits":{"cpu":"2","memory":"2Gi"},"requests":{"cpu":"100m","memory":"2Gi"}}`},
		"the old cpu":              {map[string]any{"cpu": 1}, `{"limits":{"cpu":"1","memory":"3Gi"},"requests":{"cpu":"1","memory":"64Mi"}}`},
		"both old ones":            {map[string]any{"cpu": "250m", "memoryGi": 0.5}, `{"limits":{"cpu":"250m","memory":"0.5Gi"},"requests":{"cpu":"250m","memory":"0.5Gi"}}`},
		"the old memoryGi is 0":    {map[string]any{"memoryGi": 0}, `{"limits":{"cpu":"2","memory":"0Gi"},"requests":{"cpu":"100m","memory":"0Gi"}}`},
		"the old cpu is 0":         {map[string]any{"cpu": 0}, `{"limits":{"cpu":"0","memory":"3Gi"},"requests":{"cpu":"0","memory":"64Mi"}}`},
		"the old ones are null":    {map[string]any{"cpu": nil, "memoryGi": nil}, `{"limits":{"cpu":"2","memory":"3Gi"},"requests":{"cpu":"100m","memory":"64Mi"}}`},
		"values kept from 0.7.2":   {map[string]any{"cpu": "250m", "memoryGi": 1, "resources": nil}, `{"limits":{"cpu":"250m","memory":"1Gi"},"requests":{"cpu":"250m","memory":"1Gi"}}`},
		"one new key":              {map[string]any{"resources": map[string]any{"requests": map[string]any{"memory": "96Mi"}}}, `{"limits":{"cpu":"2","memory":"3Gi"},"requests":{"cpu":"100m","memory":"96Mi"}}`},
		"an old key and a new one": {map[string]any{"memoryGi": 0, "resources": map[string]any{"requests": map[string]any{"cpu": "50m", "memory": "96Mi"}}}, `{"limits":{"cpu":"2","memory":"0Gi"},"requests":{"cpu":"50m","memory":"0Gi"}}`},
	} {
		objects := mariaDBChart(t, "11.8", 3, func(_ *Config, values map[string]any) {
			if c.set != nil {
				values["mariadb"] = map[string]any{"haproxy": c.set}
			}
		})
		containers := dig(objects["Deployment -haproxy"], "spec", "template", "spec", "containers").([]any)
		if got := asJSON(t, containers[0].(map[string]any)["resources"]); got != c.want {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// The pods that clients connect to leave a lost machine after 30 seconds and not after Kubernetes' 300 (chart 0.7.3): MariaDB's
// proxies and the FerretDB frontend. What the site sets stays, and for a key it sets itself for NoExecute there is no second
// one. Kubernetes takes the first toleration that fits, so one for every taint does not hold them there.
func TestChartProxiesLeaveALostMachine(t *testing.T) {
	const notReady, unreachable = "node.kubernetes.io/not-ready", "node.kubernetes.io/unreachable"
	own := func(key string) map[string]any {
		return map[string]any{"key": key, "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 30}
	}
	dedicated := map[string]any{"key": "dedicated", "operator": "Equal", "value": "database", "effect": "NoSchedule"}
	every := map[string]any{"operator": "Exists"}
	longer := map[string]any{"key": unreachable, "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 90}
	noEffect := map[string]any{"key": notReady, "operator": "Exists"}
	schedule := map[string]any{"key": notReady, "operator": "Exists", "effect": "NoSchedule"}
	for name, c := range map[string]struct{ site, want []any }{
		"nothing set":                       {nil, []any{own(notReady), own(unreachable)}},
		"another taint":                     {[]any{dedicated}, []any{own(notReady), own(unreachable), dedicated}},
		"every taint":                       {[]any{every}, []any{own(notReady), own(unreachable), every}},
		"one of the two":                    {[]any{dedicated, longer}, []any{own(notReady), dedicated, longer}},
		"one of the two without an effect":  {[]any{noEffect}, []any{own(unreachable), noEffect}},
		"one of the two for new pods alone": {[]any{schedule}, []any{own(notReady), own(unreachable), schedule}},
		"both":                              {[]any{longer, noEffect}, []any{longer, noEffect}},
	} {
		for _, engine := range []string{EngineMariaDB, EngineFerretDB} {
			for _, instances := range []int{1, 3} {
				values, found := BuildValues(testConfig(), chartSpec(engine, instances)), 0
				values["scheduling"] = map[string]any{"nodeSelector": map[string]any{"pool": "database"}, "tolerations": c.site}
				for _, d := range renderChart(t, values) {
					if d["kind"] != "Deployment" {
						continue
					}
					found++
					pod := dig(d, "spec", "template", "spec").(map[string]any)
					if got := asJSON(t, pod["tolerations"]); got != asJSON(t, c.want) || asJSON(t, pod["nodeSelector"]) != `{"pool":"database"}` {
						t.Errorf("%s, %s, %d instances: the tolerations are %s, the node selector %v", name, engine, instances, got, pod["nodeSelector"])
					}
				}
				if found != 1 {
					t.Errorf("%s has %d Deployments", engine, found)
				}
			}
		}
	}
}

// The two proxies of a MariaDB go to two machines where they can (chart 0.7.3): without a rule both went to the emptier one of
// two. By the machine too, because a node without the zone's label counts for no zone. The rule is a soft one, also
// where the instances have a hard one: on one machine a hard one keeps the second proxy Pending. Without matchLabelKeys the
// proxies that an update replaces count too, and both new ones could go to one of two machines.
func TestChartMariaDBProxiesApart(t *testing.T) {
	term := func(key string) string {
		return `{"podAffinityTerm":{"labelSelector":{"matchLabels":{"app.kubernetes.io/instance":"pc-d-abc12345","app.kubernetes.io/name":"mariadb-haproxy"}},` +
			`"matchLabelKeys":["pod-template-hash"],"topologyKey":"` + key + `"},"weight":100}`
	}
	const machine, zone = "kubernetes.io/hostname", "topology.kubernetes.io/zone"
	for _, c := range []struct {
		zoneKey   string
		instances int
		want      string
	}{
		{machine, 3, `{"podAntiAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[` + term(machine) + `]}}`},
		{zone, 3, `{"podAntiAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[` + term(machine) + `,` + term(zone) + `]}}`},
		{zone, 1, `null`},
	} {
		for _, strictness := range []string{"required", "preferred"} {
			objects := mariaDBChart(t, "11.8", c.instances, func(_ *Config, values map[string]any) {
				values["scheduling"] = map[string]any{"zoneKey": c.zoneKey, "antiAffinity": strictness}
			})
			if got := asJSON(t, dig(objects["Deployment -haproxy"], "spec", "template", "spec", "affinity")); got != c.want {
				t.Errorf("%s, %d instances, %s: %s", c.zoneKey, c.instances, strictness, got)
			}
		}
	}
}

// MariaDB and its proxy are named by tag and digest where a new database can get them. The operator reads the version from
// the tag.
func TestChartMariaDBImages(t *testing.T) {
	pinned := regexp.MustCompile(`^docker\.io/library/mariadb:[0-9.]+@sha256:[0-9a-f]{64}$`)
	const proxy = "docker.io/library/haproxy:3.0.35-alpine@sha256:64918ebfb847619ea5017d8fda99a4da860684a1f02e371b56ae4b686298f174"
	for _, version := range []string{"11.4", "11.8"} {
		objects := mariaDBChart(t, version, 1, nil)
		if image := digStr(objects["MariaDB "], "spec", "image"); !pinned.MatchString(image) {
			t.Errorf("%s: %q", version, image)
		}
		containers := dig(objects["Deployment -haproxy"], "spec", "template", "spec", "containers").([]any)
		if image := digStr(containers[0].(map[string]any), "image"); image != proxy {
			t.Errorf("%s: HAProxy image %q, want %q", version, image, proxy)
		}
	}
}

// Chart 0.7.0 is MariaDB's: every other engine renders the objects of 0.6.4, so that nothing of theirs restarts with it. A
// later chart that means to change one replaces its sum here, which is printed. FerretDB's is that of 0.7.3, where its
// frontend leaves a lost machine early; its instances are as before. MySQL's is 0.8.0: its LB Service now selects the
// operator's proxies (component=proxy) instead of pods that do not exist, and its policy admits the backup Jobs.
// OpenSearch's and Kafka's are 0.8.2: their policy no longer opens the peer ports to every pod.
func TestChartOtherEnginesRenderAsOn064(t *testing.T) {
	for engine, want := range map[string]string{
		EnginePostgreSQL: "e42696c3f32fbf8d", EngineMySQL: "148a6563053eb2b9", EngineValkey: "5d2032c7e4abad51",
		EngineFerretDB: "831ffa6696bc3648", EngineOpenSearch: "e1332601039fd312", EngineKafka: "4e09057de8a88603",
	} {
		raw := ""
		for _, instances := range []int{1, 3} {
			for _, backups := range []bool{true, false} {
				cfg := testConfig()
				cfg.Backup = BackupConfig{Endpoint: "https://s3.example.com", Bucket: "backups"}
				values := BuildValues(cfg, chartSpec(engine, instances))
				if b, ok := values["backup"].(map[string]any); ok {
					b["enabled"] = backups
				}
				raw += asJSON(t, renderChart(t, values))
			}
		}
		raw = regexp.MustCompile(`"helm\.sh/chart":"[^"]*"`).ReplaceAllString(raw, "")
		if got := fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))[:16]; got != want {
			t.Errorf("%s renders other objects than on 0.6.4: %s", engine, got)
		}
	}
}

// What the portal says of a larger disk (storage_restarts) is what the chart does: it restarts a MariaDB when the settings of
// the server change with the size. Whatever the customer's backup policy reads: a location with another store makes that
// "unavailable", and the database keeps its backups and the limit.
func TestMariaDBGrowthRestartsAreSaid(t *testing.T) {
	said := func(svc *Service, spec DatabaseSpec, app map[string]any) (bool, map[string]any) {
		db := databaseData(app, &databaseSource{svc: svc, projectID: spec.ProjectID, dbID: spec.ID})["database"].(map[string]any)
		policy, _ := db["backup"].(map[string]any)
		return db["storage_restarts"] == true, policy
	}
	svc, api, spec, values := mariaDB(t, "0.7.0", nil)
	app := api.apps[key("argocd", spec.ID)]
	backup := plainJSON(values()["backup"])
	settings := func(size int) string {
		values()["storage"] = map[string]any{"sizeGi": size}
		for _, doc := range renderChart(t, values()) {
			if doc["kind"] == "MariaDB" {
				return digStr(doc, "spec", "myCnf")
			}
		}
		t.Fatal("no MariaDB")
		return ""
	}
	seen := map[bool]int{}
	for _, instances := range []int{1, 3} {
		for name, change := range map[string]func(b map[string]any){
			"backups": func(map[string]any) {}, "off": func(b map[string]any) { b["enabled"] = false },
			"no bucket": func(b map[string]any) { b["s3"].(map[string]any)["bucket"] = "" },
		} {
			values()["instances"], values()["backup"] = instances, plainJSON(backup)
			change(values()["backup"].(map[string]any))
			restarts := settings(20) != settings(40)
			if got, _ := said(svc, spec, app); got != restarts {
				t.Errorf("%d instances, %s: said %t, the chart restarts it: %t", instances, name, got, restarts)
			}
			seen[restarts]++
		}
	}
	if seen[true] != 1 || seen[false] != 5 {
		t.Errorf("restarts %v", seen)
	}
	values()["instances"], values()["backup"] = 3, plainJSON(backup)
	for pin, want := range map[string]bool{"0.6.4": false, "v0.6.4": false, "0.7.0": true, "v0.7.0": true, "0.7.0+build.2": true, "0.7.x": false} {
		dig(app, "spec", "source").(map[string]any)["targetRevision"] = pin
		if got, _ := said(svc, spec, app); got != want {
			t.Errorf("on chart %s: said %t, want %t", pin, got, want)
		}
	}
	// A range is the chart that ArgoCD resolved it to.
	sync := dig(app, "status", "sync").(map[string]any)
	sync["revision"], sync["comparedTo"].(map[string]any)["source"].(map[string]any)["targetRevision"] = "0.7.0", "0.7.x"
	dig(app, "spec", "source").(map[string]any)["targetRevision"] = "0.7.x"
	if got, _ := said(svc, spec, app); !got {
		t.Error("a range that is resolved to 0.7.0 is not said to restart")
	}
	svc.cfg.Backup.Bucket = "another"
	if got, policy := said(svc, spec, app); !got || policy["enabled"] != false || policy["policy"] != backupUnavailable {
		t.Errorf("after the location got another store: said %t, the policy %v", got, policy)
	}
}
