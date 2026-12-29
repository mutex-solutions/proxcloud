package project

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	lifeDay       = 24 * time.Hour
	lifeRepo      = "p/ci/team/app"
	lifeDigest    = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	lifePart      = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	lifeSignature = "sha256-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

var lifeNow = time.Date(2026, 3, 10, 12, 15, 0, 0, time.UTC)

func lifeTag(name string, age time.Duration) lifecycleTag {
	return lifecycleTag{registryTag: registryTag{name, lifeDigest}, pushedAt: lifeNow.Add(-age)}
}

func lifeSnapshot(tags ...lifecycleTag) lifecycleSnapshot {
	return lifecycleSnapshot{
		project: &Project{ID: "p", Status: StatusEnabled}, now: lifeNow, historySince: lifeNow.Add(-90 * lifeDay),
		repositories: map[string]lifecycleRepository{lifeRepo: {
			tags: tags, pulls: map[string]time.Time{},
			images: map[string]registryImage{lifeDigest: {digests: []string{lifeDigest, lifePart}}},
		}},
	}
}

func lifeDoc(rules ...lifecycleRule) registryLifecycle {
	return registryLifecycle{Policies: []lifecyclePolicy{{Repositories: "*", Rules: rules}}}
}

func lifePlan(t *testing.T, d registryLifecycle, s lifecycleSnapshot) lifecyclePlan {
	t.Helper()
	plan, err := d.decide(s)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestRegistryLifecycleDocument(t *testing.T) {
	for _, raw := range []string{
		`{}`, `{"mirrors":{"m":{}}}`,
		`{"policies":[{"repositories":"ci/*","protect":["latest","v*"],"rules":[{"tags":"pr-*","olderThanDays":14},{"tags":"*","keepNewest":20,"notPulledDays":30}]}],"mirrors":{"m":{"rules":[{"tags":"*","notPulledDays":7}]}}}`,
	} {
		var d registryLifecycle
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatal(err)
		}
		if err := d.validate("p"); err != nil {
			t.Fatal(err)
		}
		if len(d.Policies) > 0 && (*d.Policies[0].Rules[0].OlderThanDays != 14 || *d.Policies[0].Rules[1].KeepNewest != 20 || *d.Mirrors["m"].Rules[0].NotPulledDays != 7) {
			t.Fatal("lost a limit")
		}
	}
	for _, raw := range []string{
		`{"policies":[{"repositories":"*","protec":["v*"],"rules":[{"tags":"*","olderThanDays":1}]}]}`,
		`{"policies":[{"repositories":"*","rules":[{"tags":"*","notPullDays":2,"keepNewest":1}]}]}`,
		`{"policies":[{"repositories":"*","rules":[{"tags":"*","olderThanDays":1.5}]}]}`,
		`{"policies":[{"repositories":"*","rules":[{"tags":"pr-*","Tags":"*","olderThanDays":1}]}]}`,
		`{"policies":[{"repositories":"*","protect":["stable"],"protect":[],"rules":[{"tags":"*","olderThanDays":1}]}]}`,
		`{"mirrors":{"m":{},"m":{"rules":[{"tags":"*","olderThanDays":1}]}}}`,
		`{"policies":[{"repositories":"*","rules":[{"tags":"*","olderThanDays":1,"notPulledDays": null }]}]}`,
		`{"policies":[{"repositories":"*","rules":[{"tags":"*","olderThanDays":null,"keepNewest":1}]}]}`,
		`{"mirrors":{"m":{"rules":[{"tags":"*","notPulledDays":7,"keepNewest":null}]}}}`,
	} {
		var d registryLifecycle
		if err := json.Unmarshal([]byte(raw), &d); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	rule := lifecycleRule{Tags: "a*b*c*d*", OlderThanDays: new(3650), NotPulledDays: new(3650), KeepNewest: new(10000)}
	p := lifecyclePolicy{Repositories: "a/*/*/*/*", Protect: slices.Repeat([]string{"v*"}, 20), Rules: slices.Repeat([]lifecycleRule{rule}, 10)}
	if err := (registryLifecycle{Policies: slices.Repeat([]lifecyclePolicy{p}, 20)}).validate("p"); err != nil {
		t.Fatal(err)
	}
	bad := []registryLifecycle{
		{Policies: slices.Repeat([]lifecyclePolicy{p}, 20)}, // plus the first policy below
		{Policies: []lifecyclePolicy{{Repositories: "*", Protect: append(p.Protect, "latest")}}},
		{Policies: []lifecyclePolicy{{Repositories: "*", Rules: append(p.Rules, rule)}}},
		{Mirrors: map[string]lifecyclePolicy{"": {}}}, {Mirrors: map[string]lifecyclePolicy{"*": {}}},
		{Mirrors: map[string]lifecyclePolicy{"m": p}}, {Mirrors: map[string]lifecyclePolicy{"m": {Rules: []lifecycleRule{{Tags: "*"}}}}},
		lifeDoc(lifecycleRule{Tags: "*"}), lifeDoc(lifecycleRule{OlderThanDays: new(1)}),
		lifeDoc(lifecycleRule{Tags: "*", OlderThanDays: new(0), KeepNewest: new(1)}),
		lifeDoc(lifecycleRule{Tags: "*", OlderThanDays: new(3651)}),
		lifeDoc(lifecycleRule{Tags: "*", NotPulledDays: new(-1)}),
		lifeDoc(lifecycleRule{Tags: "*", NotPulledDays: new(3651)}),
		lifeDoc(lifecycleRule{Tags: "*", KeepNewest: new(0), OlderThanDays: new(1)}),
		lifeDoc(lifecycleRule{Tags: "*", KeepNewest: new(10001)}),
	}
	for _, pattern := range []string{"", "a//b", "../*", "a?", "a*/*/*/*/*", " x", strings.Repeat("a", 256)} {
		bad = append(bad, registryLifecycle{Policies: []lifecyclePolicy{{Repositories: pattern}}})
	}
	for _, pattern := range []string{"", "a/b", "[ab]", "v?", "a*b*c*d*e*", "x\n", strings.Repeat("a", 129)} {
		bad = append(bad, lifeDoc(lifecycleRule{Tags: pattern, OlderThanDays: new(1)}),
			registryLifecycle{Policies: []lifecyclePolicy{{Repositories: "*", Protect: []string{pattern}}}})
	}
	for _, d := range bad {
		// Even an invalid policy below a matching one must stop the whole decision.
		d.Policies = append(lifeDoc(lifecycleRule{Tags: "*", OlderThanDays: new(1)}).Policies, d.Policies...)
		if plan, err := d.decide(lifeSnapshot(lifeTag("old", lifeDay))); err == nil || len(plan.remove) != 0 {
			t.Errorf("accepted invalid document: %+v", d)
		}
	}
}

func TestRegistryLifecycleEmptyWildcards(t *testing.T) {
	name := strings.Repeat("a", 128)
	d := lifeDoc(lifecycleRule{Tags: name + "*", OlderThanDays: new(1)})
	d.Policies[0].Protect = []string{"*" + name}
	if err := d.validate("p"); err != nil {
		t.Error(err)
	}
	// At 255 bytes including "p/", the first star needs to be empty, the second cannot be.
	repo := strings.Repeat("b", 251)
	d.Policies[0].Repositories = repo + "*/*"
	s := lifeSnapshot(lifeTag(name, lifeDay))
	s.repositories = map[string]lifecycleRepository{"p/" + repo + "/x": s.repositories[lifeRepo]}
	if plan := lifePlan(t, d, s); plan.kept["protected"] != 1 {
		t.Fatal(plan)
	}
}

func TestRegistryLifecycleMatch(t *testing.T) {
	for _, c := range []struct {
		pattern, name string
		want          bool
	}{
		{"ci/*", "ci/team/app", true}, {"ci/*", "other/ci/app", false}, {"ci/*", "ci", false},
		{"v1", "v10", false}, {"v*", "V2", false}, {"v*", "v", true}, {"v1.*", "v1x2", false},
		{"*end", "ending", false}, {"*end", "the-end", true}, {"ab*bc", "abc", false},
		{"a*b*c*d*e", "axbxcxdxe", true}, {"a*b*c*d*e", "acbde", false}, {"a**b", "ab", true},
		{"*a*a*", "a", false}, {"*a*a", "aba", true}, {"*a*b", "abx", false},
	} {
		if got := lifecycleMatch(c.pattern, c.name); got != c.want {
			t.Errorf("%q matches %q: got %t", c.pattern, c.name, got)
		}
	}
}

func TestRegistryLifecycleOrder(t *testing.T) {
	old := lifecycleRule{Tags: "*", OlderThanDays: new(1)}
	ci := lifecyclePolicy{Repositories: "ci/*", Protect: []string{"v*"}, Rules: []lifecycleRule{
		{Tags: "pr-*", OlderThanDays: new(14)}, {Tags: "*", KeepNewest: new(1)},
	}}
	fallback := lifecyclePolicy{Repositories: "*", Protect: []string{"latest"}, Rules: []lifecycleRule{old}}
	d := registryLifecycle{Policies: []lifecyclePolicy{ci, fallback}}
	s := lifeSnapshot(lifeTag("latest", 10*lifeDay), lifeTag("pr-1", 14*lifeDay), lifeTag("pr-2", lifeDay),
		lifeTag("v1", 0), lifeTag("V1", 7*lifeDay), lifeTag("proxcloud-pin", 0), lifeTag("running", 0))
	s.needs = []registryNeed{{repository: lifeRepo, tag: "running"}}
	s.repositories["p/ci/other"] = lifecycleRepository{tags: []lifecycleTag{lifeTag("only", 90*lifeDay)}}
	s.repositories["p/dev"] = lifecycleRepository{tags: []lifecycleTag{lifeTag("v1", lifeDay), lifeTag("latest", lifeDay)}}
	got := lifePlan(t, d, s)
	var lines []string
	for _, line := range got.remove {
		lines = append(lines, fmt.Sprintf("%s:%s %d/%d", line.repository, line.name, line.policy, line.rule))
	}
	want := []string{lifeRepo + ":latest 1/2", lifeRepo + ":pr-1 1/1", "p/dev:v1 2/1"}
	if !slices.Equal(lines, want) || got.kept["protected"] != 2 || got.kept["newest"] != 2 || got.kept["recent push"] != 1 || got.held["function"] != 1 || got.held["platform tag"] != 1 {
		t.Fatalf("got %v, kept %v, held %v; want %v", lines, got.kept, got.held, want)
	}
	for _, c := range []struct {
		name     string
		policies []lifecyclePolicy
	}{
		{"off", nil}, {"no repository fits", []lifecyclePolicy{{Repositories: "ci/team", Rules: []lifecycleRule{old}}}},
		{"first policy empty", []lifecyclePolicy{{Repositories: "ci/team/app"}, fallback}},
		{"no rule fits", []lifecyclePolicy{{Repositories: "ci/*", Rules: ci.Rules[:1]}, fallback}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if plan := lifePlan(t, registryLifecycle{Policies: c.policies}, lifeSnapshot(lifeTag("x", 30*lifeDay))); len(plan.remove) != 0 {
				t.Fatal(plan.remove)
			}
		})
	}
}

