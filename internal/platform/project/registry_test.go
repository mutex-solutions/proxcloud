package project

import (
	"testing"
	"time"
)

// The port of HTTPS names the same registry whether it is written or not. Any other port is another registry.
func TestRegistryReference(t *testing.T) {
	const digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	for _, c := range []struct {
		host, image string
		want        registryNeed
		ok          bool
	}{
		{"registry.example.org", "registry.example.org/p/app:v1", registryNeed{repository: "p/app", tag: "v1"}, true},
		{"registry.example.org", "Registry.example.org:443/p/app", registryNeed{repository: "p/app", tag: "latest"}, true},
		{"registry.example.org:443", "registry.example.org/p/app:v1@" + digest, registryNeed{repository: "p/app", digest: digest}, true},
		{"registry.example.org:443", "registry.example.org:443/p/app@" + digest, registryNeed{repository: "p/app", digest: digest}, true},
		{"registry.example.org:8443", "registry.example.org:8443/p/app:v1", registryNeed{repository: "p/app", tag: "v1"}, true},
		{"registry.example.org", "registry.example.org:8443/p/app:v1", registryNeed{}, false},
		{"registry.example.org:8443", "registry.example.org/p/app:v1", registryNeed{}, false},
		{"registry.example.org:8443", "registry.example.org:443/p/app:v1", registryNeed{}, false},
		{"registry.example.org", "docker.io/p/app:v1", registryNeed{}, false},
	} {
		if got, ok := registryReference(c.host, c.image); ok != c.ok || ok && got != c.want {
			t.Errorf("%s in %s: %+v %v, want %+v %v", c.image, c.host, got, ok, c.want, c.ok)
		}
	}
}

func TestRegistryLastPullOfIndex(t *testing.T) {
	latest := time.Unix(100, 0)
	tag := registryTag{"v1", "index"}
	dates := registryDates{
		tags:  map[registryTag]registryTagDates{tag: {PushedAt: &latest}},
		pulls: map[string]time.Time{"index": time.Unix(90, 0), "a": latest, "b": time.Unix(80, 0)},
	}
	if got := dates.of(registryTag{"v1", "a"}, registryImage{digests: []string{"a"}}); got.PushedAt != nil || got.LastPulledAt != nil {
		t.Fatalf("a tag moved to another image before the next poll: %+v", got)
	}
	im := registryImage{digests: []string{"index", "a", "b"}}
	if got := dates.of(tag, im).LastPulledAt; got == nil || !got.Equal(latest) {
		t.Fatalf("last pull: %v, want the newest among all parts", got)
	}
	im.partial = true
	if got := dates.of(tag, im).LastPulledAt; got != nil {
		t.Fatalf("last pull: %v, a part outside the limit may have a later pull", got)
	}
}
