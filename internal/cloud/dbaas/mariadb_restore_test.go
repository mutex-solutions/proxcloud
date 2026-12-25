package dbaas

import (
	"strings"
	"testing"
)

// A restore lands on a backup of the source, with one instance and with three.
func TestChartMariaDBRestore(t *testing.T) {
	const source = "pc-d-0abc1234"
	const instant = "2026-11-01T09:30:00Z"
	cfg := testConfig()
	cfg.Backup = BackupConfig{Endpoint: "https://s3.example.com:9000", Bucket: "db-backups", Prefix: "region/backup"}

	for _, tc := range []struct {
		name           string
		targetReplicas int
		targetTime     string
	}{
		{"at a time into three instances", 3, instant},
		{"the newest backup into one instance", 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := chartSpec(EngineMariaDB, tc.targetReplicas)
			spec.RestoreFrom = &RestoreSource{SourceID: source, TargetTime: tc.targetTime}
			checkReferences := func(raw any) {
				t.Helper()
				s3, _ := raw.(map[string]any)
				for field, key := range map[string]string{"accessKeyIdSecretKeyRef": "AWS_ACCESS_KEY_ID", "secretAccessKeySecretKeyRef": "AWS_SECRET_ACCESS_KEY"} {
					if digStr(s3, field, "name") != BackupSecretName(spec.ID) || digStr(s3, field, "key") != key {
						t.Errorf("%s must refer to the target's own backup Secret and key", field)
					}
				}
			}
			byKind := map[string]map[string]any{}
			for _, doc := range renderChart(t, BuildValues(cfg, spec)) {
				kind := digStr(doc, "kind")
				switch kind {
				case "MariaDB", "PhysicalBackup", "PointInTimeRecovery":
					if dig(doc, "spec", "schedule", "suspend") == true { // the template for a replica's copy
						continue
					}
					if byKind[kind] != nil {
						t.Fatalf("multiple %s objects for one restored database", kind)
					}
					byKind[kind] = doc
				}
			}

			db := byKind["MariaDB"]
			if digStr(db, "metadata", "name") != spec.ID || dig(db, "spec", "replicas") != tc.targetReplicas {
				t.Fatal("missing MariaDB for the requested target and replica count")
			}
			boot, ok := dig(db, "spec", "bootstrapFrom").(map[string]any)
			if !ok {
				t.Fatal("missing bootstrapFrom")
			}
			if got, present := boot["targetRecoveryTime"]; present != (tc.targetTime != "") || (present && got != tc.targetTime) {
				t.Errorf("targetRecoveryTime = %v, requested %q", got, tc.targetTime)
			}
			if boot["pointInTimeRecoveryRef"] != nil || boot["backupContentType"] != "Physical" ||
				digStr(boot, "s3", "prefix") != cfg.Backup.Prefix+"/"+source || digStr(boot, "s3", "bucket") != cfg.Backup.Bucket {
				t.Errorf("expected physical restore from the source folder, got %v", boot)
			}
			// The operator's webhook refuses stagingStorage on a database that was restored without it.
			if boot["stagingStorage"] != nil || dig(boot, "restoreJob", "resources", "limits", "ephemeral-storage") != "20Gi" {
				t.Errorf("the staging copy of the restore is limited by its job and by nothing else, got %v", boot)
			}
			// The job is the first pod on the volume, which stays on its machine: it asks for what the database asks for there.
			has, _ := dig(db, "spec", "resources").(map[string]any)
			asks, _ := dig(boot, "restoreJob", "resources").(map[string]any)
			for _, field := range [][]string{{"requests", "cpu"}, {"requests", "memory"}, {"limits", "cpu"}, {"limits", "memory"}} {
				if want := digStr(has, field...); want == "" || digStr(asks, field...) != want {
					t.Errorf("the job of the restore asks for %v, the database for %v", asks, has)
				}
			}
			// The operator reads nothing else of restoreJob for such a job: it takes the placement of the MariaDB itself.
			if job := boot["restoreJob"].(map[string]any); len(job) != 1 {
				t.Errorf("restoreJob has fields that the operator does not read: %v", job)
			}

			checkReferences(boot["s3"])
			prefix := cfg.Backup.Prefix + "/" + spec.ID
			backup := byKind["PhysicalBackup"]
			checkReferences(dig(backup, "spec", "storage", "s3"))
			if !strings.HasPrefix(digStr(backup, "metadata", "name"), spec.ID+"-b-") ||
				digStr(backup, "spec", "mariaDbRef", "name") != spec.ID ||
				digStr(backup, "spec", "storage", "s3", "bucket") != cfg.Backup.Bucket ||
				digStr(backup, "spec", "storage", "s3", "prefix") != prefix {
				t.Errorf("expected a new physical backup for %s under %s", spec.ID, prefix)
			}
			archive := byKind["PointInTimeRecovery"]
			if tc.targetReplicas > 1 {
				checkReferences(dig(archive, "spec", "storage", "s3"))
			}
			if tc.targetReplicas == 1 {
				if archive != nil {
					t.Error("single target must not archive binlogs")
				}
			} else if digStr(archive, "metadata", "name") != spec.ID+"-pitr" ||
				digStr(archive, "spec", "physicalBackupRef", "name") != digStr(backup, "metadata", "name") ||
				digStr(archive, "spec", "storage", "s3", "bucket") != cfg.Backup.Bucket ||
				digStr(archive, "spec", "storage", "s3", "prefix") != prefix+"-binlog" {
				t.Errorf("expected the target's own binlog archive under %s-binlog", prefix)
			}
		})
	}
}

// A database that a portal up to v0.16 restored with restore.pitr keeps the recovery source it has. The operator wrote the
// source's store beside it, and its webhook refuses another one: the database would take no later chart and no change.
func TestChartMariaDBKeepsAReplayThatWasAskedFor(t *testing.T) {
	cfg, spec := testConfig(), chartSpec(EngineMariaDB, 1)
	cfg.Backup = BackupConfig{Endpoint: "https://s3.example.com", Bucket: "backups"}
	spec.RestoreFrom = &RestoreSource{SourceID: "pc-d-source01", TargetTime: "2026-11-01T09:30:00Z"}
	values := BuildValues(cfg, spec)
	values["restore"].(map[string]any)["pitr"] = true
	for _, doc := range renderChart(t, values) {
		if doc["kind"] != "MariaDB" {
			continue
		}
		boot := dig(doc, "spec", "bootstrapFrom").(map[string]any)
		delete(boot, "restoreJob") // the one part of it that can change
		if got := asJSON(t, boot); got != `{"pointInTimeRecoveryRef":{"name":"pc-d-source01-pitr"},"targetRecoveryTime":"2026-11-01T09:30:00Z"}` {
			t.Errorf("bootstrapFrom is %s", got)
		}
	}
}
