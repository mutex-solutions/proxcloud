package dbaas

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func appliedMariaDBPluginApp(app map[string]any) {
	source := plainJSON(dig(app, "spec", "source"))
	app["status"] = map[string]any{
		"sync":    map[string]any{"status": "Synced", "comparedTo": map[string]any{"source": source}},
		"history": []any{map[string]any{"source": source}},
	}
}

func mariaDBPluginPod(api *fakeAPI, spec DatabaseSpec, i int, profile ...string) string {
	name := fmt.Sprintf("%s-%d", spec.ID, i)
	k := key(NamespaceFor(spec.ProjectID), name)
	pod := map[string]any{"metadata": map[string]any{"name": name}}
	containers := []any{map[string]any{"name": "mariadb", "image": mariaDBPluginImage}}
	statuses := []any{map[string]any{"name": "mariadb", "ready": true, "imageID": "docker.io/library/mariadb@" + mariaDBPluginIndex}}
	node := fmt.Sprintf("db-node-%d", i)
	api.nodes[node] = map[string]any{"status": map[string]any{"nodeInfo": map[string]any{"architecture": "amd64"}}}
	if profile != nil {
		containers = append(containers, map[string]any{"name": mariaDBPluginCheck, "args": []any{"probe", mariaDBPluginCheck, strings.Join(profile, ","), "expected"}})
		statuses = append(statuses, map[string]any{"name": mariaDBPluginCheck, "ready": true,
			"state": map[string]any{"running": map[string]any{"startedAt": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)}}})
		api.logs[k] = time.Now().UTC().Format(time.RFC3339Nano) + " verified:" + strings.Join(profile, ",") + "\n"
	}
	pod["spec"] = map[string]any{"containers": containers, "nodeName": node}
	if profile != nil {
		pod["spec"].(map[string]any)["nodeSelector"] = map[string]any{nodeArchLabel: "amd64"}
	}
	pod["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}, "containerStatuses": statuses}
	api.pods[k] = pod
	return k
}

func TestMariaDBPluginsActionAndRollout(t *testing.T) {
	s, api, _, spec := mariaFixture(t, false, "0.8.0")
	api.logs = map[string]string{}
	app := func() map[string]any { return api.apps[key(s.cfg.ArgoNamespace, spec.ID)] }
	appValues(app())["instances"] = 3
	appliedMariaDBPluginApp(app())
	mariaDBReady(api, spec, 3)
	for i := range 3 {
		mariaDBPluginPod(api, spec, i)
	}
	want := []string{"locales", "query_response_time"}
	change := func(profile []string, wrote bool) {
		t.Helper()
		before := len(api.ops)
		changed, err := s.SetMariaDBPlugins(t.Context(), spec.ProjectID, spec.ID, profile)
		if err != nil || changed != wrote || (len(api.ops) > before) != wrote {
			t.Fatalf("profile %v: changed=%v err=%v ops=%v", profile, changed, err, api.ops[before:])
		}
		expected, _ := canonicalMariaDBPlugins(profile)
		if got, err := mariaDBPlugins(appValues(app())); err != nil || !slices.Equal(got, expected) || got == nil {
			t.Fatalf("stored profile %v: %v", got, err)
		}
	}
	status := func(state string, verified int) {
		t.Helper()
		rows, err := s.SyncProvider(s.cfg.Region, spec.ProjectID).List(t.Context())
		if err != nil || len(rows) != 1 {
			t.Fatalf("sync = %d rows, %v", len(rows), err)
		}
		info := dig(rows[0].Data, "database", "mariadb_plugins").(map[string]any)
		if info["status"] != state || info["verified_instances"] != verified || (info["verified"] != nil) != (state == "VERIFIED") {
			t.Fatalf("plugin verification = %v, want %s with %d observations", info, state, verified)
		}
	}
	change([]string{"query_response_time", "locales"}, true)
	change(want, false) // replay while the first request is still pending
	status("PENDING", 0)
	appliedMariaDBPluginApp(app())
	mariaDBPluginPod(api, spec, 0, want...)
	missing := key(NamespaceFor(spec.ProjectID), spec.ID+"-2")
	delete(api.pods, missing)
	status("PENDING", 1)
	stale := mariaDBPluginPod(api, spec, 1, want...)
	api.logs[stale] = time.Now().Add(-31*time.Second).UTC().Format(time.RFC3339Nano) + " verified:locales,query_response_time\n"
	status("PENDING", 1)
	for i := range 3 {
		mariaDBPluginPod(api, spec, i, want...)
	}
	// Neither the exact index nor the requested selector proves what runs on the assigned node.
	info := dig(api.nodes["db-node-2"], "status", "nodeInfo").(map[string]any)
	info["architecture"] = "arm64"
	status("PENDING", 2)
	info["architecture"] = "amd64"
	status("VERIFIED", 3)
	change([]string{}, true)
	status("PENDING", 0) // old pods cannot verify removal
	for i := range 3 {
		mariaDBPluginPod(api, spec, i, []string{}...)
	}
	status("VERIFIED", 3)
}

