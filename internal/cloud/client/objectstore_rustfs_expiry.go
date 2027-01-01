package client

// objectstore_rustfs_expiry.go: what leaves the backup buckets of the platform's internal store.
//
// The buckets are versioned, so what was deleted or written over by mistake can be fetched back for a while. The backup
// tools delete without naming a version, which keeps the data under a delete marker, and a project's limited user may set
// no lifecycle rule. So the portal sets them, with the root key and on this store only. It never changes or removes a rule
// that somebody else set, or one of its own that somebody changed.

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	// oldVersionsRule is the id of the rule for deleted and replaced files. For one folder only, the folder follows after a
	// colon. An operator can change its days or disable it: only as the portal wrote it, the portal takes it away again.
	oldVersionsRule = "proxcloud-old-versions"
	// oldVersionDays is how long they stay. S3 rounds up to the next midnight UTC, so it is one to two days, and the least S3
	// takes. It is part of the room operators are told to plan (docs/managed-dbaas.md, "Limits of MariaDB backups").
	oldVersionDays = 1
	// deleteMarkersRule is the id of the rule for delete markers that have no version left. They hold no data, so it says
	// nothing on how long a version stays.
	deleteMarkersRule = "proxcloud-delete-markers"
	// deletedRule begins the id of a rule for the files of a deleted database; their folder follows.
	deletedRule = "proxcloud-deleted:"
	// maxLifecycleRules is what S3 takes for one bucket, and RustFS too.
	maxLifecycleRules = 1000
)

var (
	projectIDRE = regexp.MustCompile(`^[0-9a-f]{24}$`)
	// databaseFolderRE is what ExpireBackups may empty: the folders of one database, never a whole bucket.
	databaseFolderRE = regexp.MustCompile(`^(proxcloud/)?(pc-d-|std-)[0-9a-f]{8}/?$`)
	// backupPlaces is what the names of all backup files begin with (databaseFolderRE).
	backupPlaces = []string{"pc-d-", "std-", "proxcloud/"}
	// valueRE finds an element that holds a value, not one that holds other elements.
	valueRE = regexp.MustCompile(`<\w+>[^<]+`)
)

