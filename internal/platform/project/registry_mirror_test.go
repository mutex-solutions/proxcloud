package project

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestRegistryMirrorConfiguration(t *testing.T) {
	cfg := externalservice.RegistryConfig{Host: "cache.example"}
	anon := mirrorInput{Anonymous: true}
	if anon.valid("ghcr.io", cfg) {
		t.Fatal("enabled by default")
	}
	cfg.Mirrors = externalservice.RegistryMirrors{Enabled: true, Anonymous: true, AnyPublic: true, Hosts: []string{"ghcr.io"}}
	for _, host := range []string{"cache.example", "docker.io", "registry-1.docker.io", "127.0.0.1", "ghcr.io:443", "user@ghcr.io", "https://ghcr.io", "ghcr.io/app"} {
		if anon.valid(host, cfg) {
			t.Error(host)
		}
	}
	if !anon.valid("ghcr.io", cfg) || !(mirrorInput{Username: "robot", Password: "fake", TestImage: "team/app:v1"}).valid("images.example", cfg) || (mirrorInput{}).valid("ghcr.io", cfg) {
		t.Error("explicit login selection")
	}
	// registry.k8s.io takes no login, so its switch works only together with anonymous pulls.
	robot := mirrorInput{Username: "robot", Password: "fake", TestImage: "pause:3.10"}
	cfg.Mirrors = externalservice.RegistryMirrors{Enabled: true, Anonymous: true, Hosts: []string{"registry.k8s.io"}}
	if !anon.valid("registry.k8s.io", cfg) || robot.valid("registry.k8s.io", cfg) {
		t.Error("registry.k8s.io must be anonymous")
	}
	cfg.Mirrors.Anonymous = false
	if anon.valid("registry.k8s.io", cfg) || robot.valid("registry.k8s.io", cfg) {
		t.Error("registry.k8s.io without anonymous pulls")
	}
	m := registryMirror{Login: &fnSecret{Sealed: "not-public"}, Version: "private"}
	m.Host = "ghcr.io"
	m.record(&registry.MirrorReport{Status: 429}, time.Now())
	b, err := json.Marshal(m.mirrorView)
	if err != nil || strings.Contains(string(b), "private") || strings.Contains(string(b), "not-public") || m.Last429 == nil {
		t.Error("unsafe view")
	}
	row, err := json.Marshal(m)
	var other registryMirror
	if err != nil || json.Unmarshal(row, &other) != nil || other.Host != m.Host || other.Login == nil {
		t.Error("stored mirror round trip")
	}
	login := registry.Login{Project: "pa", Kind: registry.KindUser, Mirrors: []string{"ghcr.io"}}
	for path, deny := range map[string]bool{"pa/mirror/ghcr.io/app": true, "pa/mirror/ghcr.io": true, "pa/mirror/ghcr.io.other/app": false, "pa/mirror/own": false} {
		if _, reason := login.Grant([]string{"repository:" + path + ":push"}); (reason != "") != deny {
			t.Error(path)
		}
	}
}

func TestMirrorDefaultAndPausedCleanup(t *testing.T) {
	m := registryMirror{mirrorView: mirrorView{Host: "ghcr.io"}}
	cfg := externalservice.RegistryConfig{Mirrors: externalservice.RegistryMirrors{Enabled: true, Anonymous: true, Hosts: []string{m.Host}}}
	for _, status := range []int{200, 401, 403, 429, 503} {
		m.record(&registry.MirrorReport{Status: status}, lifeNow)
		cleans := status == 200 || status == 403 // 403: only the quota refused
		if m.ready(cfg) != cleans {
			t.Error(status)
		}
		s := lifeSnapshot(lifeTag("old", 8*lifeDay), lifeTag("new", lifeDay))
		r := s.repositories[lifeRepo]
		r.mirrorID = m.Host
		r.mirrorReady = m.ready(cfg)
		s.repositories = map[string]lifecycleRepository{"p/mirror/ghcr.io/app": r}
		doc := registryLifecycle{Mirrors: map[string]lifecyclePolicy{m.Host: defaultMirrorPolicy()}}
		plan := lifePlan(t, doc, s)
		if (len(plan.remove) == 1) != cleans {
			t.Fatalf("status %d: %+v", status, plan)
		}
		if len(plan.remove) > 0 {
			l := lifecycleLineOf("p", plan.remove[0])
			if l.Tag != "old" || l.MirrorID != m.Host || l.Policy != 0 {
				t.Error(l)
			}
		}
		doc.Mirrors[m.Host].Rules[0].NotPulledDays = new(30)
		if len(lifePlan(t, doc, s).remove) > 0 {
			t.Error("30-day rule ignored")
		}
	}
}
