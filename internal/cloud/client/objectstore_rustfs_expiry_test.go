package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	markersXML = "<Rule><ID>proxcloud-delete-markers</ID><Status>Enabled</Status><Filter><Prefix></Prefix></Filter><Expiration><ExpiredObjectDeleteMarker>true</ExpiredObjectDeleteMarker></Expiration></Rule>"
	oldXML     = "<Rule><ID>proxcloud-old-versions</ID><Status>Enabled</Status><Filter><Prefix></Prefix></Filter><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays></NoncurrentVersionExpiration></Rule>"
)

// oldXMLFor is the portal's rule for old versions of one place.
func oldXMLFor(places ...string) (rules string) {
	for _, place := range places {
		rules += strings.Replace(strings.Replace(oldXML, "versions<", "versions:"+place+"<", 1), "<Prefix>", "<Prefix>"+place, 1)
	}
	return rules
}

func deletedXML(folder, day string) string {
	return "<Rule><ID>proxcloud-deleted:" + folder + "</ID><Status>Enabled</Status><Filter><Prefix>" + folder + "</Prefix></Filter><Expiration><Date>" + day + "</Date></Expiration></Rule>"
}

func handXML(id, status, filter, action string) string {
	return "<Rule>" + action + "<Filter>" + filter + "</Filter><ID>" + id + "</ID><Status>" + status + "</Status></Rule>"
}

var (
	ruleRE = regexp.MustCompile(`<Rule>.*?</Rule>`)
	idRE   = regexp.MustCompile(`<ID>.*</ID>`)
)

// ruleSet is the rules of a document whatever their order, and the order in each of them.
func ruleSet(doc string) (rules []string) {
	for _, rule := range ruleRE.FindAllString(doc, -1) {
		values := valueRE.FindAllString(rule, -1)
		slices.Sort(values)
		rules = append(rules, strings.Join(values, " "))
	}
	slices.Sort(rules)
	return rules
}