func TestRegistryLifecycleHoldsImportSource(t *testing.T) {
	d := lifeDoc(lifecycleRule{Tags: "*", OlderThanDays: new(1)})
	d.Policies[0].Protect = []string{"stable"}
	s := lifeSnapshot(lifeTag("stable", 2*lifeDay))
	s.needs = []registryNeed{{repository: lifeRepo, digest: lifeDigest, importAttempt: "attempt"}}
	if plan := lifePlan(t, d, s); len(plan.remove) != 0 || plan.held["sandbox import"] != 1 {
		t.Fatalf("held source entered the deletion plan: %+v", plan)
	}
}

func TestRegistryLifecycleDates(t *testing.T) {
	age := lifecycleRule{Tags: "*", OlderThanDays: new(7)}
	idle := lifecycleRule{Tags: "*", NotPulledDays: new(7)}
	both := lifecycleRule{Tags: "*", OlderThanDays: new(14), NotPulledDays: new(7), KeepNewest: new(1)}
	week, fortnight := 7*lifeDay, 14*lifeDay
	ago := func(age time.Duration) time.Time { return lifeNow.Add(-age) }
	var zero time.Time
	for _, c := range []struct {
		name                      string
		rule                      lifecycleRule
		push, seen, pull, history time.Time
		want                      bool
	}{
		{"exactly seven days", age, ago(week), zero, zero, zero, true},
		{"one nanosecond short", age, ago(week - 1), zero, zero, ago(fortnight), false},
		{"push at decision", age, lifeNow, zero, zero, ago(fortnight), false},
		{"a pull does not change push age", age, ago(week), zero, lifeNow, zero, true},
		{"old tag first seen today", age, zero, lifeNow, zero, ago(fortnight), false},
		{"first seen exactly seven days ago", age, zero, ago(week), zero, ago(fortnight), true},
		{"neither date known", age, zero, zero, zero, ago(fortnight), false},
		{"never pulled", idle, ago(week), zero, zero, ago(week), true},
		{"never pulled before first seen", idle, zero, ago(week - 1), zero, ago(fortnight), false},
		{"pull at decision", idle, ago(fortnight), zero, lifeNow, ago(fortnight), false},
		{"exact last pull", idle, ago(fortnight), zero, ago(week), ago(fortnight), true},
		{"restart", idle, ago(fortnight), zero, ago(week), ago(week - 1), false},
		{"unknown history start", idle, ago(fortnight), zero, zero, zero, false},
		{"moved to an image pulled long ago", idle, lifeNow, ago(fortnight), ago(fortnight), ago(fortnight), false},
		{"known pull but unknown push", idle, zero, zero, ago(week), ago(fortnight), false},
		{"all three limits", both, ago(fortnight), zero, ago(week), ago(week), true},
		{"too young", both, ago(fortnight - 1), zero, ago(week), ago(fortnight), false},
		{"recently pulled", both, ago(fortnight), zero, ago(week - 1), ago(fortnight), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tag := lifecycleTag{registryTag{"candidate", lifeDigest}, c.push, c.seen}
			s := lifeSnapshot(tag, lifeTag("newest", 0))
			s.historySince = c.history
			if !c.pull.IsZero() {
				s.repositories[lifeRepo].pulls[lifeDigest] = c.pull
			}
			plan := lifePlan(t, lifeDoc(c.rule), s)
			if !c.want && len(plan.remove) != 0 || c.want && (len(plan.remove) != 1 || plan.remove[0].lifecycleTag != tag || plan.remove[0].lastPulledAt != c.pull) {
				t.Fatalf("got %+v; want removal %t", plan, c.want)
			}
		})
	}
}