// A profile that never came up can be taken out, in part or as a whole, while nothing else about the plugins can change.
func TestMariaDBPluginsGoBack(t *testing.T) {
	broken := []string{"locales", "query_response_time"}
	fixture := func(t *testing.T) (*Service, *fakeAPI, DatabaseSpec, map[string]any) {
		s, api, _, spec := mariaFixture(t, false, "0.8.0")
		api.logs = map[string]string{}
		app := api.apps[key(s.cfg.ArgoNamespace, spec.ID)]
		appValues(app)["instances"] = 3
		setMariaDBPlugins(appValues(app), broken)
		appliedMariaDBPluginApp(app)
		mariaDBReady(api, spec, 2)
		for i := range 3 {
			mariaDBPluginPod(api, spec, i)
		}
		pod := api.pods[mariaDBPluginPod(api, spec, 2, broken...)]
		pod["metadata"].(map[string]any)["labels"] = map[string]any{"app.kubernetes.io/instance": spec.ID}
		pod["status"] = map[string]any{"containerStatuses": []any{map[string]any{"name": "mariadb", "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}}}}
		return s, api, spec, app
	}
	status := func(t *testing.T, s *Service, spec DatabaseSpec) string {
		t.Helper()
		rows, err := s.SyncProvider(s.cfg.Region, spec.ProjectID).List(t.Context())
		if err != nil || len(rows) != 1 {
			t.Fatalf("%d rows, %v", len(rows), err)
		}
		return digStr(rows[0].Data, "database", "mariadb_plugins", "status")
	}
	unapplied := func(app map[string]any) {
		app["status"].(map[string]any)["sync"] = map[string]any{"status": "OutOfSync"}
	}
	for name, tc := range map[string]struct {
		want []string
		edit func(app map[string]any)
		ok   bool
	}{
		"all":                        {want: []string{}, ok: true},
		"one":                        {want: []string{"locales"}, ok: true},
		"all, never applied":         {want: []string{}, edit: unapplied, ok: true},
		"another instead":            {want: []string{"metadata_lock_info"}},
		"one more":                   {want: []string{"locales", "metadata_lock_info", "query_response_time"}},
		"writes could still be lost": {want: []string{}, edit: func(app map[string]any) { app["status"].(map[string]any)["history"] = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			s, api, spec, app := fixture(t)
			if got := status(t, s, spec); got != "FAILED" {
				t.Errorf("status %s", got)
			}
			if tc.edit != nil {
				tc.edit(app)
			}
			before := len(api.ops)
			changed, err := s.SetMariaDBPlugins(t.Context(), spec.ProjectID, spec.ID, tc.want)
			if changed != tc.ok || (err == nil) != tc.ok || !tc.ok && (!isConflict(err) || len(api.ops) != before) {
				t.Fatalf("changed %t, %v, wrote %v", changed, err, api.ops[before:])
			}
			if got, _ := mariaDBPlugins(appValues(api.apps[key(s.cfg.ArgoNamespace, spec.ID)])); tc.ok && !slices.Equal(got, tc.want) {
				t.Errorf("stored %v", got)
			}
		})
	}
}

func TestMariaDBPluginsRefuseWithoutWrites(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(map[string]any, *fakeAPI, DatabaseSpec, string)
	}{
		{name: "unsupported plugin"},
		{"old chart", func(app map[string]any, _ *fakeAPI, _ DatabaseSpec, _ string) {
			dig(app, "spec", "source").(map[string]any)["targetRevision"] = "0.7.6"
		}},
		{"wrong image", func(_ map[string]any, api *fakeAPI, _ DatabaseSpec, k string) {
			containerNamed(dig(api.pods[k], "status", "containerStatuses"), "mariadb")["imageID"] = "sha256:unknown"
		}},
		{"unknown node", func(_ map[string]any, api *fakeAPI, _ DatabaseSpec, k string) {
			delete(api.nodes, digStr(api.pods[k], "spec", "nodeName"))
		}},
		{"replication failure", func(_ map[string]any, api *fakeAPI, spec DatabaseSpec, _ string) {
			mariaDBReady(api, spec, 3, 0, 1062)
		}},
		{"pending change", func(app map[string]any, _ *fakeAPI, _ DatabaseSpec, _ string) {
			appValues(app)["restartedAt"] = "changed"
		}},
		{"startup option conflict", func(app map[string]any, _ *fakeAPI, _ DatabaseSpec, _ string) {
			appValues(app)["mariadb"] = map[string]any{"parameters": map[string]any{"loose_skip_query_response_time_stats": "1"}}
		}},
		{"wrong project", func(app map[string]any, _ *fakeAPI, _ DatabaseSpec, _ string) {
			dig(app, "metadata", "labels").(map[string]any)[LabelProject] = "other"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, api, _, spec := mariaFixture(t, false, "0.8.0")
			app := api.apps[key(s.cfg.ArgoNamespace, spec.ID)]
			appValues(app)["instances"] = 3
			appliedMariaDBPluginApp(app)
			mariaDBReady(api, spec, 3)
			for i := range 3 {
				mariaDBPluginPod(api, spec, i)
			}
			want := []string{"locales"}
			if tc.edit != nil {
				tc.edit(app, api, spec, key(NamespaceFor(spec.ProjectID), spec.ID+"-2"))
			} else {
				want = []string{"auth_ed25519"}
			}
			before := len(api.ops)
			if changed, err := s.SetMariaDBPlugins(t.Context(), spec.ProjectID, spec.ID, want); err == nil || changed || len(api.ops) != before {
				t.Fatalf("unexpected write: changed=%v err=%v ops=%v", changed, err, api.ops[before:])
			}
		})
	}
}

func TestMariaDBPluginRestorePreservesSourceProfile(t *testing.T) {
	s, api, _, source := mariaFixture(t, false, "0.8.0", fileMonday)
	want := []string{"metadata_lock_info", "query_response_time"}
	app := api.apps[key(s.cfg.ArgoNamespace, source.ID)]
	appliedMariaDBPluginApp(app)
	for i := range source.Replicas {
		mariaDBPluginPod(api, source, i)
	}
	mariaDBReady(api, source, source.Replicas)
	armNamespace := s.cfg
	armNamespace.NamespacePlacement.NodeSelector = map[string]string{nodeArchLabel: "arm64"}
	before := len(api.ops)
	changed, err := NewWithAPI(api, armNamespace, s.serviceID).SetMariaDBPlugins(t.Context(), source.ProjectID, source.ID, want)
	if !isConflict(err) || !strings.Contains(err.Error(), "namespace") || changed || len(api.ops) != before {
		t.Fatalf("incompatible namespace: changed=%v err=%v ops=%v", changed, err, api.ops[before:])
	}
	setMariaDBPlugins(appValues(app), want)
	target := source
	target.ID, target.RestoreFrom = "pc-d-abc12346", &RestoreSource{SourceID: source.ID, BackupName: fileMonday}
	oldChart, armChart := s.cfg, s.cfg
	oldChart.ChartVersion = "0.7.6"
	armChart.NodeSelector = map[string]string{nodeArchLabel: "arm64"}
	for name, cfg := range map[string]Config{"old chart": oldChart, "arm64 chart": armChart, "arm64 namespace": armNamespace} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewWithAPI(api, cfg, s.serviceID).CreateDatabase(t.Context(), target); !isConflict(err) || len(api.ops) != before {
				t.Fatalf("incompatible restore: err=%v ops=%v", err, api.ops[before:])
			}
		})
	}
	if _, err := s.CreateDatabase(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	values := appValues(api.apps[key(s.cfg.ArgoNamespace, target.ID)])
	if got, err := mariaDBPlugins(values); err != nil || !slices.Equal(got, want) || digStr(values, "restore", "sourceId") != source.ID {
		t.Fatalf("restore profile=%v, err=%v", got, err)
	}
}
