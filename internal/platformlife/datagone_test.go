package platformlife

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// The bills end with a Remove that succeeded and with nothing else, whenever a Cancel comes: one that is honoured ends
// none, and one that comes when everything is deleted and the record of it wiped stops nothing any more. They end with that
// record, at the providers that the run took and no other.
func TestOnlyAFinishedRemoveEndsTheBills(t *testing.T) {
	outcomes := map[string]int{}
	for n, tried := 1, 1; n <= tried; n++ { // up to one that the run no longer gets to
		e := newEnv(t, RunRemove)
		e.seedAt(120, 2, nil, true)
		e.r.Disable = func(context.Context, *Installation, *Secrets, ...string) (map[string]string, error) {
			return map[string]string{"svc-1": "revision"}, nil
		}
		var ends []time.Time
		e.r.DataGone = func(_ context.Context, id string, at time.Time, took map[string]string) error {
			if _, in, sec := e.state.snapshot(); id != inID || !maps.Equal(took, map[string]string{"svc-1": "revision"}) || in.Status.Seed != nil || sec.CAPI != nil {
				t.Errorf("cancelled at %d: the end of %s %v with the record %+v", n, id, took, in.Status)
			}
			ends = append(ends, at)
			return nil
		}
		e.jobs.loseWhen = func() bool { // at every checkpoint, before it writes
			if e.jobs.checkpoints == n {
				e.mutate(func(run *Run, _ *Installation, _ *Secrets) { run.CancelRequested = true })
			}
			return false
		}
		if end := e.until(8); end != "complete" {
			t.Fatalf("cancelled at %d: %s", n, end)
		}
		run, in, sec := e.state.snapshot()
		wiped := in.Status.Seed == nil && sec.CAPI == nil
		switch {
		case run.State == RunSucceeded && len(ends) == 1 && wiped && !ends[0].After(*run.FinishedAt) && in.Status.Phase == PhaseRemoved:
		case run.State == RunCancelled && len(ends) == 0 && !wiped:
		default:
			t.Errorf("cancelled at %d: run %s, phase %s, wiped %v, ends %v, finished %v", n, run.State, in.Status.Phase, wiped, ends, run.FinishedAt)
		}
		outcomes[run.State]++
		tried = e.jobs.checkpoints + 1
	}
	if outcomes[RunCancelled] == 0 || outcomes[RunSucceeded] < 3 { // without one, at the write after the wipe, at the last write
		t.Fatalf("outcomes %v", outcomes)
	}
}

// A Cancel that a new acquisition finds after the wipe does not stop the Remove either.
func TestACancelledRemoveThatHasWipedTheRecordGoesOn(t *testing.T) {
	for name, done := range map[string]bool{"in the last stage": false, "after it": true} {
		e := newEnv(t, RunRemove)
		e.upTo(StageRemoveSecrets)
		e.mutate(func(run *Run, _ *Installation, _ *Secrets) {
			now := time.Now()
			s := &run.Stages[len(run.Stages)-1]
			s.State, s.StartedAt, s.Items = StageRunning, &now, []StageItem{{ID: "secrets", State: "deleted"}}
			if done {
				s.State, s.FinishedAt = StageDone, &now
			}
			run.CancelRequested = true
		})
		end := e.until(3)
		if run, in, _ := e.state.snapshot(); end != "complete" || run.State != RunSucceeded || in.Status.Phase != PhaseRemoved {
			t.Errorf("%s: %s, run %s, phase %s", name, end, run.State, in.Status.Phase)
		}
	}
}

