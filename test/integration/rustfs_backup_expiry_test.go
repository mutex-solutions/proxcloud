//go:build integration

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"golang.org/x/sync/errgroup"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaascred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// fastDays makes a store day two seconds long and lets RustFS look through its files every second instead of every minute.
var fastDays = map[string]string{"RUSTFS_ILM_DEBUG_DAY_SECS": "2", "RUSTFS_SCANNER_CYCLE": "1"}

const backupBase = "cnpg-backups"

// backupBucket is a project's backup bucket on a real store as v0.17.1 left it: versioned, without a rule.
type backupBucket struct {
	*testing.T
	ctx           context.Context
	cfg           client.ObjectStoreConfig
	project, name string
	root, tool    *s3.Client // with the store's key, and with the project's as a backup tool has it
}

func newBackupBucket(ctx context.Context, t *testing.T, cfg client.ObjectStoreConfig, project string) *backupBucket {
	t.Helper()
	name, user, secret := client.BackupProjectBucket(backupBase, project), client.BackupProjectUser(project), "secret-0123456789abcdef"
	if err := client.EnsureInternalBucket(ctx, cfg, name, user, secret, client.ProjectBackupPolicy(backupBase, project)); err != nil {
		t.Fatal(err)
	}
	return &backupBucket{T: t, ctx: ctx, cfg: cfg, project: project, name: name, root: s3Of(cfg, cfg.AdminAccessKey, cfg.AdminSecretKey), tool: s3Of(cfg, user, secret)}
}

func (b *backupBucket) put(keys ...string) {
	b.Helper()
	for _, key := range keys {
		if _, err := b.tool.PutObject(b.ctx, &s3.PutObjectInput{Bucket: &b.name, Key: &key, Body: strings.NewReader("data of " + key)}); err != nil {
			b.Fatalf("put %s: %v", key, err)
		}
	}
}

// remove deletes files as a backup tool does: without naming a version.
func (b *backupBucket) remove(keys ...string) {
	b.Helper()
	for _, key := range keys {
		if _, err := b.tool.DeleteObject(b.ctx, &s3.DeleteObjectInput{Bucket: &b.name, Key: &key}); err != nil {
			b.Fatal(err)
		}
	}
}

// held is what the store holds: every version, and every delete marker.
func (b *backupBucket) held() (versions, markers []string) {
	b.Helper()
	pages := s3.NewListObjectVersionsPaginator(b.root, &s3.ListObjectVersionsInput{Bucket: &b.name})
	for pages.HasMorePages() {
		page, err := pages.NextPage(b.ctx)
		if err != nil {
			b.Fatal(err)
		}
		for _, v := range page.Versions {
			versions = append(versions, *v.Key)
		}
		for _, m := range page.DeleteMarkers {
			markers = append(markers, *m.Key)
		}
	}
	return versions, markers
}

// waitFor waits until the store holds these versions and markers and nothing else.
func (b *backupBucket) waitFor(versions, markers []string) {
	b.Helper()
	slices.Sort(versions)
	slices.Sort(markers)
	for began := time.Now(); ; time.Sleep(time.Second) {
		v, m := b.held()
		m = slices.Compact(m) // a scanner that runs every second can delete a file twice
		if slices.Equal(v, versions) && slices.Equal(m, markers) {
			b.Logf("%d versions and %d markers left after %s", len(v), len(m), time.Since(began).Round(time.Second))
			return
		}
		if time.Since(began) > 90*time.Second {
			b.Fatalf("versions %v and markers %v are in the store, want %v and %v", v, m, versions, markers)
		}
	}
}

func (b *backupBucket) expire(at time.Time, folders ...string) error {
	return client.ExpireBackups(b.ctx, b.cfg, backupBase, b.project, folders, at)
}

func (b *backupBucket) mustExpire(at time.Time, folders ...string) {
	b.Helper()
	if err := b.expire(at, folders...); err != nil {
		b.Fatal(err)
	}
}

