package platformlife

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

const (
	kamajiProviderVersion = "v1alpha2"
	kamajiVersionCheck    = "proxcloud.io/kamaji-version-check"
)

// The Kamaji provider v0.22.0 watches TenantControlPlanes only if discovery works at startup.
// Without that watch it can miss the end of an upgrade and Cluster API holds the workers forever.
// It always watches its own KamajiControlPlanes, including the separate sandbox cluster's.
func checkKamajiVersions(ctx context.Context, wl *kamajik8s.Client, log *slog.Logger) {
	planes, err := wl.ListCRsAllNamespaces(ctx, kcpGroup, kamajiProviderVersion, "kamajicontrolplanes", "")
	if err != nil {
		if !kamajik8s.NotFound(err) {
			log.Warn("platform: cannot list Kamaji control planes", "err", err)
		}
		return
	}
	for _, kcp := range planes {
		if ctx.Err() != nil {
			return
		}
		if err := checkKamajiVersion(ctx, wl, kcp, log); err != nil {
			log.Warn("platform: cannot check the Kamaji version", "controlPlane", nsName(kcp), "err", err)
		}
	}
}

func checkKamajiVersion(ctx context.Context, wl *kamajik8s.Client, kcp map[string]any, log *slog.Logger) error {
	held := func(o map[string]any) bool {
		return o == nil || deleting(o) || annotated(o, capiGroup+"/paused") || annotated(o, kamajiPaused) || dig(o, "spec", "paused") == true
	}
	want := strings.TrimPrefix(str(kcp, "spec", "version"), "v")
	have := strings.TrimPrefix(str(kcp, "status", "version"), "v")
	if want == "" || have == "" || want == have || held(kcp) || dig(kcp, "spec", "deployment", "externalClusterReference") != nil {
		return nil
	}
	_, stamp, _ := strings.Cut(str(kcp, "metadata", "annotations", kamajiVersionCheck), " ")
	if at, err := time.Parse(time.RFC3339, stamp); err == nil && time.Since(at) < 2*time.Minute {
		return nil
	}

	// The provider needs the owning Cluster, and also honours a pause on it.
	ns, name := str(kcp, "metadata", "namespace"), str(kcp, "metadata", "name")
	rv := str(kcp, "metadata", "resourceVersion")
	owners, _ := dig(kcp, "metadata", "ownerReferences").([]any)
	if len(owners) == 0 || dig(owners[0], "kind") != "Cluster" {
		return nil
	}
	owner, _ := dig(owners[0], "name").(string)
	if ns == "" || name == "" || rv == "" || owner == "" {
		return nil
	}
	cluster, err := wl.GetCR(ctx, capiGroup, capiVersion, "clusters", ns, owner)
	if err != nil || held(cluster) {
		return err
	}
	tcp, err := wl.GetTenantControlPlane(ctx, ns, name)
	if err != nil || held(tcp) || str(tcp, "status", "kubernetesResources", "version", "status") != "Ready" ||
		strings.TrimPrefix(str(tcp, "status", "kubernetesResources", "version", "version"), "v") != want {
		return err
	}

	// The chart never sets this key. It stays out of Argo CD's last-applied config and its server-side field set.
	// A pause, deletion, status update or another check since the list makes the API reject the patch.
	_, err = wl.MergePatchCR(ctx, kcpGroup, kamajiProviderVersion, "kamajicontrolplanes", ns, name, map[string]any{
		"metadata": map[string]any{
			"resourceVersion": rv,
			"annotations":     map[string]any{kamajiVersionCheck: want + " " + time.Now().UTC().Format(time.RFC3339Nano)},
		},
	})
	if err == nil {
		log.Info("platform: asked the Kamaji provider to check the control plane version", "controlPlane", nsName(kcp), "from", have, "to", want)
	}
	return err
}
