package registry

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// What a login gets of the scopes a client asks for, one line each: "name:actions" of the pass, or the refusal.
func TestGrant(t *testing.T) {
	const a = "aaaaaaaaaaaaaaaaaaaaaaaa"
	const b = "bbbbbbbbbbbbbbbbbbbbbbbb"
	push := Login{Kind: KindUser, Project: a}
	pull := Login{Kind: KindUser, Project: a, NoPush: RefusedPush}
	build := Login{Kind: KindBuild, Project: a, Repository: a + "/functions/fn-1"}
	for _, c := range []struct {
		name    string
		login   Login
		scopes  []string
		want    string
		refused string
	}{
		{"docker login", pull, nil, "", ""},
		{"push", push, []string{"repository:" + a + "/app:push,pull"}, a + "/app:pull,push", ""},
		{"a name of several parts", push, []string{"repository:" + a + "/team/app:pull"}, a + "/team/app:pull", ""},
		{"pull token pulls", pull, []string{"repository:" + a + "/app:pull"}, a + "/app:pull", ""},
		{"pull token pushes", pull, []string{"repository:" + a + "/app:pull,push"}, "", RefusedPush},
		{"another project", push, []string{"repository:" + b + "/app:pull"}, "", refusedRepository},
		{"push to another project", push, []string{"repository:" + b + "/app:pull,push"}, "", refusedRepository},
		{"a project id that only begins the same", push, []string{"repository:" + a + "a/app:pull"}, "", refusedRepository},
		{"the project itself", push, []string{"repository:" + a + ":pull"}, "", refusedRepository},
		{"no project", push, []string{"repository:app:pull"}, "", refusedRepository},
		{"wildcard", push, []string{"repository:**:pull"}, "", refusedRepository},
		{"wildcard in the project", push, []string{"repository:" + a + "/**:pull"}, "", refusedRepository},
		{"out of the project", push, []string{"repository:" + a + "/../" + b + "/app:pull"}, "", refusedRepository},
		{"every name", push, []string{"repository::pull"}, "", refusedRepository},
		{"the catalog", push, []string{"registry:catalog:*"}, "", refusedRepository},
		{"not a scope", push, []string{"x"}, "", refusedRepository},
		{"delete", push, []string{"repository:" + a + "/app:delete"}, "", refusedAction},
		{"delete beside a push", push, []string{"repository:" + a + "/app:pull,push,delete"}, a + "/app:pull,push", ""},
		{"every action", push, []string{"repository:" + a + "/app:*"}, "", refusedAction},
		{"mount from another project", push, []string{"repository:" + a + "/app:pull,push", "repository:" + b + "/app:pull"}, a + "/app:pull,push", ""},
		{"the same, the other way round", push, []string{"repository:" + b + "/app:pull", "repository:" + a + "/app:pull,push"}, a + "/app:pull,push", ""},
		{"a granted pull does not hide a refused push", push, []string{"repository:" + a + "/app:pull", "repository:" + b + "/app:push"}, "", refusedRepository},
		{"two of its own", pull, []string{"repository:" + a + "/x:pull", "repository:" + a + "/y:pull"}, a + "/x:pull " + a + "/y:pull", ""},
		{"functions, pull", push, []string{"repository:" + a + "/functions/fn-1:pull"}, a + "/functions/fn-1:pull", ""},
		{"functions, push", push, []string{"repository:" + a + "/functions/fn-1:pull,push"}, "", refusedFunctions},
		{"functions itself, push", push, []string{"repository:" + a + "/functions:pull,push"}, "", refusedFunctions},
		{"a name that only begins the same", push, []string{"repository:" + a + "/functions-x:push"}, a + "/functions-x:push", ""},
		{"a build", build, []string{"repository:" + a + "/functions/fn-1:pull,push"}, a + "/functions/fn-1:pull,push", ""},
		{"a build elsewhere", build, []string{"repository:" + a + "/functions/fn-2:pull,push"}, "", refusedRepository},
		{"a build reads elsewhere", build, []string{"repository:" + a + "/app:pull"}, "", refusedRepository},
		{"a login without a project", Login{Kind: KindUser}, []string{"repository:/app:pull"}, "", refusedRepository},
		{"mount from a template", push, []string{"repository:t/" + a + "/abcdef0123456789abcd:pull", "repository:" + a + "/app:push"}, a + "/app:push", ""},
		{"template push beside a pull", push, []string{"repository:" + a + "/app:pull", "repository:t/" + a + "/abcdef0123456789abcd:push"}, "", refusedRepository},
		{"a name too long", push, []string{"repository:" + a + "/" + strings.Repeat("x", 231) + ":pull"}, "", refusedRepository},
	} {
		access, refused := c.login.Grant(c.scopes)
		got := ""
		for _, x := range access {
			if x.Type != "repository" {
				t.Errorf("%s: type %q", c.name, x.Type)
			}
			got += " " + x.Name + ":" + strings.Join(x.Actions, ",")
		}
		if got = strings.TrimSpace(got); got != c.want || refused != c.refused {
			t.Errorf("%s: %q refused %q, want %q refused %q", c.name, got, refused, c.want, c.refused)
		}
	}
}