func TestRegistryLifecycleHolds(t *testing.T) {
	age := lifecycleRule{Tags: "*", OlderThanDays: new(1)}
	idle := lifecycleRule{Tags: "*", NotPulledDays: new(1)}
	for _, c := range []struct {
		name   string
		rule   lifecycleRule
		change func(*lifecycleSnapshot, *lifecycleRepository)
	}{
		{"functions root", age, func(s *lifecycleSnapshot, r *lifecycleRepository) {
			s.repositories = map[string]lifecycleRepository{"p/functions": *r}
		}},
		{"function build", age, func(s *lifecycleSnapshot, r *lifecycleRepository) {
			s.repositories = map[string]lifecycleRepository{"p/functions/build": *r}
		}},
		{"sandbox template", age, func(s *lifecycleSnapshot, r *lifecycleRepository) {
			s.repositories = map[string]lifecycleRepository{"t/p/template": *r}
		}},
		{"another project", age, func(s *lifecycleSnapshot, r *lifecycleRepository) {
			s.repositories = map[string]lifecycleRepository{"other/app": *r}
		}},
		{"deployment or import pin", age, func(_ *lifecycleSnapshot, r *lifecycleRepository) { r.tags[0].name = "proxcloud-copy" }},
		{"running tag", age, func(s *lifecycleSnapshot, _ *lifecycleRepository) {
			s.needs = []registryNeed{{repository: lifeRepo, tag: "ci"}}
		}},
		{"rollback digest", age, func(s *lifecycleSnapshot, _ *lifecycleRepository) {
			s.needs = []registryNeed{{repository: lifeRepo, digest: lifeDigest}}
		}},
		{"rollback by index part", age, func(s *lifecycleSnapshot, _ *lifecycleRepository) {
			s.needs = []registryNeed{{repository: lifeRepo, digest: lifePart}}
		}},
		{"rollback with missing index", age, func(s *lifecycleSnapshot, r *lifecycleRepository) {
			s.needs = []registryNeed{{repository: lifeRepo, digest: lifePart}}
			r.images = nil
		}},
		{"pull of index part", idle, func(_ *lifecycleSnapshot, r *lifecycleRepository) {
			r.pulls[lifeDigest], r.pulls[lifePart] = lifeNow.Add(-lifeDay), lifeNow
		}},
		{"incomplete index", idle, func(_ *lifecycleSnapshot, r *lifecycleRepository) {
			r.images[lifeDigest] = registryImage{digests: []string{lifeDigest}, partial: true}
		}},
		{"index missing its own digest", idle, func(_ *lifecycleSnapshot, r *lifecycleRepository) {
			r.images[lifeDigest] = registryImage{digests: []string{lifePart}}
			r.pulls[lifeDigest] = lifeNow
		}},
		{"missing notes", idle, func(_ *lifecycleSnapshot, r *lifecycleRepository) { r.pulls = nil }},
		{"unknown pull date", idle, func(_ *lifecycleSnapshot, r *lifecycleRepository) { r.pulls[lifeDigest] = time.Time{} }},
		{"untagged referrer", age, func(_ *lifecycleSnapshot, r *lifecycleRepository) { r.tags[0].name = "" }},
		{"missing digest", age, func(_ *lifecycleSnapshot, r *lifecycleRepository) { r.tags[0].digest = "" }},
		{"unknown clock", age, func(s *lifecycleSnapshot, _ *lifecycleRepository) { s.now = time.Time{} }},
		{"no project", age, func(s *lifecycleSnapshot, _ *lifecycleRepository) { s.project = nil }},
		{"project suspended", age, func(s *lifecycleSnapshot, _ *lifecycleRepository) { s.project.Status = StatusDisabled }},
		{"project deleting", age, func(s *lifecycleSnapshot, _ *lifecycleRepository) { s.project.Status = StatusDeleteInProgress }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := lifeSnapshot(lifeTag("ci", lifeDay))
			r := s.repositories[lifeRepo]
			c.change(&s, &r)
			if _, ok := s.repositories[lifeRepo]; ok {
				s.repositories[lifeRepo] = r
			}
			if plan := lifePlan(t, lifeDoc(c.rule), s); len(plan.remove) != 0 {
				t.Fatal(plan.remove)
			}
		})
	}
}