// The rows of a provider stand for what a run deletes only while it has the connection that the installation gave it.
func TestGaveConnection(t *testing.T) {
	in := validInstallation(t)
	in.Spec.ObjectStore, in.Spec.Registry = &ObjectStoreSpec{Enabled: true, Host: "s3.example.org"}, &RegistrySpec{Enabled: true, Host: "registry.example.org"}
	off := *in
	off.Spec.ObjectStore = &ObjectStoreSpec{}
	built := &Secrets{SeedKubeconfig: &SeedKubeconfig{}, StoreRoots: &StoreRoots{Tenant: &S3Key{AccessKey: "root", SecretKey: "secret"}}, Registry: &RegistrySecrets{SigningKey: "key"}}
	wiped := &Secrets{}
	at := func(server string) map[string]any {
		return map[string]any{"kubeconfig": "current-context: c\ncontexts: [{name: c, context: {cluster: c, user: c}}]\nclusters: [{name: c, cluster: {server: \"" + server + "\"}}]\nusers: [{name: c, user: {token: t}}]\n"}
	}
	platform, own := at(WorkloadServer(in.Spec.Clusters[0].Endpoint)), at("https://192.0.2.77:6443")
	registry := func(host string, before any) map[string]any { // before: the note of a run that took it
		return map[string]any{"provider": "registry", "registry": map[string]any{"host": host}, providerStatusBefore: before}
	}
	const s3, admin = "https://s3.example.org", "https://s3.example.org:9443"
	type row struct {
		in     *Installation
		sec    *Secrets
		off    bool // the provider is DISABLED
		config map[string]any
		secret map[string]any
		want   bool
	}
	rows := map[string]row{
		"the sandbox provider":                         {in, wiped, false, map[string]any{"provider": "sandbox"}, nil, true},
		"another kind":                                 {in, built, false, map[string]any{"provider": "ceph-s3", "s3Endpoint": s3, "adminApiUrl": admin}, map[string]any{"adminAccessKey": "root"}, false},
		"the registry":                                 {in, built, false, map[string]any{"provider": "registry", "registry": map[string]any{"host": "registry.example.org"}}, map[string]any{"signingKey": "key"}, true},
		"the registry at another host":                 {in, built, false, map[string]any{"provider": "registry", "registry": map[string]any{"host": "r.example.org"}}, map[string]any{"signingKey": "key"}, false},
		"another registry at the host":                 {in, built, false, map[string]any{"provider": "registry", "registry": map[string]any{"host": "registry.example.org"}}, map[string]any{"signingKey": "own"}, false},
		"the registry, as an earlier Remove left it":   {in, wiped, true, map[string]any{"provider": "registry", "registry": map[string]any{"host": "registry.example.org"}}, map[string]any{"signingKey": "key"}, false},
		"the registry, switched on since that Remove":  {in, wiped, false, map[string]any{"provider": "registry", "registry": map[string]any{"host": "registry.example.org"}}, map[string]any{"signingKey": "key"}, false},
		"no settings that name a registry to a Remove": {validInstallation(t), built, false, map[string]any{"provider": "registry"}, nil, false},
		// A status note cannot identify the connection that a run took.
		"the registry, new keys since":                   {in, built, true, registry("registry.example.org", "PUBLIC"), map[string]any{"signingKey": "old"}, false},
		"the registry, new keys since, on again":         {in, built, false, registry("registry.example.org", "PUBLIC"), map[string]any{"signingKey": "old"}, false},
		"the registry, new keys and another host since":  {in, built, true, registry("r.example.org", "PUBLIC"), map[string]any{"signingKey": "old"}, false},
		"another registry at the host, disabled, no run": {in, built, true, registry("registry.example.org", nil), map[string]any{"signingKey": "own"}, false},
	}
	for _, kind := range []string{"kamaji", "dbaas"} {
		cfg := map[string]any{"provider": kind}
		rows[kind] = row{in, built, false, cfg, platform, true}
		rows[kind+", disabled"] = row{in, built, true, cfg, platform, true}
		rows[kind+" at another cluster"] = row{in, built, false, cfg, own, false}
		rows[kind+" at another cluster, disabled"] = row{in, wiped, true, cfg, own, false}
		rows[kind+" without a kubeconfig"] = row{in, built, false, cfg, nil, false}
		rows[kind+", as an earlier Remove left it"] = row{in, wiped, true, cfg, platform, true}
		rows[kind+", switched on since that Remove"] = row{in, wiped, false, cfg, platform, false}
	}
	for name, tc := range map[string]struct {
		in             *Installation
		sec            *Secrets
		off            bool
		s3, admin, key string
		want           bool
		before         any // the note of a run that took it
	}{
		"the store":                                           {in, built, false, s3, admin, "root", true, nil},
		"another endpoint":                                    {in, built, false, "https://own.example.org", admin, "root", false, nil},
		"another admin address":                               {in, built, false, s3, "https://own.example.org", "root", false, nil},
		"a store of his own under the same name":              {in, built, false, s3, admin, "own", false, nil},
		"both addresses":                                      {in, built, false, "https://own.example.org", "https://own.example.org:9443", "root", false, nil},
		"switched off in the settings":                        {&off, built, false, s3, admin, "root", true, nil},
		"switched off in the settings, another endpoint":      {&off, built, false, "https://own.example.org", admin, "root", false, nil},
		"switched off in the settings, another key":           {&off, built, false, s3, admin, "own", false, nil},
		"the store, as an earlier Remove left it":             {in, wiped, true, s3, admin, "root", false, nil},
		"another store since that Remove, disabled for now":   {in, wiped, true, "https://own.example.org", admin, "own", false, nil},
		"nothing tells whose it is: no key, and no host":      {&off, wiped, true, s3, admin, "root", false, nil},
		"nothing tells whose it is, and it has no addresses":  {&off, wiped, true, "https://", "https://:9443", "", false, nil},
		"a run took it, new keys since":                       {in, built, true, s3, admin, "old", false, "PUBLIC"},
		"a run took it, new keys since, on again":             {in, built, false, s3, admin, "old", false, "PUBLIC"},
		"a run took it, new keys and another host since":      {in, built, true, "https://old.example.org", "https://old.example.org:9443", "old", false, "PUBLIC"},
		"a run took it, its own key, no host in the settings": {&off, built, true, s3, admin, "root", true, "PUBLIC"},
		"a run took it, new keys, no host in the settings":    {&off, built, true, s3, admin, "old", false, "PUBLIC"},
	} {
		cfg := map[string]any{"provider": StoreProvider, "s3Endpoint": tc.s3, "adminApiUrl": tc.admin, providerStatusBefore: tc.before}
		rows["store: "+name] = row{tc.in, tc.sec, tc.off, cfg, map[string]any{"adminAccessKey": tc.key, "adminSecretKey": "secret"}, tc.want}
	}
	for name, tc := range rows {
		es := &externalservice.ExternalService{Status: externalservice.StatusPublic, Config: tc.config, Secret: tc.secret}
		if tc.off {
			es.Status = externalservice.StatusDisabled
		}
		if got := tc.in.GaveConnection(es, tc.sec); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// A provider whose data is gone is DISABLED with its mark, keeps the first time, and an install that builds the service again
// takes the mark away. The sandbox provider has a mark of its own.
func TestEndProvider(t *testing.T) {
	at := time.Date(2026, 10, 5, 2, 59, 0, 5000, time.UTC)
	row := func(kind string) map[string]any {
		return map[string]any{"_id": "x", "name": "n", "status": "PRIVATE", "config": map[string]any{"provider": kind, ProviderMarker: "pi-1"}}
	}
	r := row("dbaas")
	DisableProvider(r)
	if r["status"] = "PUBLIC"; EndProvider(r, at) { // somebody switched it on since
		t.Fatalf("ended: %v", r)
	}
	r["status"] = "PRIVATE"
	DisableProvider(r)
	if !EndProvider(r, at) || EndProvider(r, at.Add(time.Hour)) || r["status"] != "DISABLED" || str(r, "config", "platformDataGoneAt") != "2026-10-05T02:59:00.000005Z" {
		t.Fatalf("ended: %v", r)
	}
	again, err := AdoptProvider([]map[string]any{r}, map[string]any{"name": "n", "config": map[string]any{"provider": "dbaas", ProviderMarker: "pi-1"}})
	if err != nil || again["status"] != "PRIVATE" || dig(again, "config", "platformDataGoneAt") != nil {
		t.Fatalf("taken over by an install: %v %v", again, err)
	}
	r = row("sandbox")
	if DisableProvider(r); EndProvider(r, at) {
		t.Fatalf("a sandbox provider: %v", r)
	}
}
