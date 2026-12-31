package platformlife

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// effectsFrom0161 is a valid installation on the BOM of 0.16.1, with the plan of the move to this build's.
func effectsFrom0161(t *testing.T, change func(*Installation)) *Upgrade {
	t.Helper()
	in := validInstallation(t)
	in.Status.BOM = &BOMRef{Release: "0.16.1", SHA256: previousSHA256["0.16.1"]}
	if change != nil {
		change(in)
	}
	cur, err := Current()
	if err != nil {
		t.Fatal(err)
	}
	_, up, err := move(in, cur.SHA256)
	if err != nil || up == nil {
		t.Fatalf("no move from 0.16.1: %v", err)
	}
	return up
}

func effect(t *testing.T, up *Upgrade, service string) Effect {
	t.Helper()
	i := slices.IndexFunc(up.Effects, func(e Effect) bool { return e.Service == service })
	if i < 0 {
		t.Fatalf("no effect on %s: %+v", service, up.Effects)
	}
	return up.Effects[i]
}

func TestEffectsOfTheMoveFrom0161(t *testing.T) {
	sandbox := func(placement string) func(*Installation) {
		return func(in *Installation) {
			in.Spec.Sandbox = &SandboxSpec{Placement: placement}
			in.Status.Sandbox = &SandboxStatus{Placement: placement}
		}
	}
	t.Run("three members of etcd", func(t *testing.T) {
		up := effectsFrom0161(t, nil)
		if k := effect(t, up, "Kubernetes clusters"); k.Interrupts || !strings.Contains(k.What, "replaced once") {
			t.Errorf("%+v", k)
		}
		if d := effect(t, up, "Databases"); d.Interrupts || !strings.Contains(d.What, "no database restarts") {
			t.Errorf("%+v", d)
		}
		if s := effect(t, up, "Load balancers and servers"); s.Interrupts || !strings.Contains(s.What, "Not touched") {
			t.Errorf("%+v", s)
		}
		if len(up.Effects) != 4 { // neither object storage nor sandboxes run there
			t.Errorf("%+v", up.Effects)
		}
	})
	t.Run("one member of etcd", func(t *testing.T) {
		up := effectsFrom0161(t, func(in *Installation) {
			sandbox(SandboxSeparate)(in)
			in.Spec.Clusters[0].EtcdMembers = 1
		})
		if k := effect(t, up, "Kubernetes clusters"); !k.Interrupts || !strings.Contains(k.What, "10 to 16 seconds") {
			t.Errorf("%+v", k)
		}
		if s := effect(t, up, "Sandboxes and functions"); !s.Interrupts || !strings.Contains(s.What, "While etcd restarts") || strings.Contains(s.What, "DNS") {
			t.Errorf("%+v", s)
		}
	})
	t.Run("sandboxes on the platform, and object storage", func(t *testing.T) {
		up := effectsFrom0161(t, func(in *Installation) {
			sandbox(SandboxShared)(in)
			in.Spec.ObjectStore = &ObjectStoreSpec{Enabled: true}
			storesInstalled(in)
		})
		if s := effect(t, up, "Sandboxes and functions"); !s.Interrupts || !strings.Contains(s.What, "DNS") || strings.Contains(s.What, "etcd") {
			t.Errorf("%+v", s)
		}
		if o := effect(t, up, "Object storage"); !o.Interrupts || !strings.Contains(o.What, "1.8 to 17 seconds") { // docs/managed-services.md, "What stops, and for how long"
			t.Errorf("%+v", o)
		}
	})
}

