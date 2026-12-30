//go:build integration

package integration

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
)

// This is the Service-read portion of TestJobsSetTheExpiryOfBackups, without
// its PostgreSQL and object-store fixtures.
func TestDBaaSCleanupFakeLegacyMarker(t *testing.T) {
	const project, database = "665f0123456789abcdef0001", "pc-d-0000000c"
	ns := dbaas.NamespaceFor(project)
	reader, broker := database+"-ro-lb", database+"-pool-external-7"
	for _, tc := range []struct {
		name, service, denied, wantError string
	}{
		{name: "empty"},
		{name: "reader terminating", service: reader},
		{name: "broker terminating", service: broker},
		{name: "reader unreadable", denied: reader, wantError: "the Service " + reader + " cannot be read"},
		{name: "broker inventory unreadable", denied: broker, wantError: "the Service inventory cannot be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, marker := t.Context(), dbaas.MarkerSecretName(database)
			k := newSweepKube(project)
			k.lbDown = tc.denied
			if tc.service != "" {
				labels := map[string]any{"app.kubernetes.io/instance": database}
				if tc.service == broker {
					labels = map[string]any{"strimzi.io/cluster": database}
				}
				k.services[ns+"/"+tc.service] = map[string]any{
					"kind": "Service", "apiVersion": "v1",
					"metadata": map[string]any{"name": tc.service, "namespace": ns, "labels": labels, "deletionTimestamp": "2000-01-02T00:00:00Z"},
					"spec":     map[string]any{"type": "LoadBalancer"},
				}
			}
			if err := k.ApplySecret(ctx, ns, marker, nil, map[string]string{dbaas.LabelProject: project},
				map[string]string{dbaas.AnnotationDeleteRequested: "2000-01-01T00:00:00Z", dbaas.AnnotationBackupRetention: "3"}); err != nil {
				t.Fatal(err)
			}
			var expiryCalls int
			var folders []string
			svc := dbaas.NewWithAPI(k, dbaas.Config{ArgoNamespace: "argocd",
				ExpireBackups: func(_ context.Context, gotProject string, gotFolders []string, _ time.Time) error {
					expiryCalls++
					if gotProject != project {
						t.Errorf("expiry for project %s, want %s", gotProject, project)
					}
					folders = slices.Clone(gotFolders)
					return nil
				},
			}, "db")
			if tc.service != "" || tc.wantError != "" {
				pending, err := svc.FinalizeAllOrphans(ctx)
				if tc.wantError != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantError) {
						t.Fatalf("sweep: got %d pending, %v; want %q", pending, err, tc.wantError)
					}
				} else if err != nil || pending != 1 {
					t.Fatalf("sweep with %s: got %d pending, %v", tc.service, pending, err)
				}
				if got, err := k.GetCore(ctx, "secrets", ns, marker); err != nil || got == nil || expiryCalls != 0 {
					t.Fatalf("unresolved sweep: marker present=%t, expiry calls=%d, err=%v", got != nil, expiryCalls, err)
				}
				k.services = map[string]map[string]any{}
				k.lbDown = ""
			}
			if pending, err := svc.FinalizeAllOrphans(ctx); err != nil || pending != 0 {
				t.Fatalf("sweep after complete empty inventory: %d pending, %v", pending, err)
			}
			if got, err := k.GetCore(ctx, "secrets", ns, marker); err != nil || got != nil {
				t.Fatalf("marker should have been reaped: %v, %v", got, err)
			}
			if want := []string{database + "/", "proxcloud/" + database}; expiryCalls != 1 || !slices.Equal(folders, want) {
				t.Fatalf("expiry calls=%d, folders=%q, want one call with %q", expiryCalls, folders, want)
			}
		})
	}
}