func TestRegistryLifecycleSnapshot(t *testing.T) {
	d := lifeDoc(lifecycleRule{Tags: "index", OlderThanDays: new(1)})
	part := lifeTag("linux", lifeDay)
	part.digest = lifePart
	s := lifeSnapshot(lifeTag("index", lifeDay), part, lifeTag("proxcloud-pin", lifeDay))
	// The parts and attestations of an index are not candidates. A separately tagged part has its own decision.
	s.needs = []registryNeed{{repository: "p/other", digest: lifePart}}
	plan := lifePlan(t, d, s)
	if len(plan.remove) != 1 || plan.remove[0].name != "index" || plan.remove[0].digest != lifeDigest || plan.kept["no matching rule"] != 1 {
		t.Fatal(plan)
	}
	if off := lifePlan(t, registryLifecycle{}, s); off.held["platform tag"] != 1 || off.kept["no rules"] != 2 {
		t.Errorf("a platform hold must come before the policy: %+v", off)
	}
	// Two observations of a moving tag are not a snapshot. Do not act on the older row or count the tag twice.
	s = lifeSnapshot(lifeTag("index", lifeDay), lifeTag("index", 0))
	if plan, err := d.decide(s); err == nil || len(plan.remove) != 0 {
		t.Errorf("ambiguous snapshot: %+v, %v", plan, err)
	}
}