// From 0.17.x the platform's own rights and the CPU request of etcd move, and no API server is replaced. With one member of
// etcd the API of every cluster stops all the same, and the row says for how long. Either way the operator reads what to do
// next: new clusters then take the CPU from those that run, until these have their platform update.
func TestEffectsOfTheMoveFrom017(t *testing.T) {
	for _, release := range []string{"0.17.0", "0.17.1"} {
		for _, members := range []int{1, 3} {
			in := validInstallation(t)
			in.Status.BOM = &BOMRef{Release: release, SHA256: previousSHA256[release]}
			in.Spec.Clusters[0].EtcdMembers = members
			cur, _ := Current()
			_, up, err := move(in, cur.SHA256)
			if err != nil || up == nil {
				t.Fatalf("no move from %s: %v", release, err)
			}
			k := effect(t, up, "Kubernetes clusters")
			if members == 1 && (!k.Interrupts || !strings.Contains(k.What, "10 to 16 seconds")) || members == 3 && (k.Interrupts || !strings.Contains(k.What, "no API server is replaced")) {
				t.Errorf("%s, %d members: %+v", release, members, k)
			}
			i := slices.IndexFunc(up.Changes, func(c PlanChange) bool { return c.Name == etcdCPU })
			if i < 0 || !strings.Contains(up.Changes[i].Impact, "three one at a time") || !strings.Contains(up.Changes[i].Impact, "about 10 to 16 seconds, some for minutes") {
				t.Errorf("%s, %d members: rows %+v", release, members, up.Changes)
			}
			if next := effect(t, up, "Kubernetes clusters, afterwards"); next.Interrupts || !strings.Contains(next.What, "Press Bump all") || !strings.Contains(next.What, "tell the owners first") || !strings.Contains(next.What, "requests none yet") {
				t.Errorf("%s, %d members: %+v", release, members, next)
			}
			if len(up.Effects) != 4 {
				t.Errorf("%s, %d members: %+v", release, members, up.Effects)
			}
		}
	}
	// Both charts request CPU, or neither: nothing is left to do.
	in := validInstallation(t)
	for _, c := range [][2]string{{"0.3.0", "0.3.1"}, {"0.2.0", "0.2.1"}, {"0.2.2", "0.3.1"}} {
		name := func(v string) string {
			return "registry.example:5000/charts/proxmox-kamaji-cluster:" + v + "@sha256:ab"
		}
		if got := in.effects([]PlanChange{{Name: "tenantCharts.kubernetes", From: name(c[0]), To: name(c[1]), Class: ClassRecordOnly}}); len(got) != 3 {
			t.Errorf("%v: %+v", c, got)
		}
	}
}

// What the plan says of the API servers follows what happens to the members of etcd, also for an upgrade that has begun: there
// the row etcd.members stands in the changes of the apply that goes on with it. A platform that could not be read is no growth.
func TestEffectsFollowTheMembersOfEtcd(t *testing.T) {
	const none, once, unknown = "no API server is replaced", "The API servers are replaced once", "Whether the API servers are replaced is not known"
	cur, _ := Current()
	for name, c := range map[string]struct {
		begun  bool
		read   EtcdRead
		status *EtcdStatus
		want   string
	}{
		"three stay":                         {false, EtcdRead{Members: 3}, &EtcdStatus{Members: 3, Machines: 1}, none},
		"one grows":                          {false, EtcdRead{Members: 1}, nil, once},
		"not read":                           {false, EtcdRead{err: errors.New("no answer")}, nil, unknown},
		"begun, three stay":                  {true, EtcdRead{Members: 3}, &EtcdStatus{Members: 3, Machines: 1}, none},
		"begun, one grows":                   {true, EtcdRead{Members: 1}, &EtcdStatus{Members: 1}, once},
		"begun, three and not every API yet": {true, EtcdRead{Members: 3}, &EtcdStatus{Members: 3}, once},
		"begun, not read":                    {true, EtcdRead{err: errors.New("no answer")}, nil, unknown},
	} {
		in := validInstallation(t)
		in.Status.BOM, in.Status.Etcd = &BOMRef{Release: "0.17.1", SHA256: previousSHA256["0.17.1"]}, c.status
		if ref := refOf(cur); c.begun {
			in.Status.TargetBOM = &ref
		}
		p, err := PlanFor(in, "")
		if err != nil || p.Upgrade == nil || p.Upgrade.InProgress != c.begun {
			t.Fatalf("%s: %+v %v", name, p, err)
		}
		p.NeedEtcd(in, func(*BOM) EtcdRead { return c.read })
		if k := effect(t, p.Upgrade, "Kubernetes clusters"); k.Interrupts || !strings.Contains(k.What, c.want) {
			t.Errorf("%s: %+v", name, k)
		}
		if n := len(p.Upgrade.Effects); n != 4 {
			t.Errorf("%s: %d effects", name, n)
		}
	}
	// A site that keeps one member grows in no case.
	in := validInstallation(t)
	in.Spec.Clusters[0].EtcdMembers = 1
	if got := in.effects([]PlanChange{{Cluster: ClusterName, Name: etcdMembersRow, Class: ClassChart}}); got[0].Interrupts || !strings.Contains(got[0].What, none) {
		t.Errorf("one member, not read: %+v", got[0])
	}
}