func TestTemplateRepo(t *testing.T) {
	const id = "abcdef0123456789abcd"
	long := strings.Repeat("a", 40)
	for _, c := range []struct {
		project, name string
		want          bool
	}{
		{"pa", "t/pa/" + id, true}, {"t", "t/t/" + id, true}, {long, "t/" + long + "/" + id, true},
		{"pa", "t/pab/" + id, false}, {"", "t//" + id, false}, {"pa/pb", "t/pa/pb/" + id, false},
		{"p-a", "t/p-a/" + id, false}, {long + "a", "t/" + long + "a/" + id, false},
		{"pa", "pa/t/" + id, false}, {"pa", "t/pa", false}, {"pa", "t/pa/" + id + "/x", false},
		{"pa", "t/pa/" + id[:19], false}, {"pa", "t/pa/" + id + "0", false},
		{"pa", "t/pa/" + strings.ToUpper(id), false}, {"pa", "t/pa/" + id[:19] + "g", false},
		{"pa", "t/pa/" + id + ":tag", false}, {"pa", "t/pa/" + id + "@sha256:x", false},
	} {
		if TemplateRepo(c.project, c.name) != c.want {
			t.Errorf("TemplateRepo(%q, %q): want %v", c.project, c.name, c.want)
		}
		if InProject("t", c.name) || InProject("t/"+c.project, c.name) {
			t.Errorf("%q also passed as an ordinary repository", c.name)
		}
	}
}

func TestGrantRepositoryKinds(t *testing.T) {
	const app, nested, fn = "pa/app", "pa/t/pb/abcdef0123456789abcd", "pa/functions/fn-1"
	const one, two, other = "t/pa/abcdef0123456789abcd", "t/pa/00000000000000000000", "t/pb/abcdef0123456789abcd"
	ordinary := []string{app, nested, fn}
	for _, c := range []struct {
		login      Login
		pull, push []string
	}{
		{Login{Kind: KindUser, Project: "pa"}, ordinary, []string{app, nested}},
		{Login{Kind: KindUser, Project: "pa", NoPush: RefusedPush}, ordinary, nil},
		{Login{Kind: KindCluster, Project: "pa"}, ordinary, nil},
		{Login{Kind: KindFunction, Project: "pa"}, ordinary, nil},
		{Login{Kind: KindSandbox, Project: "pa"}, []string{one, two}, nil},
		{Login{Kind: KindBuild, Project: "pa", Repository: fn}, []string{fn}, []string{fn}},
		{Login{Kind: KindBuild, Project: "pa", Repository: app, NoPush: RefusedPush}, []string{app}, nil},
		{Login{Kind: KindBuild, Project: "pa", Repository: one, NoPush: RefusedPush}, []string{one}, nil},
		{Login{Kind: KindBuild, Project: "pa", Repository: one}, []string{one}, []string{one}},
		{Login{Kind: KindBuild, Project: "pa", Repository: other}, nil, nil},
		{Login{Kind: KindBuild, Project: "pa"}, nil, nil},
		{Login{Kind: KindUser, Project: "pa", Repository: one}, nil, nil},
		{Login{Kind: KindUser, Project: "t"}, nil, nil},
		{Login{Kind: KindPortal, Project: "pa"}, nil, nil}, // the portal is never a login
		{Login{Kind: "unknown", Project: "pa"}, nil, nil},
	} {
		for _, name := range []string{app, nested, fn, "pb/app", one, two, other, one + "/x", "t/pa", "t/pa/app"} {
			for action, names := range map[string][]string{"pull": c.pull, "push": c.push} {
				scope := "repository:" + name + ":" + action
				access, why := c.login.Grant([]string{scope})
				if slices.Contains(names, name) {
					actions := []string{action}
					if action == "push" && name == one {
						actions = []string{"pull", "push"} // the front checks whether the tag exists
					}
					if why != "" || len(access) != 1 || access[0].Name != name || !slices.Equal(access[0].Actions, actions) {
						t.Errorf("%+v: want %s, got %v %q", c.login, scope, access, why)
					}
				} else if len(access) != 0 || why == "" {
					t.Errorf("%+v: want refusal for %s, got %v %q", c.login, scope, access, why)
				}
			}
		}
	}
}

// A pass verifies with the public key, says what was granted, ends in 5 minutes or with its login, and is dated back
// so that a registry whose clock is behind takes it.
func TestSign(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	soon, late := now.Add(90*time.Second), now.Add(time.Hour)
	fraction := soon.Add(900 * time.Millisecond)
	for _, c := range []struct {
		notAfter *time.Time
		ends     time.Time
	}{{nil, now.Add(5 * time.Minute)}, {&late, now.Add(5 * time.Minute)}, {&soon, soon}, {&fraction, soon}} {
		pass, ends, err := Sign(key, Claims{Issuer: "x", Audience: "registry.example.org", Portal: PortalClaim{Project: "p", QuotaBytes: 5}}, now, c.notAfter)
		if err != nil || !ends.Equal(c.ends) {
			t.Fatalf("ends %s, want %s (%v)", ends, c.ends, err)
		}
		part := strings.Split(pass, ".")
		sig, _ := base64.RawURLEncoding.DecodeString(part[2])
		if len(part) != 3 || !ed25519.Verify(pub, []byte(part[0]+"."+part[1]), sig) {
			t.Fatal("the signature does not verify")
		}
		body, _ := base64.RawURLEncoding.DecodeString(part[1])
		want := fmt.Sprintf(`{"iss":"proxcloud","sub":"","aud":"registry.example.org","iat":%d,"exp":%d,"access":[],"proxcloud":{"project":"p","kind":"","quotaBytes":5}}`,
			now.Add(-time.Minute).Unix(), c.ends.Unix())
		if string(body) != want || !json.Valid(body) {
			t.Fatalf("claims\n%s\nwant\n%s", body, want)
		}
	}
}
