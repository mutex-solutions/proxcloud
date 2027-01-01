package kamaji

import (
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestChartKubeconfigRenewal(t *testing.T) {
	hosted := mustRenderCluster(t, "autoscaler: {enabled: true}\nproxmox: {csi: {gateway: {secretName: csi, kubeconfigSecretName: admin}}}\n"+lbGoldenValues(false))
	platform := mustRenderCluster(t, oldPlatform+"autoscaler: {enabled: true}\n")
	pod := func(objects []map[string]any, name string) map[string]any {
		return dig(find(objects, "Deployment", "pc-c-1-"+name), "spec", "template", "spec").(map[string]any)
	}
	if lb := pod(hosted, "lb-controller"); lb["initContainers"] != nil || lb["shareProcessNamespace"] != nil {
		t.Fatal("the load balancer already reloads its own client")
	}
	for name, spec := range map[string]map[string]any{
		"storage": pod(hosted, "csi-controller"), "tenant": pod(hosted, "autoscaler"), "platform": pod(platform, "autoscaler"),
	} {
		t.Run(name, func(t *testing.T) {
			inits, _ := spec["initContainers"].([]any)
			if spec["shareProcessNamespace"] != true || len(inits) != 1 {
				t.Fatal("no kubeconfig watcher alongside the clients")
			}
			watch := inits[0].(map[string]any)
			if watch["restartPolicy"] != "Always" || watch["startupProbe"] == nil || !strings.Contains(watch["image"].(string), "@sha256:") {
				t.Fatal("the watcher must see the first projection before the clients start")
			}
			mount := watch["volumeMounts"].([]any)[0].(map[string]any)
			file := mount["mountPath"].(string) + "/kubeconfig"
			script := watch["args"].([]any)[0].(string)
			if mount["readOnly"] != true || mount["subPath"] != nil || !strings.Contains(script, file) {
				t.Fatal("the watcher needs the live Secret directory")
			}
			for _, raw := range spec["containers"].([]any) {
				c := raw.(map[string]any)
				if !slices.Contains(c["args"].([]any), any("--kubeconfig="+file)) ||
					!slices.ContainsFunc(c["volumeMounts"].([]any), func(m any) bool { return reflect.DeepEqual(m, mount) }) {
					t.Fatalf("%s does not read the watched file", c["name"])
				}
			}
			testKubeconfigWatcher(t, script, file)
		})
	}
}

// Run the rendered loop with a private process list and no signals. Each sleep stands for a kubelet projection.
func testKubeconfigWatcher(t *testing.T, script, file string) {
	t.Helper()
	script = strings.NewReplacer(file, "config", "/proc/", "proc/", "/run/reload/", "state/").Replace(script)
	const fixture = `
mkdir -p state proc/11 proc/12 proc/13
printf 'plugin\000--kubeconfig=config\000-v=4\000' >proc/11/cmdline
printf 'sidecar\000--kubeconfig=config\000' >proc/12/cmdline
printf 'other\000--kubeconfig=config.bak\000script\n--kubeconfig=config\n\000' >proc/13/cmdline
kubectl() {
  [ "$*" = 'config view --kubeconfig=config --minify --raw -o jsonpath={.users[0].user.client-certificate-data}' ] || return 1
  read -r cert rest <config && printf '%s' "$cert"
}
kill() { printf '%s %s\n' "$step" "$*"; }
step=0
sleep() {
  step=$((step+1))
  case $step in
    1) test -s state/cert; printf 'old other-fields\n' >config ;;
    2) rm config ;;
    3) : >config ;;
    4) printf 'new renewed\n' >config ;;
    5) previous= ;;
    6) printf 'new same-cert\n' >config ;;
    7) exit 0 ;;
  esac
}
printf 'old initial\n' >config
`
	cmd := exec.Command("sh", "-ec", fixture+script)
	cmd.Dir = t.TempDir()
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "4 -TERM 11\n4 -TERM 12\n" {
		t.Fatalf("want one restart per matching client only on renewal: %v, %q", err, out)
	}
}