// A record-only move replaces nothing, and one that replaces machines says what stops in its own rows.
func TestEffectsWithoutAMove(t *testing.T) {
	in := validInstallation(t)
	got := in.effects([]PlanChange{{Name: "release", Class: ClassRecordOnly}})
	if len(got) != 3 || got[0].Interrupts || got[1].Interrupts || !strings.Contains(got[0].What, "no API server is replaced") {
		t.Errorf("%+v", got)
	}
	if got := in.effects([]PlanChange{{Name: "kubernetes.version", Class: ClassMachines}}); got != nil {
		t.Errorf("a move that replaces machines: %+v", got)
	}
	// The growth alone replaces the API servers too (NeedEtcd).
	if got := in.effects([]PlanChange{{Cluster: ClusterName, Name: "etcd.members", From: "1", To: "3", Class: ClassChart}}); !strings.Contains(got[0].What, "replaced once") {
		t.Errorf("%+v", got[0])
	}
	// No release moves the backup plugin. One that does interrupts databases.
	if got := in.effects([]PlanChange{{Cluster: ClusterWorkload, Name: "barman-cloud", Class: ClassChart}}); !got[1].Interrupts {
		t.Errorf("%+v", got[1])
	}
}

// How long a transfer may go on, and whether a sandbox connection is cut, depend on the charts that are left and taken.
func TestEffectsFollowTheChartsOfAMove(t *testing.T) {
	in := validInstallation(t)
	in.Spec.ObjectStore = &ObjectStoreSpec{Enabled: true}
	storesInstalled(in)
	in.Spec.Sandbox, in.Status.Sandbox = &SandboxSpec{Placement: SandboxShared}, &SandboxStatus{Placement: SandboxShared}
	b, _ := Current()
	for _, c := range []struct{ name, from, to, service, want string }{
		{servicesGateway, "0.3.2", "0.5.5", "Object storage", "still open 30 seconds later"},
		{servicesGateway, "0.3.3", "0.5.5", "Object storage", "still open 295 seconds later"},
		{servicesGateway, "0.4.0", "0.5.5", "Object storage", "still open 295 seconds later"},
		{servicesGateway, "0.4.2", "0.5.5", "Object storage", "still open 295 seconds later"},
		{servicesGateway, "0.5.1", "0.5.5", "Object storage", "still open 295 seconds later"},
		{servicesGateway, "0.5.2", "0.5.5", "Object storage", "still open 295 seconds later"},
		{servicesGateway, "0.5.4", "0.5.5", "Object storage", "still open 295 seconds later"},
		{"sandbox", "0.2.6", "0.3.0", "Sandboxes and functions", "is cut once"},
		{"sandbox", "0.2.7", "0.2.8", "Sandboxes and functions", ""}, // the same proxy
		{"sandbox", "0.2.7", "0.3.0", "Sandboxes and functions", ""},
		{"sandbox", "0.2.6", "0.3.2", "Sandboxes and functions", "is cut once"},
		{"sandbox", "0.2.7", "0.3.2", "Sandboxes and functions", ""},
		{"sandbox", "0.3.0", "0.3.2", "Sandboxes and functions", ""},
		{"sandbox", "0.3.1", "0.3.2", "Sandboxes and functions", ""},
		{"sandbox", "0.2.6", "0.3.3", "Sandboxes and functions", "is cut once"},
		{"sandbox", "0.2.7", "0.3.3", "Sandboxes and functions", "is cut once"}, // a newer proxy
		{"sandbox", "0.3.0", "0.3.3", "Sandboxes and functions", "is cut once"},
		{"sandbox", "0.3.2", "0.3.3", "Sandboxes and functions", "is cut once"},
		{"sandbox", "0.3.3", "0.3.4", "Sandboxes and functions", "is cut once"}, // not compared yet
	} {
		change := PlanChange{Cluster: ClusterWorkload, Name: c.name, From: c.from, To: c.to, Class: ClassChart}
		got := in.effects([]PlanChange{change})
		i := slices.IndexFunc(got, func(e Effect) bool { return e.Service == c.service })
		if c.want == "" && i >= 0 || c.want != "" && (i < 0 || !got[i].Interrupts || !strings.Contains(got[i].What, c.want)) {
			t.Errorf("%s %s to %s: %+v, want %q", c.name, c.from, c.to, got, c.want)
		}
		rows := in.featureRows([]PlanChange{change}, b.BOM)
		if len(rows) != 1 {
			t.Fatalf("%s %s to %s: rows %+v", c.name, c.from, c.to, rows)
		}
		if drain := gatewayDrain(c.from); c.name == servicesGateway && !strings.Contains(rows[0].Impact, "stops after "+drain+" is cut") {
			t.Errorf("%s from %s: %s", c.name, c.from, rows[0].Impact)
		}
		known := c.name == "sandbox" && (c.to == "0.3.0" || c.to == "0.3.2" || c.to == "0.3.3") // its own text, not the general one
		sameGVisor := known && versionAtLeast(c.from, "0.3.0")
		if impact := rows[0].Impact; sameGVisor && (!strings.Contains(impact, "the node-setup pods are replaced, one sandbox machine at a time.") ||
			!strings.Contains(impact, "No other pod is restarted") || strings.Contains(impact, "update gVisor") || strings.Contains(impact, "telemetry")) {
			t.Errorf("sandbox from %s to %s: %s", c.from, c.to, impact)
		}
		if c.name == "sandbox" && strings.Contains(rows[0].Impact, "controller restarts") != (known && c.to != "0.3.0" && c.from != "0.3.2") {
			t.Errorf("sandbox from %s to %s: %s", c.from, c.to, rows[0].Impact)
		}
		if impact := rows[0].Impact; known && !sameGVisor && (!strings.Contains(impact, "gVisor on every sandbox machine") || !strings.Contains(impact, "keep their old gVisor")) {
			t.Errorf("sandbox from %s to %s: %s", c.from, c.to, impact)
		}
		if impact, cut := rows[0].Impact, c.want != ""; known && (strings.Contains(impact, "The image of sandbox-proxy changes") != cut ||
			strings.Contains(impact, "is cut once") != cut || strings.Contains(strings.ToLower(impact), "the proxy stays up") == cut) {
			t.Errorf("sandbox from %s to %s: %s", c.from, c.to, impact)
		}
		if strings.Contains(rows[0].Impact, "changes only the image of sandbox-proxy") { // true of 0.2.6 to 0.2.7 alone
			t.Errorf("%s %s to %s: %s", c.name, c.from, c.to, rows[0].Impact)
		}
	}
}

