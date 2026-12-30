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
	if !anon.valid("ghcr.io", cfg) || !(mirrorInput{Username: "robot", Password: "fake"}).valid("images.example", cfg) || (mirrorInput{}).valid("ghcr.io", cfg) {
		t.Error("explicit login selection")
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
