package dbaas

import (
	"context"

	"github.com/jackc/pgx/v5"
)

const (
	prewarmName    = "pg_prewarm"
	prewarmVersion = "1.2"
	// The approved container probe ran on this index's amd64 image, not an
	// earlier PG18 patch, a different architecture or an extension image.
	prewarmImage       = "ghcr.io/cloudnative-pg/postgresql:18.7-standard-trixie@sha256:098d55e73d851849dc7eb0cc4d7f2c93c33c57696bcccccedbde746641e21b54"
	prewarmInstallHold = "Manual installation requires pg_prewarm 1.2 and a ready PostgreSQL 18.7 standard-trixie cluster on the verified stock image with an amd64 writer."
)

func prewarmProfile(app map[string]any) bool {
	values := appValues(app)
	return digStr(values, "engine") == EnginePostgreSQL && digStr(values, "engineVersion") == "18" &&
		digStr(values, "postgresql", "osBase") == PostgresOSBase
}

// Match the deployment cell. Kubernetes reports an image index in spec.image and a runtime-specific ID
// in status; don't infer that they are the same type of digest.
func prewarmPodsQualified(app map[string]any, pods []map[string]any) bool {
	return postgresPodsReady(app, pods, func(pod map[string]any) bool {
		return digStr(containerNamed(dig(pod, "spec", "containers"), "postgres"), "image") == prewarmImage
	})
}

// postgresPodsReady reports that every instance is ready on one image of the version that the Application asks for, and
// fits. It rejects pending, mixed or ambiguous instances.
func postgresPodsReady(app map[string]any, pods []map[string]any, fits func(pod map[string]any) bool) bool {
	seen := map[string]bool{}
	for _, pod := range pods {
		if digStr(pod, "metadata", "labels", "cnpg.io/cluster") != digStr(app, "metadata", "name") ||
			digStr(pod, "metadata", "labels", "cnpg.io/podRole") != "instance" {
			continue
		}
		name := digStr(pod, "metadata", "name")
		if name == "" || seen[name] || dig(pod, "metadata", "deletionTimestamp") != nil ||
			digStr(readyCondition(pod), "status") != "True" || !fits(pod) {
			return false
		}
		seen[name] = true
	}
	expected := intAt(appValues(app), "instances")
	old, _, all := systemImageState(app, pods)
	return expected > 0 && len(seen) == expected && !old && all
}

const prewarmWriterSQL = `
SELECT pg_catalog.current_setting('server_version_num') = '180007'
   AND pg_catalog.version() LIKE '% on x86_64-pc-linux-gnu,%'
   AND pg_catalog.current_setting('extension_control_path', true) = '$system'
   AND pg_catalog.current_setting('dynamic_library_path') = '$libdir'
   AND NOT pg_catalog.pg_is_in_recovery()`

func prewarmWriterQualified(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) bool {
	var qualified bool
	err := db.QueryRow(ctx, prewarmWriterSQL).Scan(&qualified)
	return err == nil && qualified
}