// Check the plan and customer summary together for the current and historical Kamaji pairs.
func TestKamajiChartMoveImpact(t *testing.T) {
	in := validInstallation(t)
	for _, tc := range []struct {
		from, to       string
		disruptsAgents bool
	}{
		{"0.19.0-rc.1", "", false},
		{"0.19.0", "", false},
		{"0.16.1", "", true},
		{"0.16.1", "0.19.0-rc.1", true},
	} {
		from, ok := Lookup(previousSHA256[tc.from])
		if !ok {
			t.Fatalf("no kept BOM for %s", tc.from)
		}
		to, err := Current()
		if err != nil {
			t.Fatal(err)
		}
		if tc.to != "" {
			to, ok = Lookup(previousSHA256[tc.to])
			if !ok {
				t.Fatalf("no kept BOM for %s", tc.to)
			}
		}
		rows := Classify(from.BOM, to.BOM)
		i := slices.IndexFunc(rows, func(c PlanChange) bool { return c.Cluster == ClusterWorkload && c.Name == "kamaji" })
		if i < 0 || rows[i].Class != ClassChart || rows[i].Blocking != "" {
			t.Fatalf("%s to %s: no allowed Kamaji chart move: %+v", from.Release, to.Release, rows)
		}
		row := rows[i]
		// Isolate Kamaji from unrelated changes such as etcd growth in the older moves.
		got := in.effects([]PlanChange{row})[0]
		impact, effect := "konnectivity agents are not replaced", "Konnectivity agents are not replaced"
		if tc.disruptsAgents {
			impact, effect = "agent's pods are replaced", "webhooks, kubectl logs and kubectl exec fail"
		} else if !strings.Contains(row.Impact, "Only the Kamaji controller is replaced, once") || !strings.Contains(got.What, "Cluster creation, changes, scaling and deletion pause") {
			t.Errorf("%s to %s: controller takeover not described: %q, %+v", from.Release, to.Release, row.Impact, got)
		}
		if !strings.Contains(row.Impact, impact) || got.Interrupts || !strings.Contains(got.What, effect) {
			t.Errorf("%s to %s: %q, %+v; want %q and %q", from.Release, to.Release, row.Impact, got, impact, effect)
		}
	}
}