func TestRegistryLifecycleMirrors(t *testing.T) {
	cache := lifecyclePolicy{Protect: []string{"latest"}, Rules: []lifecycleRule{{Tags: "*", NotPulledDays: new(7)}}}
	d := lifeDoc(lifecycleRule{Tags: "*", OlderThanDays: new(1)})
	d.Mirrors = map[string]lifecyclePolicy{"m": cache, "off": {}}
	for _, c := range []struct {
		name, id string
		ready    bool
		want     []string
	}{
		{"mirror ignores restart and project default", "m", true, []string{"old"}},
		{"upstream away or login refused", "m", false, nil},
		{"unknown mirror", "other", true, nil}, {"off", "off", true, nil},
		{"ordinary repository with mirror prefix", "", false, []string{"young", "latest", "old"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := lifeSnapshot(lifeTag("old", 7*lifeDay), lifeTag("young", lifeDay), lifeTag("latest", 7*lifeDay))
			s.historySince = lifeNow
			r := s.repositories[lifeRepo]
			r.mirrorID, r.mirrorReady = c.id, c.ready
			s.repositories = map[string]lifecycleRepository{"p/mirror/cache/app": r}
			var got []string
			for _, line := range lifePlan(t, d, s).remove {
				if line.mirrorID != c.id || (line.policy == 0) != (c.id != "") || line.rule != 1 {
					t.Fatal(line)
				}
				got = append(got, line.name)
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestRegistryLifecycleSignatures(t *testing.T) {
	sig := func(suffix string) lifecycleTag {
		tag := lifeTag(lifeSignature+suffix, 0)
		tag.digest = lifePart
		return tag
	}
	for _, suffix := range []string{".sig", ".att", ".sbom"} {
		// A signature follows its subject even if the rule would not match the signature itself.
		d := lifeDoc(lifecycleRule{Tags: "old", OlderThanDays: new(1)})
		plan := lifePlan(t, d, lifeSnapshot(lifeTag("old", lifeDay), sig(suffix), sig(suffix+"-other")))
		if len(plan.remove) != 2 || plan.remove[1].name != lifeSignature+suffix {
			t.Errorf("suffix %s: %+v", suffix, plan)
		}
	}
	old, alias := lifeTag("old", 10*lifeDay), lifeTag("alias", 8*lifeDay)
	stable := lifeTag("stable", 12*lifeDay)
	unresolved := stable
	unresolved.digest = ""
	other := lifeTag("other", lifeDay)
	other.digest = lifePart
	d := lifeDoc(lifecycleRule{Tags: "alias", OlderThanDays: new(1)}, lifecycleRule{Tags: "*", KeepNewest: new(1)})
	d.Policies[0].Protect = []string{"*.att", "stable"}
	for _, c := range []struct {
		name string
		tags []lifecycleTag
		want []string
	}{
		{"signatures only", nil, nil}, {"newest excludes signatures", []lifecycleTag{old}, nil},
		{"another tag stays", []lifecycleTag{alias, old}, []string{"alias"}},
		{"protected alias", []lifecycleTag{other, old, stable}, []string{"old"}},
		{"unresolved alias", []lifecycleTag{other, old, unresolved}, []string{"old"}},
		{"last tag takes signatures", []lifecycleTag{other, alias, old}, []string{"alias", "old", lifeSignature + ".sbom", lifeSignature + ".sig"}},
		{"pin keeps signature", []lifecycleTag{other, old, lifeTag("proxcloud-deploy", lifeDay)}, []string{"old"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := lifeSnapshot(append(c.tags, sig(".sig"), sig(".att"), sig(".sbom"))...)
			s.repositories["p/other"] = lifecycleRepository{tags: []lifecycleTag{sig(".sig")}}
			var got []string
			for _, line := range lifePlan(t, d, s).remove {
				if strings.HasPrefix(line.name, lifeSignature) && (line.rule != 2 || line.subject != lifeDigest || line.repository != lifeRepo) {
					t.Fatal(line)
				}
				got = append(got, line.name)
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestRegistryLifecycleNewestTies(t *testing.T) {
	d := lifeDoc(lifecycleRule{Tags: "*", KeepNewest: new(2)})
	seen := lifecycleTag{registryTag: registryTag{"legacy", lifeDigest}, firstSeenAt: lifeNow.Add(-lifeDay)}
	unknown := lifecycleTag{registryTag: registryTag{"unknown", lifeDigest}}
	s := lifeSnapshot(lifeTag("z", 2*lifeDay), seen, unknown, lifeTag("new", 0), lifeTag("tie", lifeDay))
	plan := lifePlan(t, d, s)
	if len(plan.remove) != 1 || plan.remove[0].name != "z" || plan.kept["newest"] != 3 || plan.held["push date unknown"] != 1 {
		t.Fatal(plan)
	}
	// All dated tags meet both time limits. An undated tag cannot displace one of them.
	d = lifeDoc(lifecycleRule{Tags: "*", KeepNewest: new(1), OlderThanDays: new(1), NotPulledDays: new(1)})
	plan = lifePlan(t, d, lifeSnapshot(lifeTag("old", 2*lifeDay), unknown, seen, lifeTag("tie", lifeDay)))
	if len(plan.remove) != 1 || plan.remove[0].name != "old" || plan.kept["newest"] != 2 {
		t.Fatal(plan)
	}
}

func TestRegistryLifecycleInvariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(17, 41))
	for trial := range 150 {
		n := 1 + rng.IntN(10)
		d := lifeDoc(lifecycleRule{Tags: "ci-*", KeepNewest: &n}, lifecycleRule{Tags: "*", KeepNewest: &n})
		d.Policies[0].Protect = []string{"*keep*"}
		s := lifeSnapshot()
		tags := make([]lifecycleTag, 10+rng.IntN(75))
		held := map[string]bool{}
		for i := range tags {
			prefix := []string{"ci-", "other-", "ci-keep-", "proxcloud-"}[rng.IntN(4)]
			name := fmt.Sprintf("%s%d", prefix, i)
			tags[i] = lifeTag(name, time.Duration(rng.IntN(12))*lifeDay)
			if rng.IntN(5) == 0 {
				s.needs = append(s.needs, registryNeed{repository: lifeRepo, tag: name})
				held[name] = true
			}
			held[name] = held[name] || prefix == "ci-keep-" || prefix == "proxcloud-"
		}
		s.repositories[lifeRepo] = lifecycleRepository{tags: tags}
		before := slices.Clone(tags)
		plan := lifePlan(t, d, s)
		if !slices.Equal(tags, before) || len(lifePlan(t, registryLifecycle{}, s).remove) != 0 {
			t.Fatalf("trial %d: input changed or off removed tags", trial)
		}
		removed := map[string]int{}
		for _, line := range plan.remove {
			removed[line.name] = line.rule
		}
		// Count strictly newer peers directly, independently of the evaluator's sort.
		for _, tag := range tags {
			ci := strings.HasPrefix(tag.name, "ci-")
			newer := 0
			for _, peer := range tags {
				if !held[peer.name] && strings.HasPrefix(peer.name, "ci-") == ci && peer.pushedAt.After(tag.pushedAt) {
					newer++
				}
			}
			want := 0
			if !held[tag.name] && newer >= n {
				want = 2
				if ci {
					want = 1
				}
			}
			if got := removed[tag.name]; got != want {
				t.Fatalf("trial %d: %s got rule %d, want %d (held %t, %d newer, keep %d)", trial, tag.name, got, want, held[tag.name], newer, n)
			}
		}
		rng.Shuffle(len(tags), func(i, j int) { tags[i], tags[j] = tags[j], tags[i] })
		if !reflect.DeepEqual(plan, lifePlan(t, d, s)) {
			t.Fatalf("trial %d: order changed the plan", trial)
		}
	}
}

func TestRegistryLifecycleLargeRepository(t *testing.T) {
	tags := make([]lifecycleTag, 10000)
	for i := range tags {
		tags[i] = lifeTag(fmt.Sprintf("build-%d", i), time.Duration(i)*time.Minute)
	}
	d := lifeDoc(lifecycleRule{Tags: "*", KeepNewest: new(20)})
	s := lifeSnapshot(tags...)
	plan := lifePlan(t, d, s)
	if len(plan.remove) != 9980 || plan.remove[0].name != "build-20" || !reflect.DeepEqual(plan, lifePlan(t, d, s)) {
		t.Fatal("expected two identical tag-only plans keeping the newest 20")
	}
}
