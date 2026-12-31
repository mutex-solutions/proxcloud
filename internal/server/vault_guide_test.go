package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

// guideBlocks are the fenced examples of the customer guide by language,
// without the indentation of a numbered step.
func guideBlocks(t *testing.T) (string, map[string][]string) {
	t.Helper()
	raw, err := os.ReadFile("../../web/client/src/docs/content/guides/vault.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := map[string][]string{}
	lang, indent, body := "", "", ""
	for line := range strings.Lines(string(raw)) {
		fence := strings.TrimSpace(line)
		switch {
		case lang == "" && strings.HasPrefix(fence, "```"):
			lang, indent, body = strings.TrimPrefix(fence, "```"), line[:strings.Index(line, "`")], ""
		case lang != "" && fence == "```":
			blocks[lang] = append(blocks[lang], body)
			lang = ""
		case lang != "":
			body += strings.TrimPrefix(line, indent)
		}
	}
	return string(raw), blocks
}

// The samples of the guide run without a change but for names: the settings of
// the Agent are read as written, and the requests that the pinned Agent makes
// of them pass the edge and the portal.
func TestVaultGuideSamples(t *testing.T) {
	guide, blocks := guideBlocks(t)
	if len(blocks["yaml"]) != 1 || len(blocks["hcl"]) != 1 || len(blocks["ini"]) != 3 {
		t.Fatal("the pod and the Linux service samples", len(blocks["yaml"]), len(blocks["hcl"]), len(blocks["ini"]))
	}
	if regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-|\b(hvs|sbr|s)\.[A-Za-z0-9]{8}|BAO_TOKEN=|-token[= ]|secret_id=[^.]|--from-literal|kind: Secret`).MatchString(guide) {
		t.Error("a credential in a sample, an argument or the environment")
	}

	type container struct {
		Name          string
		RestartPolicy string `yaml:"restartPolicy"`
		Env           []any
		EnvFrom       []any `yaml:"envFrom"`
		VolumeMounts  []struct {
			Name      string
			MountPath string `yaml:"mountPath"`
			ReadOnly  bool   `yaml:"readOnly"`
		} `yaml:"volumeMounts"`
	}
	var doc struct {
		Kind string
		Data map[string]string
		Spec struct {
			InitContainers []container `yaml:"initContainers"`
			Containers     []container
			Volumes        []struct {
				Name   string
				Secret struct {
					SecretName string `yaml:"secretName"`
				}
				EmptyDir struct{ Medium string } `yaml:"emptyDir"`
			}
		}
	}
	config, pod := doc, doc
	d := yaml.NewDecoder(bytes.NewBufferString(blocks["yaml"][0]))
	if err := d.Decode(&config); err != nil || config.Kind != "ConfigMap" {
		t.Fatal(config.Kind, err)
	}
	if err := d.Decode(&pod); err != nil || pod.Kind != "Pod" || len(pod.Spec.InitContainers) != 1 || len(pod.Spec.Containers) != 1 {
		t.Fatal(pod.Kind, err)
	}
	if pod.Spec.InitContainers[0].RestartPolicy != "Always" {
		t.Error("the Agent ends before the application starts")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		t.Fatal("more objects than the test knows", err)
	}
	volumes := map[string]string{}
	for _, v := range pod.Spec.Volumes {
		switch {
		case v.Secret.SecretName != "":
			volumes[v.Name] = "ids"
		case v.EmptyDir.Medium == "Memory":
			volumes[v.Name] = "memory"
		}
	}
	// Only the Agent sees the IDs, read-only; the application reads the output.
	mounts := func(c container) string {
		var out []string
		for _, m := range c.VolumeMounts {
			if kind := volumes[m.Name]; kind != "" {
				if m.ReadOnly {
					kind += " read-only"
				}
				out = append(out, m.MountPath+" "+kind)
			}
		}
		if len(c.Env)+len(c.EnvFrom) != 0 {
			t.Error("environment of", c.Name)
		}
		return strings.Join(out, ", ")
	}
	if got := mounts(pod.Spec.InitContainers[0]); got != "/vault/login ids read-only, /vault/secrets memory" {
		t.Error("the Agent mounts", got)
	}
	if got := mounts(pod.Spec.Containers[0]); got != "/vault/secrets memory read-only" {
		t.Error("the application mounts", got)
	}
	if unit := blocks["ini"][0]; !strings.Contains(unit, "\nRuntimeDirectory=shop-vault\n") || !strings.Contains(unit, " -config=/etc/shop-vault/agent.hcl\n") {
		t.Error("the service does not write below /run")
	}
	if !strings.Contains(blocks["ini"][1], "PathChanged=/run/shop-vault/password\n") {
		t.Error("the reload watches another file")
	}

	for name, sample := range map[string]struct{ config, ids, output string }{
		"pod":           {config.Data["agent.hcl"], "/vault/login/", "/vault/secrets/"},
		"Linux service": {blocks["hcl"][0], "/etc/shop-vault/", "/run/shop-vault/"},
	} {
		t.Run(name, func(t *testing.T) {
			setting := func(section, key string) string {
				t.Helper()
				// The first line of its own with this key below the section.
				_, rest, ok := strings.Cut("\n"+sample.config, "\n"+section+" {\n")
				m := regexp.MustCompile(`(?m)^ +` + key + ` += "?((?:[^"\\\n]|\\.)*)"?`).FindStringSubmatch(rest)
				if !ok || m == nil {
					t.Fatal("no", section, key)
				}
				return m[1]
			}
			// The Agent ignores a namespace in the section vault.
			namespace, auth := setting("auto_auth", "namespace"), setting("auto_auth", "mount_path")
			if first, _, _ := strings.Cut(sample.config, "}"); strings.Contains(first, "namespace") {
				t.Error("namespace where the Agent does not read it")
			}
			if !strings.HasPrefix(setting("vault", "address"), "https://") || setting("auto_auth", "remove_secret_id_file_after_reading") != "false" ||
				setting("auto_auth", "role_id_file_path") != sample.ids+"role_id" || setting("auto_auth", "secret_id_file_path") != sample.ids+"secret_id" || setting("template", "destination") != sample.output+"password" {
				t.Error("wrong files")
			}
			secret := regexp.MustCompile(`with secret \\"([^"\\]+)\\"`).FindStringSubmatch(setting("template", "contents"))
			if secret == nil {
				t.Fatal("no secret in the template")
			}
			for _, call := range []struct{ method, uri, body, route, op, path string }{
				{"PUT", "/v1/" + auth + "/login", nativeBody, "login", "", ""},
				{"GET", "/v1/sys/internal/ui/mounts/" + secret[1], "", "mount", "lookup", ""},
				{"GET", "/v1/" + secret[1], "", "read", "", "shop/db"},
			} {
				peer, s := nativeRequest()
				r := httptest.NewRequest(call.method, call.uri, strings.NewReader(call.body))
				r.TLS = peer.TLS
				r.Header.Set("X-Vault-Request", "true")
				if !nativeNamespace.MatchString(namespace) {
					t.Fatal("namespace", namespace)
				}
				r.Header.Set("X-Vault-Namespace", nativeTestNS+"/")
				if call.route != "login" {
					r.Header.Set("X-Vault-Token", "opaque-test-token")
				}
				if got := edgeRoute(t, r); got != call.route {
					t.Error(call.uri, "at the edge", got)
				}
				w := httptest.NewRecorder()
				(vaultNativeHandler{s, s}).ServeHTTP(w, r)
				want := http.StatusOK
				if call.route == "read" {
					want = http.StatusNotFound // the stub has no secret
				}
				if w.Code != want || s.calls != 1 || s.op != call.op || s.path != call.path {
					t.Error(call.uri, w.Code, w.Body, s.calls, s.op, s.path)
				}
			}
		})
	}
}

// A customer learns the sign-in of the command line from the guide and from
// Connect, with the role that the portal accepts for writing.
func TestVaultGuideSignIn(t *testing.T) {
	_, blocks := guideBlocks(t)
	panel, err := os.ReadFile("../../web/client/src/pages/vault/ConnectPanel.tsx")
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"guide": strings.Join(blocks["sh"], ""), "Connect": string(panel)} {
		if !strings.Contains(text, "bao login -method=oidc") || !strings.Contains(text, "role="+vault.SignInWriter) {
			t.Error("no sign-in of the command line in", name)
		}
	}
}