// BackupProjects lists the ids of the projects that have a backup bucket on the internal store, deleted projects included.
func BackupProjects(ctx context.Context, cfg ObjectStoreConfig, baseBucket string) ([]string, error) {
	r, err := internalAdmin(ctx, &cfg)
	if err != nil {
		return nil, err
	}
	defer r.closeOwnTransport(cfg)
	out, err := r.adminS3.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		return nil, fmt.Errorf("rustfs: list the buckets: %w", err)
	}
	var ids []string
	for _, b := range out.Buckets {
		if id, ok := strings.CutPrefix(awsv2.ToString(b.Name), BackupProjectBucket(baseBucket, "")); ok && projectIDRE.MatchString(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// ExpireBackups makes sure that what is deleted in a project's backup bucket leaves the store. With the folders of a
// deleted database, also that every file in them goes at the first midnight UTC after at; a day that was set before stays.
// Any error means that a later call has to try again. A bucket that is not there has nothing to expire.
//
// S3 has no single step for reading and changing the rules: the caller makes sure that nobody else does it at the same
// time (dbaascred.Repo). Somebody who changes them with an S3 client at that moment can lose his change.
func ExpireBackups(ctx context.Context, cfg ObjectStoreConfig, baseBucket, projectID string, folders []string, at time.Time) error {
	bucket := BackupProjectBucket(baseBucket, projectID)
	if projectID == "" || !ValidBucketName(bucket) || slices.ContainsFunc(folders, func(f string) bool { return !databaseFolderRE.MatchString(f) }) {
		return errors.New("rustfs: invalid backup expiry request")
	}
	r, err := internalAdmin(ctx, &cfg)
	if err != nil {
		return err
	}
	defer r.closeOwnTransport(cfg)

	rules, err := r.lifecycle(ctx, http.MethodGet, bucket, "")
	if notFound(err, "NoSuchBucket") {
		return nil
	}
	if err != nil && !notFound(err, "NoSuchLifecycleConfiguration") {
		return fmt.Errorf("rustfs: read the lifecycle rules of %s: %w", bucket, err)
	}
	// Old folders are looked at for half of the time. A look that began by then may go on until a fifth is left, for the
	// write: a slow store then still gets one done in each call. A folder without an answer counts as not empty: its rule
	// stays, what was found is written, and a later call looks at it (backupRules asks in a new order each time).
	checks, begin := ctx, func() bool { return true }
	if end, ok := ctx.Deadline(); ok {
		left := time.Until(end)
		half := end.Add(-left / 2)
		most, cancel := context.WithDeadline(ctx, end.Add(-left/5))
		defer cancel()
		checks, begin = most, func() bool { return time.Now().Before(half) }
	}
	next, open, err := backupRules(rules, folders, at, time.Now(), func(folder string) (bool, error) {
		if !begin() {
			return true, ctx.Err()
		}
		out, err := r.adminS3.ListObjectsV2(checks, &s3.ListObjectsV2Input{Bucket: &bucket, Prefix: &folder, MaxKeys: awsv2.Int32(1)})
		if checks.Err() != nil {
			return true, ctx.Err()
		}
		if err != nil {
			return false, fmt.Errorf("list %s: %w", folder, err)
		}
		return len(out.Contents) > 0 || awsv2.ToBool(out.IsTruncated), nil
	})
	if err != nil {
		return fmt.Errorf("rustfs: the lifecycle rules of %s: %w", bucket, err)
	}
	if open != "" && len(folders) == 0 {
		slog.WarnContext(ctx, "rustfs: a lifecycle rule set by hand keeps old versions of some backups only, and the others stay for good. Set one for all of them, or remove it", "bucket", bucket, "rules", open)
	}
	if next == rules {
		return nil
	}
	if _, err := r.lifecycle(ctx, http.MethodPut, bucket, next); err != nil {
		return fmt.Errorf("rustfs: set the lifecycle rules of %s: %w", bucket, err)
	}
	return nil
}

// closeOwnTransport ends the connections of a client that was made for one call. Without a CA bundle they are the process's.
func (r *rustfsBackend) closeOwnTransport(cfg ObjectStoreConfig) {
	if cfg.CABundle != "" {
		r.http.CloseIdleConnections()
	}
}

// lifecycle reads or writes the rules of a bucket as text. The S3 client would drop what RustFS knows beyond S3
// (ExpiredObjectAllVersions, DelMarkerExpiration), and so change a rule that somebody set by hand.
func (r *rustfsBackend) lifecycle(ctx context.Context, method, bucket, rules string) (string, error) {
	var body []byte
	if rules != "" {
		body = []byte(rules)
	}
	resp, err := r.signed(ctx, method, strings.TrimSuffix(r.adminURL, rustfsAdminPath)+"/"+bucket, "lifecycle=", body)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return "", &adminError{Status: resp.StatusCode, Method: method, Path: "/" + bucket + "?lifecycle", Body: strings.TrimSpace(string(answer))}
	}
	return string(answer), err
}

func ruleXML(id, prefix, action string) string {
	return "<Rule><ID>" + id + "</ID><Status>Enabled</Status><Filter><Prefix>" + prefix + "</Prefix></Filter>" + action + "</Rule>"
}

// oldVersionsXML is the portal's rule for the old versions of the files whose names begin with place, "" for all.
func oldVersionsXML(place string) string {
	return ruleXML(strings.TrimSuffix(oldVersionsRule+":"+place, ":"), place, fmt.Sprintf("<NoncurrentVersionExpiration><NoncurrentDays>%d</NoncurrentDays></NoncurrentVersionExpiration>", oldVersionDays))
}

// asWritten says whether the store's text of a rule holds the same values as the portal's. A store has an order of its own.
func asWritten(stored, portals string) bool {
	values := func(text string) []string {
		v := valueRE.FindAllString(text, -1)
		slices.Sort(v)
		return v
	}
	return slices.Equal(values(stored), values(portals))
}

// backupRules is rules, the text of a bucket's lifecycle rules or "", with the portal's own. Every other rule keeps its
// text. Where the portal's rules for old versions belong follows from the others alone, so it is the same whichever was
// there first: a rule that somebody adds later moves them out of its way, and when it is gone they come back. The rule for
// a deleted database goes once its day is over and holds finds no file in the folder any more: a store that was away on
// that day still has to do it. open names the rules set by hand that leave some old versions without one.
func backupRules(rules string, folders []string, at, now time.Time, holds func(folder string) (bool, error)) (next, open string, err error) {
	var have struct {
		Rules []lifecycleRule `xml:"Rule"`
	}
	if rules != "" {
		if err := xml.Unmarshal([]byte(rules), &have); err != nil {
			return "", "", err
		}
	}
	if next = rules; len(have.Rules) == 0 {
		next = `<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></LifecycleConfiguration>`
	}
	count, known := len(have.Rules), map[string]bool{}
	drop := func(rule lifecycleRule) {
		next = strings.Replace(next, "<Rule>"+rule.Text+"</Rule>", "", 1)
		count--
	}
	// What says how long old versions stay: the portal's rules as it wrote them, by their place, and what somebody decided.
	ours, byHand := map[string]lifecycleRule{}, []lifecycleRule(nil)
	// In a new order each time: when holds runs out of time, folders that still have files do not always hide the same others.
	over := map[int]bool{}
	for _, i := range rand.Perm(len(have.Rules)) {
		rule := have.Rules[i]
		if rule.Expiration == nil || rule.Expiration.Date == nil || !strings.HasPrefix(rule.ID, deletedRule) {
			continue
		}
		if day, err := time.Parse(time.RFC3339, *rule.Expiration.Date); err == nil && now.After(day) {
			folder, _ := rule.place()
			left, err := holds(folder)
			if err != nil {
				return "", "", err
			}
			over[i] = !left
		}
	}
	for i, rule := range have.Rules {
		if over[i] {
			drop(rule)
			continue
		}
		known[rule.ID] = true
		id, place, _ := strings.Cut(rule.ID, ":")
		if id == oldVersionsRule && (place == "" || slices.Contains(backupPlaces, place)) && asWritten(rule.Text, oldVersionsXML(place)) {
			ours[place] = rule
		} else if id == oldVersionsRule || rule.Status == "Enabled" && (rule.NoncurrentVersionExpiration != nil || rule.DelMarkerExpiration != nil) {
			byHand = append(byHand, rule)
		}
	}
	places, open := placesWithoutRule(byHand)
	for place, rule := range ours {
		if !slices.Contains(places, place) {
			drop(rule)
		}
	}
	added := ""
	add := func(id, text string) {
		if !known[id] {
			count++
			added += text
		}
	}
	add(deleteMarkersRule, ruleXML(deleteMarkersRule, "", "<Expiration><ExpiredObjectDeleteMarker>true</ExpiredObjectDeleteMarker></Expiration>"))
	for _, place := range places {
		add(strings.TrimSuffix(oldVersionsRule+":"+place, ":"), oldVersionsXML(place))
	}
	day := at.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	for _, folder := range folders {
		add(deletedRule+folder, ruleXML(deletedRule+folder, folder, "<Expiration><Date>"+day.Format(time.RFC3339)+"</Date></Expiration>"))
	}
	if added == "" {
		return next, open, nil
	}
	if count > maxLifecycleRules {
		return "", "", fmt.Errorf("%d rules would be needed, and a bucket takes %d: those of deleted databases go once their files are gone", count, maxLifecycleRules)
	}
	end := strings.LastIndex(next, "</LifecycleConfiguration>")
	if end < 0 {
		return "", "", errors.New("the store answered something else than its rules")
	}
	return next[:end] + added + next[end:], open, nil
}

// placesWithoutRule is where the portal's rule for old versions belongs beside what somebody decided: the whole bucket
// without any, else the backupPlaces that none of them touches. Of two rules S3 takes the shorter time, so one of the
// portal's over the same files would cut short what was decided. open names the rules that touch only a part of a place:
// S3 has no filter for the rest.
func placesWithoutRule(byHand []lifecycleRule) (places []string, open string) {
	if len(byHand) == 0 {
		return []string{""}, ""
	}
	for _, place := range backupPlaces {
		all, part := false, ""
		for _, rule := range byHand {
			prefix, some := rule.place()
			if strings.HasPrefix(place, prefix) && !some {
				all = true
			} else if strings.HasPrefix(place, prefix) || strings.HasPrefix(prefix, place) {
				part = rule.ID
			}
		}
		if !all && part == "" {
			places = append(places, place)
		} else if !all {
			open += fmt.Sprintf("%q for a part of %s ", part, place)
		}
	}
	return places, strings.TrimSpace(open)
}