// Both release lines have an older sandbox proxy than the new chart, so its replicas are replaced. Only 0.18.x can
// already have a registry. A first install is not a restart.
func TestOptionalChartMovesFrom017And018(t *testing.T) {
	cur := must(Current())
	if c := cur.Feature(FeatureRegistry); !slices.Equal(c.UpgradeFrom, []string{"0.1.0", "0.2.0", "0.3.0", "0.3.1"}) {
		t.Fatalf("registry upgradeFrom: %v", c.UpgradeFrom)
	}
	for _, release := range []string{"0.17.0-rc.1", "0.17.0", "0.17.1", "0.18.0-rc.1", "0.18.0", "0.18.1"} {
		for _, tc := range []struct {
			sandbox  *SandboxSpec
			registry *RegistrySpec
			built    *RegistryStatus
		}{
			{},
			{sharedSandbox(), withRegistry(), nil}, // first enable
			{separateSandbox(), withRegistry(), &RegistryStatus{SizeGiB: 100}}, // a run began the install
			{withFunctions(sharedSandbox(), portalURL), withRegistry(), &RegistryStatus{Applied: true, QuotaGiB: 10}},
		} {
			in := validInstallation(t)
			in.Status.BOM = &BOMRef{Release: release, SHA256: previousSHA256[release]}
			if sb := tc.sandbox; sb != nil {
				in.Spec.Sandbox, in.Status.Sandbox = sb, &SandboxStatus{Placement: sb.Placement}
			}
			if strings.HasPrefix(release, "0.18.") {
				in.Spec.Registry, in.Status.Registry = tc.registry, tc.built
			}
			_, up, err := move(in, cur.SHA256)
			if err != nil || up == nil {
				t.Fatalf("no move from %s: %v", release, err)
			}
			i := slices.IndexFunc(up.Changes, func(c PlanChange) bool { return c.Name == FeatureSandbox })
			if (i >= 0) != (tc.sandbox != nil) ||
				i >= 0 && (!strings.Contains(up.Changes[i].Impact, "The image of sandbox-proxy changes") || (up.Changes[i].Wave == nil) != (in.Spec.sandboxMode() == SandboxSeparate)) ||
				slices.ContainsFunc(up.Effects, func(e Effect) bool { return e.Service == "Sandboxes and functions" && e.Interrupts }) != (tc.sandbox != nil) {
				t.Errorf("from %s, %s: unexpected sandbox move: %+v", release, in.Spec.sandboxMode(), up)
			}
			want := in.Status.Registry != nil
			i = slices.IndexFunc(up.Changes, func(c PlanChange) bool { return c.Name == FeatureRegistry && c.Class == ClassChart })
			e := slices.IndexFunc(up.Effects, func(e Effect) bool { return e.Service == "Container registry" })
			if (i >= 0) != want || (e >= 0) != want ||
				want && (!up.Effects[e].Interrupts || !strings.Contains(up.Effects[e].What, "pushes and pulls fail") || !strings.Contains(up.Changes[i].Impact, "volume")) {
				t.Errorf("from %s: row %d, effect %d, want registry restart: %t", release, i, e, want)
			}
		}
	}
}

// The components of the platform cluster that move from the last release. A new one in this list needs a look at effects:
// does it stop something customers use?
func TestEffectsKnowEveryMove(t *testing.T) {
	up := effectsFrom0161(t, func(in *Installation) {
		in.Spec.ObjectStore = &ObjectStoreSpec{Enabled: true}
		storesInstalled(in)
		in.Spec.Sandbox, in.Status.Sandbox = &SandboxSpec{Placement: SandboxShared}, &SandboxStatus{Placement: SandboxShared}
	})
	var got []string
	for _, c := range up.Changes {
		if c.Cluster == ClusterWorkload && c.Class == ClassChart {
			got = append(got, c.Name)
		}
	}
	slices.Sort(got)
	want := []string{"capi-tenant", "cert-manager", "cilium", "cnpg", "kamaji", "kamaji-crds", "kamaji-etcd", "platform", "proxmox-csi", "sandbox", "services-gateway"}
	if !slices.Equal(got, want) {
		t.Errorf("components that move: %v, effects.go was written for %v", got, want)
	}
}