// rules are the lifecycle rules by their id, each as the store writes it. The S3 client would hide what it does not know.
func (b *backupBucket) rules() map[string]string {
	b.Helper()
	var doc struct {
		Rules []struct {
			ID   string
			Text string `xml:",innerxml"`
		} `xml:"Rule"`
	}
	if err := xml.Unmarshal([]byte(b.lifecycle(http.MethodGet, "")), &doc); err != nil {
		b.Fatal(err)
	}
	byID := map[string]string{}
	for _, r := range doc.Rules {
		byID[r.ID] = r.Text
	}
	return byID
}

func (b *backupBucket) setByHand(rules string) {
	b.Helper()
	b.lifecycle(http.MethodPut, "<LifecycleConfiguration>"+rules+"</LifecycleConfiguration>")
}

func (b *backupBucket) lifecycle(method, body string) string {
	b.Helper()
	req, err := http.NewRequestWithContext(b.ctx, method, b.cfg.S3Endpoint+"/"+b.name+"?lifecycle=", strings.NewReader(body))
	if err != nil {
		b.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	req.Header.Set("X-Amz-Content-Sha256", hash)
	if err := v4.NewSigner().SignHTTP(b.ctx, awsv2.Credentials{AccessKeyID: b.cfg.AdminAccessKey, SecretAccessKey: b.cfg.AdminSecretKey}, req, hash, "s3", "us-east-1", time.Now()); err != nil {
		b.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.Fatal(err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		b.Fatalf("%s of the rules: %d %s %v", method, resp.StatusCode, answer, err)
	}
	return string(answer)
}

// The real RustFS of the platform BOM. What the backup tools delete stays in the store for good, until the portal has set
// its rules. Then it goes, and nothing else does.
func TestRustFSBackupFilesLeaveTheStore(t *testing.T) {
	ctx, cfg := startRustFS(t, fastDays)
	b := newBackupBucket(ctx, t, cfg, "665f0123456789abcdef0001")

	// A MariaDB database with 7 of 9 backups expired, one by one, and a PostgreSQL one whose first base backup and log went
	// in one request, as barman does it. Both without naming a version. One file was written twice.
	const mariadb, postgres, deleted = "pc-d-0000000a", "pc-d-0000000b", "pc-d-0000000c"
	var kept []string
	for day := 1; day <= 9; day++ {
		key := fmt.Sprintf("proxcloud/%s/physicalbackup-2026120%d020000.xb.gz", mariadb, day)
		b.put(key)
		if day > 7 {
			kept = append(kept, key)
		} else {
			b.remove(key)
		}
	}
	var prune []s3types.ObjectIdentifier
	for i, name := range []string{"base/1/data.tar.snappy", "base/1/backup.info", "wals/0001/01.snappy", "base/2/data.tar.snappy", "base/2/backup.info", "wals/0001/02.snappy"} {
		key := postgres + "/" + postgres + "/" + name
		b.put(key)
		if i < 3 {
			prune = append(prune, s3types.ObjectIdentifier{Key: &key})
		} else {
			kept = append(kept, key)
		}
	}
	b.put(kept[len(kept)-1])
	if out, err := b.tool.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: &b.name, Delete: &s3types.Delete{Objects: prune}}); err != nil || len(out.Errors) > 0 {
		t.Fatal(out, err)
	}

	// Control: without a rule nothing leaves the store, however long it waits.
	time.Sleep(10 * time.Second)
	if versions, markers := b.held(); len(versions) != 16 || len(markers) != 10 {
		t.Fatalf("without a rule: %d versions and %d markers, want all 16 and 10", len(versions), len(markers))
	}

	// The job finds the bucket by its name and sets the rules.
	if projects, err := client.BackupProjects(ctx, cfg, backupBase); err != nil || !slices.Equal(projects, []string{b.project}) {
		t.Fatal(projects, err)
	}
	b.mustExpire(time.Time{})
	b.waitFor(kept, nil)
	for _, key := range kept {
		got, err := b.tool.GetObject(ctx, &s3.GetObjectInput{Bucket: &b.name, Key: &key})
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if body, err := io.ReadAll(got.Body); err != nil || string(body) != "data of "+key {
			t.Errorf("%s holds %q, %v", key, body, err)
		}
		_ = got.Body.Close()
	}

	// What a tool deletes from now on goes too, without another word of the portal.
	late := "proxcloud/" + mariadb + "/physicalbackup-20261210020000.xb.gz"
	b.put(late)
	b.remove(late)
	b.waitFor(kept, nil)

	// A deleted database: every file goes on its day, in all of its folders, and no other database's. Its rules go after
	// the files, not before.
	for _, folder := range []string{deleted + "/" + deleted + "/base/1/", "proxcloud/" + deleted + "/", "proxcloud/" + deleted + "-binlog/"} {
		b.put(folder + "file")
	}
	b.mustExpire(time.Now().AddDate(0, 0, 1), postgres+"/")
	b.mustExpire(time.Now().AddDate(0, 0, -30), deleted+"/", "proxcloud/"+deleted)
	b.waitFor(kept, nil)
	b.mustExpire(time.Time{})
	if got := slices.Sorted(maps.Keys(b.rules())); !slices.Equal(got, []string{"proxcloud-delete-markers", "proxcloud-deleted:" + postgres + "/", "proxcloud-old-versions"}) {
		t.Errorf("rules after the files of the deleted database are gone: %q", got)
	}

	// The project's own key can neither change nor remove the rules.
	if _, err := b.tool.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{Bucket: &b.name,
		LifecycleConfiguration: &s3types.BucketLifecycleConfiguration{Rules: []s3types.LifecycleRule{{ID: awsv2.String("mine"), Status: s3types.ExpirationStatusEnabled,
			Filter: &s3types.LifecycleRuleFilter{Prefix: awsv2.String("")}, Expiration: &s3types.LifecycleExpiration{Days: awsv2.Int32(1)}}}}}); !isForbidden(err) {
		t.Errorf("the project's key sets a rule: %v", err)
	}
	if _, err := b.tool.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: &b.name}); !isForbidden(err) {
		t.Errorf("the project's key removes the rules: %v", err)
	}
}