// document is what a store answers: an element of its own beside the rules, which has to stay too.
func document(rules string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><ExpiryUpdatedAt>2026-12-01T00:00:00Z</ExpiryUpdatedAt>` + rules + "</LifecycleConfiguration>"
}

// The rules of a backup bucket: the portal adds its own once. What somebody else set, before or after that, keeps its text,
// is not cut short, and where it covers a part only, the rest is covered or named.
func TestBackupRules(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC)
	const (
		all     = "<Prefix></Prefix>"
		version = "<NoncurrentVersionExpiration><NoncurrentDays>30</NoncurrentDays></NoncurrentVersionExpiration>"
		// What RustFS takes and the S3 client does not know.
		beyondS3 = "<Expiration><Days>90</Days><ExpiredObjectAllVersions>true</ExpiredObjectAllVersions></Expiration>"
		marker   = "<DelMarkerExpiration><Days>20</Days></DelMarkerExpiration>"
	)
	// The portal's rule for a place as RustFS gives it back, in an order of its own.
	stored := func(place string) string {
		return handXML(strings.TrimSuffix("proxcloud-old-versions:"+place, ":"), "Enabled", "<Prefix>"+place+"</Prefix>", "<NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays></NoncurrentVersionExpiration>")
	}
	everywhere := oldXMLFor("pc-d-", "std-", "proxcloud/")
	longer := strings.Replace(oldXMLFor("pc-d-"), ">1<", ">30<", 1)
	for name, tc := range map[string]struct{ have, added, open string }{
		"no rule yet":                          {"", markersXML + oldXML, ""},
		"a rule about something else":          {handXML("files", "Enabled", all, beyondS3), markersXML + oldXML, ""},
		"a rule for old versions, turned off":  {handXML("off", "Disabled", all, version), markersXML + oldXML, ""},
		"somebody's rule for all old versions": {handXML("mine", "Enabled", all, version), markersXML, ""},
		"the same in the old form":             {"<Rule><ID>mine</ID><Prefix></Prefix><Status>Enabled</Status>" + version + "</Rule>", markersXML, ""},
		"somebody's rule for deleted files":    {handXML("mine", "Enabled", all, marker), markersXML, ""},
		"one for a folder of his own":          {handXML("mine", "Enabled", "<Prefix>scratch/</Prefix>", version), markersXML + everywhere, ""},
		"one for the barman databases":         {handXML("mine", "Enabled", "<Prefix>pc-d-</Prefix>", version), markersXML + oldXMLFor("std-", "proxcloud/"), ""},
		"one for a single database": {handXML("mine", "Enabled", "<Prefix>proxcloud/pc-d-0000000a/</Prefix>", version),
			markersXML + oldXMLFor("pc-d-", "std-"), `"mine" for a part of proxcloud/`},
		"one for a tag": {handXML("mine", "Enabled", "<Tag><Key>a</Key><Value>b</Value></Tag>", version),
			markersXML, `"mine" for a part of pc-d- "mine" for a part of std- "mine" for a part of proxcloud/`},
		"one for big files of a place": {handXML("mine", "Enabled", "<And><Prefix>std-</Prefix><ObjectSizeGreaterThan>9</ObjectSizeGreaterThan></And>", version),
			markersXML + oldXMLFor("pc-d-", "proxcloud/"), `"mine" for a part of std-`},
		"a part and the whole":   {handXML("part", "Enabled", "<Prefix>pc-d-0000000a/</Prefix>", version) + handXML("mine", "Enabled", all, version), markersXML, ""},
		"ours with other days":   {strings.Replace(oldXML, ">1<", ">14<", 1), markersXML, ""},
		"ours, turned off":       {strings.Replace(oldXML, "Enabled", "Disabled", 1), markersXML, ""},
		"both of ours, and more": {markersXML + handXML("files", "Enabled", all, beyondS3) + oldXML, "", ""},
		"other days for one of our places, beside a folder of his own": {handXML("mine", "Enabled", "<Prefix>scratch/</Prefix>", version) + longer,
			markersXML + oldXMLFor("std-", "proxcloud/"), ""},
		"other days for one of our places only":  {longer, markersXML + oldXMLFor("std-", "proxcloud/"), ""},
		"one of our places, turned off":          {strings.Replace(longer, "Enabled", "Disabled", 1), markersXML + oldXMLFor("std-", "proxcloud/"), ""},
		"ours with a number of versions to keep": {strings.Replace(oldXML, "</NoncurrentDays>", "</NoncurrentDays><NewerNoncurrentVersions>3</NewerNoncurrentVersions>", 1), markersXML, ""},
	} {
		doc := ""
		if tc.have != "" {
			doc = document(tc.have)
		}
		holds := func(folder string) (bool, error) { return false, fmt.Errorf("asked for %s", folder) }
		next, open, err := backupRules(doc, nil, time.Time{}, now, holds)
		want := document(tc.have + tc.added)
		if doc == "" {
			want = `<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` + tc.added + "</LifecycleConfiguration>"
		}
		if err != nil || next != want || open != tc.open {
			t.Errorf("%s: open %q, %v\n got %s\nwant %s", name, open, err, next, want)
		}
		if again, _, err := backupRules(next, nil, time.Time{}, now, holds); err != nil || again != next {
			t.Errorf("%s: a second run changes the rules again: %v\n%s", name, err, again)
		}

		// The same when the portal was there first, as it is on every site soon after the update: with its rule for the whole
		// bucket, and with those for the places alone.
		for _, places := range [][]string{{""}, {"pc-d-", "std-", "proxcloud/"}} {
			first := ""
			for _, place := range places {
				if rule := stored(place); !strings.Contains(tc.have, idRE.FindString(rule)) { // one that somebody changed is there once
					first += rule
				}
			}
			next, open, err := backupRules(document(first+tc.have), nil, time.Time{}, now, holds)
			if err != nil || open != tc.open || !slices.Equal(ruleSet(next), ruleSet(want)) {
				t.Errorf("%s, after the portal: open %q, %v\n got %s\nwant %s", name, open, err, next, want)
			}
			for _, rule := range ruleRE.FindAllString(tc.have, -1) {
				if !strings.Contains(next, rule) {
					t.Errorf("%s, after the portal: the text of %s was changed", name, rule)
				}
			}
			if again, _, err := backupRules(next, nil, time.Time{}, now, holds); err != nil || again != next {
				t.Errorf("%s, after the portal: a second run changes the rules again: %v\n%s", name, err, again)
			}
		}
	}

	// Once the rule set by hand is gone, the portal has the whole bucket again.
	const scratch = "<Rule><ID>mine</ID><Status>Enabled</Status><Filter><Prefix>scratch/</Prefix></Filter>" + version + "</Rule>"
	beside, _, err := backupRules(document(scratch), nil, time.Time{}, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	alone, _, err := backupRules(strings.Replace(beside, scratch, "", 1), nil, time.Time{}, now, nil)
	if want := document(markersXML + oldXML); err != nil || alone != want {
		t.Errorf("without the rule set by hand: %v\n got %s\nwant %s", err, alone, want)
	}
	for _, broken := range []string{"<html>sign in", `<a><Rule><ID>x</ID></Rule></a>`} {
		if next, _, err := backupRules(broken, nil, time.Time{}, now, nil); err == nil {
			t.Errorf("%q was taken for rules, and would be written over with %s", broken, next)
		}
	}
}

// The rules of deleted databases: at the midnight after the last day, moved by no later run, and gone only once that day
// is over and the store has done it.
func TestBackupRulesOfDeletedDatabases(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC)
	const folder = "pc-d-00000003/"
	base := document(markersXML + oldXML)
	first, _, err := backupRules(base, []string{folder}, now.AddDate(0, 0, 7), now, nil)
	if want := document(markersXML + oldXML + deletedXML(folder, "2027-01-03T00:00:00Z")); err != nil || first != want {
		t.Fatalf("%v\n got %s\nwant %s", err, first, want)
	}
	if again, _, err := backupRules(first, []string{folder}, now.AddDate(0, 0, 9), now, nil); err != nil || again != first {
		t.Errorf("the same database again changes the rules: %v\n%s", err, again)
	}

	asked := []string{}
	due := document(deletedXML("pc-d-00000001/", "2026-11-26T00:00:00Z") + markersXML + oldXML + deletedXML("proxcloud/pc-d-00000002", "2026-12-26T00:00:00.000Z") + deletedXML("pc-d-00000004/", "2026-12-27T00:00:00Z"))
	next, _, err := backupRules(due, nil, time.Time{}, now, func(folder string) (bool, error) {
		asked = append(asked, folder)
		return folder == "pc-d-00000001/", nil // the store was away for a month and has not caught up
	})
	if want := strings.Replace(due, deletedXML("proxcloud/pc-d-00000002", "2026-12-26T00:00:00.000Z"), "", 1); err != nil || next != want || !slices.Equal(slices.Sorted(slices.Values(asked)), []string{"pc-d-00000001/", "proxcloud/pc-d-00000002"}) {
		t.Errorf("asked %q, %v\n got %s\nwant %s", asked, err, next, want)
	}
	if next, _, err := backupRules(due, nil, time.Time{}, now, func(string) (bool, error) { return false, errors.New("away") }); err == nil {
		t.Errorf("a folder that cannot be listed lets its rule go: %s", next)
	}

	// A full bucket is an error, so that the caller tries again, and takes one more as soon as one is over.
	full := markersXML + oldXML + deletedXML("pc-d-000003e7/", "2026-12-26T00:00:00Z")
	for i := range maxLifecycleRules - 3 {
		full += deletedXML(fmt.Sprintf("pc-d-%08x/", i+0x1000), "2027-01-03T00:00:00Z")
	}
	if _, _, err := backupRules(document(full), []string{folder}, now, now, func(string) (bool, error) { return true, nil }); err == nil {
		t.Error("a bucket with 1000 rules took one more")
	}
	if next, _, err := backupRules(document(full), []string{folder}, now, now, func(string) (bool, error) { return false, nil }); err != nil || strings.Count(next, "<Rule>") != maxLifecycleRules || !strings.Contains(next, folder) {
		t.Errorf("a slot that is free again is not used: %d rules, %v", strings.Count(next, "<Rule>"), err)
	}
}

// lifecycleStore answers for one bucket: its rules, and with a status other than 0 what a read or a write is refused with.
type lifecycleStore struct {
	rules             string // the document, "" for none
	files             string // the name of the one file there is
	full              string // what the names of more folders with files begin with
	read, write, list int
	puts              int
	slow              time.Duration // how long a listing takes
}

func (s *lifecycleStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, code string) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("<Error><Code>" + code + "</Code></Error>"))
	}
	switch q := r.URL.Query(); {
	case r.URL.Path == "/" && r.Method == http.MethodGet:
		_, _ = w.Write([]byte(`<ListAllMyBucketsResult><Buckets>` +
			`<Bucket><Name>cnpg-backups</Name></Bucket><Bucket><Name>cnpg-backups-665f0123456789abcdef0001</Name></Bucket>` +
			`<Bucket><Name>cnpg-backups-old</Name></Bucket><Bucket><Name>etcd-665f0123456789abcdef0001</Name></Bucket>` +
			`<Bucket><Name>cnpg-backups-665f0123456789abcdef0002</Name></Bucket></Buckets></ListAllMyBucketsResult>`))
	case q.Get("list-type") == "2" && s.list != 0:
		refuse(s.list, "Refused")
	case q.Get("list-type") == "2":
		time.Sleep(s.slow)
		_, _ = w.Write([]byte("<ListBucketResult>"))
		if s.files != "" && strings.HasPrefix(s.files, q.Get("prefix")) || s.full != "" && strings.HasPrefix(q.Get("prefix"), s.full) {
			_, _ = w.Write([]byte("<Contents><Key>" + s.files + "</Key></Contents>"))
		}
		_, _ = w.Write([]byte("</ListBucketResult>"))
	case !q.Has("lifecycle"):
		refuse(http.StatusNotImplemented, "Unexpected")
	case r.Method == http.MethodGet && s.read != 0:
		refuse(s.read, "Refused")
	case r.Method == http.MethodGet && r.URL.Path == "/cnpg-backups-gone":
		refuse(http.StatusNotFound, "NoSuchBucket")
	case r.Method == http.MethodGet && s.rules == "":
		refuse(http.StatusNotFound, "NoSuchLifecycleConfiguration")
	case r.Method == http.MethodGet:
		_, _ = w.Write([]byte(s.rules))
	case r.Method == http.MethodPut:
		s.puts++
		if s.write != 0 {
			refuse(s.write, "Refused")
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.rules = string(body)
	}
}

func TestExpireBackups(t *testing.T) {
	store := &lifecycleStore{}
	srv := httptest.NewServer(store)
	defer srv.Close()
	cfg := ObjectStoreConfig{AdminURL: srv.URL + "/", AdminAccessKey: "AK", AdminSecretKey: "SK"}
	expire := func(project string, folders ...string) error {
		return ExpireBackups(t.Context(), cfg, "cnpg-backups", project, folders, time.Now().AddDate(0, 0, -30))
	}

	if ids, err := BackupProjects(t.Context(), cfg, "cnpg-backups"); err != nil || strings.Join(ids, " ") != "665f0123456789abcdef0001 665f0123456789abcdef0002" {
		t.Errorf("projects with a bucket: %v, %v", ids, err)
	}
	for range 2 { // the second finds the rules and writes nothing
		if err := expire("p1"); err != nil {
			t.Fatal(err)
		}
	}
	if store.puts != 1 || !strings.Contains(store.rules, markersXML+oldXML) {
		t.Errorf("%d writes, rules %s", store.puts, store.rules)
	}
	if err := expire("gone"); err != nil || store.puts != 1 {
		t.Errorf("a project without a bucket: %v, %d writes", err, store.puts)
	}

	// The day of a deleted database is long over: its rule stays while a file does, or while nobody can tell.
	if err := expire("p1", "pc-d-0000000c/"); err != nil || store.puts != 2 {
		t.Fatal(err, store.puts)
	}
	store.files = "pc-d-0000000c/base/1/data.tar"
	if err := expire("p1"); err != nil || store.puts != 2 {
		t.Errorf("a file is left: %v, %d writes, rules %s", err, store.puts, store.rules)
	}
	store.list = http.StatusForbidden
	if err := expire("p1"); err == nil || store.puts != 2 {
		t.Errorf("a folder that cannot be listed: %v, %d writes", err, store.puts)
	}
	store.files, store.list = "pc-d-0000000d/base/1/data.tar", 0
	if err := expire("p1"); err != nil || store.puts != 3 || strings.Contains(store.rules, "0000000c") {
		t.Errorf("no file is left: %v, %d writes, rules %s", err, store.puts, store.rules)
	}

	// Rules that cannot be read are never written over, and whatever a write is refused with is an error.
	store.rules, store.read = "", http.StatusForbidden
	if err := expire("p1"); err == nil || store.puts != 3 {
		t.Errorf("rules that cannot be read: %v, %d writes", err, store.puts)
	}
	store.read = 0
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotImplemented} {
		store.write = status
		if err := expire("p1"); err == nil {
			t.Errorf("a store that answers %d was taken for one that has the rules", status)
		}
	}

	// Never a whole bucket, nor every database.
	puts := store.puts
	store.write = 0
	for _, folder := range []string{"", "proxcloud/", "pc-d-", "pc-d-0000000c/../", "etcd/"} {
		if err := expire("p1", folder); err == nil || store.puts != puts {
			t.Errorf("a request to empty %q was taken: %v", folder, err)
		}
	}
	if err := expire(""); err == nil {
		t.Error("a request without a project was taken")
	}
}

// More old rules than one call has the time to check: the rule of a newly deleted database is written all the same, and the
// old ones go over several calls.
func TestExpireBackupsWithManyOldRules(t *testing.T) {
	const old = 16
	rules := markersXML + oldXML
	for i := range old {
		rules += deletedXML(fmt.Sprintf("pc-d-%08x/", i+0x1000), "2026-12-01T00:00:00Z")
	}
	store := &lifecycleStore{rules: document(rules), slow: 100 * time.Millisecond}
	srv := httptest.NewServer(store)
	defer srv.Close()
	cfg := ObjectStoreConfig{AdminURL: srv.URL + "/", AdminAccessKey: "AK", AdminSecretKey: "SK"}
	expire := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond) // the checks alone take 1.6 s
		defer cancel()
		if err := ExpireBackups(ctx, cfg, "cnpg-backups", "p1", []string{"pc-d-0000000c/"}, time.Now().AddDate(0, 0, 7)); err != nil {
			t.Fatal(err)
		}
	}
	left := func() int { return strings.Count(store.rules, "proxcloud-deleted:pc-d-00001") }
	expire()
	if n := left(); !strings.Contains(store.rules, "proxcloud-deleted:pc-d-0000000c/") || n == 0 || n == old {
		t.Fatalf("after the first call %d of %d old rules are left: %s", n, old, store.rules)
	}
	for range old {
		if left() > 0 {
			expire()
		}
	}
	if n := left(); n != 0 || !strings.Contains(store.rules, "proxcloud-deleted:pc-d-0000000c/") {
		t.Errorf("%d old rules stay: %s", n, store.rules)
	}
}

// A full bucket whose first old folders still have files, more of them than one call can look at: the empty folders behind
// them get their turn, and with their room the next deleted database its rule.
func TestExpireBackupsReachesFoldersBehindFullOnes(t *testing.T) {
	const full, empty = 30, 4
	rules := markersXML + oldXML
	for i := range full {
		rules += deletedXML(fmt.Sprintf("pc-d-%08x/", i+0x2000), "2026-12-01T00:00:00Z")
	}
	for i := range empty {
		rules += deletedXML(fmt.Sprintf("pc-d-%08x/", i+0x1000), "2026-12-01T00:00:00Z")
	}
	for i := range maxLifecycleRules - 2 - full - empty {
		rules += deletedXML(fmt.Sprintf("pc-d-%08x/", i+0x3000), "2999-01-01T00:00:00Z")
	}
	store := &lifecycleStore{rules: document(rules), full: "pc-d-00002", slow: 20 * time.Millisecond}
	srv := httptest.NewServer(store)
	defer srv.Close()
	cfg := ObjectStoreConfig{AdminURL: srv.URL + "/", AdminAccessKey: "AK", AdminSecretKey: "SK"}
	const folder = "pc-d-0000000c/"
	count := func(what string) int { return strings.Count(store.rules, "proxcloud-deleted:"+what) }
	for range 100 { // each looks at less than ten of the 34
		ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
		err := ExpireBackups(ctx, cfg, "cnpg-backups", "p1", []string{folder}, time.Now().AddDate(0, 0, 7))
		cancel()
		if err != nil && !strings.Contains(err.Error(), "rules would be needed") {
			t.Fatal(err)
		}
		if count("pc-d-00001") == 0 {
			break
		}
	}
	if count(folder) != 1 || count("pc-d-00001") != 0 || count("pc-d-00002") != full || count("pc-d-00003") != maxLifecycleRules-2-full-empty {
		t.Errorf("new %d, empty %d, full %d, not due %d", count(folder), count("pc-d-00001"), count("pc-d-00002"), count("pc-d-00003"))
	}
}

// A full bucket with one empty old folder, and a store that takes more than half of the time to list it: the folder's rule
// goes all the same, and the next deleted database gets its own.
func TestExpireBackupsWithASlowListing(t *testing.T) {
	rules := markersXML + oldXML + deletedXML("pc-d-00001000/", "2026-12-01T00:00:00Z")
	for i := range maxLifecycleRules - 3 {
		rules += deletedXML(fmt.Sprintf("pc-d-%08x/", i+0x3000), "2999-01-01T00:00:00Z")
	}
	store := &lifecycleStore{rules: document(rules), slow: 1200 * time.Millisecond}
	srv := httptest.NewServer(store)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	cfg := ObjectStoreConfig{AdminURL: srv.URL + "/", AdminAccessKey: "AK", AdminSecretKey: "SK"}
	if err := ExpireBackups(ctx, cfg, "cnpg-backups", "p1", []string{"pc-d-0000000c/"}, time.Now().AddDate(0, 0, 7)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(store.rules, "pc-d-00001000/") || !strings.Contains(store.rules, "proxcloud-deleted:pc-d-0000000c/") || store.puts != 1 {
		t.Errorf("after %d writes the old rule stays or the new one is missing", store.puts)
	}
}