// A project bucket, not a backup bucket: saving the portal's list must keep even
// the actions that are absent from the S3 SDK's lifecycle model.
func TestRustFSBucketLifecycleKeepsExtensions(t *testing.T) {
	ctx, cfg := startRustFS(t, nil)
	cfg.RGWUID = "pc-p1"
	cc, err := client.NewRustFS(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProjectAccessKey, cfg.ProjectSecretKey, err = cc.EnsureProjectUser(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if cc, err = client.NewRustFS(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	b := &backupBucket{T: t, ctx: ctx, cfg: cfg, name: "logs"}
	if _, err := cc.CreateBucket(ctx, client.CreateBucketOpts{Name: b.name}); err != nil {
		t.Fatal(err)
	}
	b.setByHand(`<Rule><ID>markers</ID><Status>Enabled</Status><Filter><Prefix>x/</Prefix></Filter><DelMarkerExpiration><Days>5</Days></DelMarkerExpiration></Rule>` +
		`<Rule><ID>versions</ID><Status>Enabled</Status><Filter><Prefix>y/</Prefix></Filter><Expiration><Days>9</Days><ExpiredObjectAllVersions>true</ExpiredObjectAllVersions></Expiration></Rule>`)
	before := b.rules()
	if !strings.Contains(before["markers"], "DelMarkerExpiration") || !strings.Contains(before["versions"], "ExpiredObjectAllVersions") {
		t.Fatal("missing RustFS actions before the save")
	}
	settings, err := cc.GetBucketSettings(ctx, b.name)
	if err != nil {
		t.Fatal(err)
	}
	added := client.LifecycleRule{ID: "cache", Prefix: "cache/", Enabled: true, ExpirationDays: 3}
	if err := cc.SetBucketLifecycle(ctx, b.name, append(settings.Lifecycle, added)); err != nil {
		t.Fatal(err)
	}
	after := b.rules()
	if !strings.Contains(after[added.ID], "<Days>3</Days>") {
		t.Fatalf("missing new rule: %v", after)
	}
	delete(after, added.ID)
	if !maps.Equal(after, before) {
		t.Fatalf("existing rules changed: %v, want %v", after, before)
	}
}

// Rules that an operator set by hand on the same store, before the portal had set its own or after it, as on every site
// that was updated a while ago: each stays as RustFS wrote it, also what the S3 client does not know of it, keeps what it
// promises, and leaves no gap beside it.
func TestRustFSKeepsRulesSetByHand(t *testing.T) {
	ctx, cfg := startRustFS(t, fastDays)
	const versions3650 = "<NoncurrentVersionExpiration><NoncurrentDays>3650</NoncurrentDays></NoncurrentVersionExpiration>"
	rule := func(id, prefix, action string) string {
		return "<Rule><ID>" + id + "</ID><Status>Enabled</Status><Filter><Prefix>" + prefix + "</Prefix></Filter>" + action + "</Rule>"
	}
	const backup, folder, scratch = "pc-d-0000000a/base/1/data.tar", "proxcloud/pc-d-0000000b", "scratch/notes"
	const files = "/physicalbackup-20261201020000.xb.gz"
	for i, tc := range []struct {
		name, rules       string
		versions, markers []string // what is left of the deleted files
	}{
		{"what only RustFS knows", rule("a", "scratch/", "<Expiration><Days>3650</Days><ExpiredObjectAllVersions>true</ExpiredObjectAllVersions></Expiration>") +
			rule("b", "scratch/b/", "<Expiration><Days>3650</Days></Expiration><DelMarkerExpiration><Days>3650</Days></DelMarkerExpiration>") +
			rule("c", "scratch/c/", versions3650+"<DelMarkerExpiration><Days>3650</Days></DelMarkerExpiration>"),
			[]string{scratch}, []string{scratch}}, // no backup: the portal leaves a place alone that is none of its own once there are rules by hand
		{"a folder of his own", rule("a", "scratch/", versions3650), []string{scratch}, []string{scratch}},
		{"all old versions, without their markers", rule("a", "", "<NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays></NoncurrentVersionExpiration>"), nil, nil},
		{"all deleted files", rule("a", "", "<DelMarkerExpiration><Days>1</Days></DelMarkerExpiration>"), nil, nil},
		{"longer for one database", rule("a", "pc-d-0000000a/", versions3650), []string{backup, scratch}, []string{backup, scratch}},
		{"longer for everything", rule("a", "", versions3650), []string{backup, scratch, folder + files}, []string{backup, scratch, folder + files}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buckets := []*backupBucket{newBackupBucket(ctx, t, cfg, fmt.Sprintf("665f0123456789abcdef000%d", i)), newBackupBucket(ctx, t, cfg, fmt.Sprintf("665f0123456789abcdef001%d", i))}
			first, later := buckets[0], buckets[1]
			first.setByHand(tc.rules)
			before := first.rules()
			if i == 0 {
				for id, element := range map[string]string{"a": "ExpiredObjectAllVersions", "b": "DelMarkerExpiration", "c": "DelMarkerExpiration"} {
					if !strings.Contains(before[id], element) {
						t.Fatalf("this store does not know %s: %s", element, before[id])
					}
				}
			}
			later.mustExpire(time.Time{})
			rules := tc.rules
			for _, text := range later.rules() { // he adds his and leaves those that are there
				rules += "<Rule>" + text + "</Rule>"
			}
			later.setByHand(rules)

			// One file of each kind is deleted by its tool, and one database as a whole.
			for _, b := range buckets {
				b.mustExpire(time.Time{})
				b.put(backup, scratch, folder+files)
				b.remove(backup, scratch)
				b.mustExpire(time.Now().AddDate(0, 0, -2), folder)
			}
			for _, b := range buckets {
				b.waitFor(tc.versions, tc.markers)
			}
			if len(tc.versions) > 0 {
				time.Sleep(6 * time.Second) // three more days of the store
			}
			for _, b := range buckets {
				b.waitFor(tc.versions, tc.markers)
				b.mustExpire(time.Time{})
				after := b.rules()
				for id, text := range before {
					if after[id] != text {
						t.Errorf("rule %s was changed:\n%s\n%s", id, text, after[id])
					}
				}
			}
			if a, b := first.rules(), later.rules(); !maps.Equal(a, b) {
				t.Errorf("it matters who was first:\n%v\n%v", a, b)
			}
		})
	}
}

// A bucket takes 1000 rules. The database after that is an error, which its sweep repeats, and loses nothing; it has its
// turn once the files of an earlier one are gone.
func TestRustFSBucketFullOfRules(t *testing.T) {
	ctx, cfg := startRustFS(t, nil)
	b := newBackupBucket(ctx, t, cfg, "665f0123456789abcdef0001")
	folders := []string{"pc-d-0000ffff/"}
	b.mustExpire(time.Now().AddDate(0, 0, -30), folders...) // over, and without a file
	folders = nil
	for i := range 997 {
		folders = append(folders, fmt.Sprintf("pc-d-%08x/", i))
	}
	b.mustExpire(time.Now().AddDate(0, 0, 7), folders...)
	if n := len(b.rules()); n != 999 { // the one that was over is gone
		t.Fatalf("%d rules, want 999", n)
	}
	b.mustExpire(time.Now().AddDate(0, 0, -30), "pc-d-0000fffe/")
	// The rule may not go before its file. The store deletes such a file at any moment, so the rule is switched off here.
	var off strings.Builder
	for id, text := range b.rules() {
		if id == "proxcloud-deleted:pc-d-0000fffe/" {
			text = strings.Replace(text, "<Status>Enabled</Status>", "<Status>Disabled</Status>", 1)
		}
		off.WriteString("<Rule>" + text + "</Rule>")
	}
	b.setByHand(off.String())
	b.put("pc-d-0000fffe/file")
	if err := b.expire(time.Now().AddDate(0, 0, 7), "pc-d-0000fffd/"); err == nil || len(b.rules()) != 1000 {
		t.Fatalf("one more than 1000: %v, %d rules", err, len(b.rules()))
	}
	b.remove("pc-d-0000fffe/file")
	b.mustExpire(time.Now().AddDate(0, 0, 7), "pc-d-0000fffd/")
	if got := b.rules(); len(got) != 1000 || got["proxcloud-deleted:pc-d-0000fffd/"] == "" || got["proxcloud-deleted:pc-d-0000fffe/"] != "" {
		t.Errorf("%d rules, and the one that waited is not there", len(got))
	}
}

// sweepKube is a dbKube whose Secrets the sweep finds in every namespace.
type sweepKube struct {
	*dbKube
	project  string
	services map[string]map[string]any // complete Service inventory by namespace/name
}

// newSweepKube starts with a known empty Service inventory: the backup sweep
// fixtures have no Services unless the test explicitly seeds them.
func newSweepKube(project string) *sweepKube {
	return &sweepKube{dbKube: &dbKube{}, project: project, services: map[string]map[string]any{}}
}

func (k *sweepKube) ListSecretsAllNamespaces(ctx context.Context, _ string) ([]map[string]any, error) {
	return k.ListSecrets(ctx, dbaas.NamespaceFor(k.project), "")
}

func (k *sweepKube) GetService(_ context.Context, ns, name string) (map[string]any, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.down || k.lbDown != "" && strings.Contains(name, k.lbDown) {
		return nil, fmt.Errorf("the Service %s cannot be read", name)
	}
	if k.services == nil {
		return nil, fmt.Errorf("the fixture has no explicit Service inventory")
	}
	return k.services[ns+"/"+name], nil
}

func (k *sweepKube) GetServiceForCleanup(ctx context.Context, ns, name string) (map[string]any, error) {
	return k.GetService(ctx, ns, name)
}

func (k *sweepKube) ListServices(_ context.Context, ns string) ([]map[string]any, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.down || k.lbDown != "" {
		return nil, fmt.Errorf("the Service inventory cannot be read")
	}
	if k.services == nil {
		return nil, fmt.Errorf("the fixture has no explicit Service inventory")
	}
	var out []map[string]any
	for key, svc := range k.services {
		if strings.HasPrefix(key, ns+"/") {
			out = append(out, svc)
		}
	}
	return out, nil
}

// The maintenance jobs bring the rules to the buckets a site has, with the provider row as a platform run writes it: the
// one for old versions to every bucket, a deleted project's too, and the last day of a database that was deleted. Writers
// at the same time, as two API replicas are, lose none of each other's rules.
func TestJobsSetTheExpiryOfBackups(t *testing.T) {
	db := freshPG(t)
	ctx, store := startRustFS(t, nil)
	const live, gone, database = "665f0123456789abcdef0001", "665f0123456789abcdef0002", "pc-d-0000000c"
	buckets := map[string]*backupBucket{live: newBackupBucket(ctx, t, store, live), gone: newBackupBucket(ctx, t, store, gone)}
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "db", "name": "db", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "dbaas", "region": "r1", "platformInstallationId": "i-1", "argocd": pgdoc.M{"namespace": "argocd", "chartRepo": "registry.example/charts", "chartVersion": "0.7.0"},
			"database": pgdoc.M{"backup": pgdoc.M{"platformManaged": true, "endpoint": "http://store.invalid:9000", "bucket": "cnpg-backups", "storeNamespace": "store", "adminApiUrl": store.AdminURL}}},
		"secret": pgdoc.M{"backupAdminAccessKey": store.AdminAccessKey, "backupAdminSecretKey": store.AdminSecretKey, "kubeconfig": "apiVersion: v1\nkind: Config\ncurrent-context: x\n" +
			"clusters:\n- name: x\n  cluster: {server: \"https://192.0.2.1:6443\"}\ncontexts:\n- name: x\n  context: {cluster: x, user: x}\nusers:\n- name: x\n  user: {token: fixture}\n"}})
	kube := newSweepKube(live)
	if err := kube.ApplySecret(ctx, dbaas.NamespaceFor(live), dbaas.MarkerSecretName(database), nil, map[string]string{dbaas.LabelProject: live},
		map[string]string{dbaas.AnnotationDeleteRequested: time.Now().UTC().Format(time.RFC3339), dbaas.AnnotationBackupRetention: "3"}); err != nil {
		t.Fatal(err)
	}

	service := func(es *externalservice.ExternalService) (*dbaas.Service, error) {
		full, err := es.DbaasService(dbaascred.New(db, textcrypt.New("test-key")))
		if err != nil {
			return nil, err
		}
		return dbaas.NewWithAPI(kube, full.Config(), es.ID), nil
	}
	services := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
	job := syncjob.New(project.NewRepo(db), services, cloud.NewRepo(db), nil).WithDbaasFactory(service)
	lastDay := time.Now().UTC().AddDate(0, 0, 3).AddDate(0, 0, 1).Format("2006-01-02T00:00:00")
	for range 2 {
		job.SweepDatabases(ctx)
		job.ExpireBackups(ctx)
		if got := buckets[gone].rules(); len(got) != 2 || got["proxcloud-old-versions"] == "" || got["proxcloud-delete-markers"] == "" {
			t.Errorf("a deleted project's bucket: %v", got)
		}
		got := buckets[live].rules()
		for _, folder := range []string{database + "/", "proxcloud/" + database} {
			if r := got["proxcloud-deleted:"+folder]; !strings.Contains(r, "<Prefix>"+folder+"</Prefix>") || !strings.Contains(r, "<Date>"+lastDay) {
				t.Errorf("the folder %s of the deleted database: %q, want it to go on %s", folder, r, lastDay)
			}
		}
		if len(got) != 4 || got["proxcloud-old-versions"] == "" {
			t.Errorf("the bucket of a project: %v", got)
		}
		if len(kube.secrets) != 0 {
			t.Errorf("the marker stayed: %v", kube.secrets)
		}
	}

	es, err := services.Get(ctx, "db")
	if err != nil {
		t.Fatal(err)
	}
	var writers errgroup.Group
	for i := range 8 {
		writers.Go(func() error {
			ds, err := service(es)
			if err != nil {
				return err
			}
			return ds.Config().ExpireBackups(ctx, live, []string{fmt.Sprintf("pc-d-0000001%d/", i)}, time.Now())
		})
	}
	if err := writers.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := buckets[live].rules(); len(got) != 4+8 {
		t.Errorf("%d rules after 8 writers at the same time, want 12", len(got))
	}
}
