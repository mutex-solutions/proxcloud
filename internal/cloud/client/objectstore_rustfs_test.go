package client

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func TestRustFSPolicyLockFailureStopsWrites(t *testing.T) {
	var calls atomic.Int32
	cc := rustfsClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	r := cc.objectBackend.(*rustfsBackend)
	unavailable := errors.New("lock unavailable")
	r.policyLock = func(_ context.Context, key string) (context.Context, func(), error) {
		if key != "rustfs-policy:"+r.adminURL {
			t.Fatalf("wrong lock scope: %s", key)
		}
		return nil, nil, unavailable
	}
	ctx := t.Context()
	_, _, ensure := r.EnsureProjectUser(ctx, "")
	_, create := r.CreateBucket(ctx, CreateBucketOpts{Name: "photos"})
	for _, err := range []error{ensure, create, r.SetBucketQuota(ctx, "photos", 1, 0, true), r.DeleteBucket(ctx, "photos"), r.ForceDeleteBucket(ctx, "photos"), r.PurgeProjectUser(ctx)} {
		if !errors.Is(err, unavailable) || calls.Load() != 0 {
			t.Fatalf("policy operation without lock: %v, %d calls", err, calls.Load())
		}
	}
}

func TestProjectPolicyRoundTrip(t *testing.T) {
	raw, _ := json.Marshal(projectPolicyDoc([]string{"a", "b"}))
	var doc struct{ Statement []rustfsPolicyStmt }
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if got := policyBuckets(doc.Statement); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("buckets = %v", got)
	}
	// The Deny on bucket create/delete never reads as ownership, and an empty project owns nothing.
	raw, _ = json.Marshal(projectPolicyDoc(nil))
	doc.Statement = nil
	_ = json.Unmarshal(raw, &doc)
	if got := policyBuckets(doc.Statement); len(got) != 0 {
		t.Fatalf("empty project owns %v", got)
	}
	if doc.Statement[0].Effect != "Deny" {
		t.Fatalf("first statement = %+v", doc.Statement[0])
	}
}

func TestKeepLastUsage(t *testing.T) {
	old := map[string]any{"sizeInBytes": 42.0, "objectCount": 3.0, "sizeInGb": "0.01"}
	fresh := map[string]any{"sizeInBytes": int64(0), "objectCount": int64(0), "usageUnknown": true, "quotaBytes": int64(9)}
	KeepLastUsage(old, fresh)
	if fresh["sizeInBytes"] != 42.0 || fresh["objectCount"] != 3.0 || fresh["usageUnknown"] != nil || fresh["quotaBytes"] != int64(9) {
		t.Fatalf("merged = %v", fresh)
	}
	known := map[string]any{"sizeInBytes": int64(7)}
	KeepLastUsage(old, known)
	if known["sizeInBytes"] != int64(7) {
		t.Fatalf("known usage overwritten: %v", known)
	}
}

// Every change of a billed number leaves what the row had until then, the first one in a minute only. A failed scan is no
// change, and the entries stay on the row, pastUsageKept of them at most.
func TestKeepLastUsagePastUsage(t *testing.T) {
	entry := func(until time.Time, size float64) any {
		return map[string]any{"until": until.UTC().Format(time.RFC3339), "sizeInBytes": size}
	}
	now := time.Date(2026, 11, 10, 10, 45, 1, 0, time.UTC)
	early := entry(now.Add(-3*time.Hour), 0)
	var many []any
	for h := pastUsageKept; h > 0; h-- {
		many = append(many, entry(now.Add(-time.Duration(h)*time.Hour), float64(h)))
	}
	busy := []any{early}
	for m := pastUsageKept - 1; m > 0; m-- {
		busy = append(busy, entry(now.Truncate(time.Hour).Add(-time.Duration(m)*30*time.Second), float64(m)))
	}
	for _, c := range []struct {
		name       string
		old, fresh map[string]any
		kept       []any // the entries before
		added      bool
	}{
		{"filled", map[string]any{"sizeInBytes": 0.0}, map[string]any{"sizeInBytes": int64(5)}, nil, true},
		{"a stale size", map[string]any{"sizeInBytes": 3.0, "pastUsage": []any{early}}, map[string]any{"sizeInBytes": int64(5)}, []any{early}, true},
		{"emptied", map[string]any{"sizeInBytes": 5.0}, map[string]any{"sizeInBytes": int64(0)}, nil, true},
		{"a new quota", map[string]any{"sizeInBytes": 5.0}, map[string]any{"sizeInBytes": int64(5), "quotaBytes": int64(9)}, nil, true},
		{"the same", map[string]any{"sizeInBytes": 5.0, "objectCount": 2.0, "pastUsage": []any{early}}, map[string]any{"sizeInBytes": int64(5), "objectCount": int64(2)}, []any{early}, false},
		{"scan failed", map[string]any{"sizeInBytes": 5.0, "pastUsage": []any{early}}, map[string]any{"sizeInBytes": int64(0), "usageUnknown": true}, []any{early}, false},
		{"a second change in the minute", map[string]any{"sizeInBytes": 5.0, "pastUsage": []any{early, entry(now, 0)}}, map[string]any{"sizeInBytes": int64(9)}, []any{early, entry(now, 0)}, false},
		{"a second change in the hour", map[string]any{"sizeInBytes": 5.0, "pastUsage": []any{early, entry(now.Add(-2*time.Second), 0)}}, map[string]any{"sizeInBytes": int64(9)}, []any{early, entry(now.Add(-2*time.Second), 0)}, true},
		{"full", map[string]any{"sizeInBytes": 5.0, "pastUsage": many}, map[string]any{"sizeInBytes": int64(9)}, many[1:], true},
		// Many changes in one hour do not push out the first of an earlier hour.
		{"full, with several in an hour", map[string]any{"sizeInBytes": 5.0, "pastUsage": busy}, map[string]any{"sizeInBytes": int64(9)}, slices.Delete(slices.Clone(busy), 2, 3), true},
	} {
		size := c.old["sizeInBytes"]
		keepLastUsage(c.old, c.fresh, now)
		got, _ := c.fresh["pastUsage"].([]any)
		if c.added {
			if len(got) == 0 {
				t.Errorf("%s: no entry", c.name)
				continue
			}
			last := got[len(got)-1].(map[string]any)
			got = got[:len(got)-1]
			if last["until"] != now.Format(time.RFC3339) || last["sizeInBytes"] != size {
				t.Errorf("%s: entry %v, want the old size %v until now", c.name, last, size)
			}
		}
		if len(got) != len(c.kept) || (len(got) > 0 && !reflect.DeepEqual(got, c.kept)) {
			t.Errorf("%s: kept %v, want %v", c.name, got, c.kept)
		}
	}
}

// A bucket created empty at 10:05, a quota at 10:15, 100 GB at 10:45 and 75 GB at 10:48: what the sync keeps on the row,
// through the provider and the engine at 1 per GB and unit. Every minute is billed at the size it had.
func TestPastUsageBillsEachUnit(t *testing.T) {
	at := func(h, m, s int) time.Time { return time.Date(2026, 11, 10, h, m, s, 0, time.UTC) }
	everyMinuteTo := func(last time.Time) (out []time.Time) {
		for m := at(10, 6, 0); !m.After(last); m = m.Add(time.Minute) {
			out = append(out, m)
		}
		return out
	}
	created, one := at(10, 5, 0), decimal.NewFromInt(1)
	for _, c := range []struct {
		name, unit string
		charges    []time.Time
		want       int64
	}{
		{"the first minute with data", pricing.TimeUnitMinute, everyMinuteTo(at(10, 46, 0)), 100},
		{"three minutes at 100 and two at 75", pricing.TimeUnitMinute, everyMinuteTo(at(10, 50, 0)), 450},
		{"the same in one late charge", pricing.TimeUnitMinute, []time.Time{at(10, 50, 0)}, 450},
		{"an hour price takes the size at the end of the hour", pricing.TimeUnitHour, []time.Time{at(11, 0, 0)}, 75},
	} {
		row := map[string]any{"bucketName": "photos", "sizeInBytes": int64(0)}
		changes := []struct {
			at        time.Time
			gb, quota int64
		}{{at: at(10, 15, 0), quota: 500}, {at: at(10, 45, 1), gb: 100, quota: 500}, {at: at(10, 48, 1), gb: 75, quota: 500}}
		rules := []pricing.PricePlanRule{{ID: "r", TimeUnit: c.unit, ResourceType: "bucket", ApplyMethod: pricing.ApplyAddToTotal,
			Prices: []pricing.PricePlanRulePrice{{AttributeName: "size_gb", Tiers: []pricing.PriceTier{{Value: &one}}}}}}
		bill := &pricing.Bill{InvoiceCurrency: "USD", BillingCycle: &pricing.BillBillingCycle{StartDate: &created}}
		for _, now := range c.charges {
			for ; len(changes) > 0 && !changes[0].at.After(now); changes = changes[1:] {
				fresh := map[string]any{"bucketName": "photos", "sizeInBytes": changes[0].gb << 30, "quotaBytes": changes[0].quota << 30}
				keepLastUsage(row, fresh, changes[0].at)
				row = fresh
			}
			rs, err := billingresource.NewBucketProvider().GetBillingInformation(t.Context(), billingapi.BillingContext{},
				&cloud.CloudResource{ID: "r1", ProjectID: "p1", Type: cloud.TypeBucket, ExternalID: "photos", Data: row})
			if err != nil {
				t.Fatal(err)
			}
			res := pricing.FromAPIResource(rs[0])
			res.CreatedAt = &created
			rc := pricing.RatingContext{TimeUnit: c.unit, CycleTimestamp: now}
			if err := pricing.ChargeResource(pricing.NewEngine(nil), rc, pricing.BillingContext{}, bill, rules, res); err != nil {
				t.Fatal(err)
			}
		}
		if got := bill.Items[0].NetAmount; !got.Equal(decimal.NewFromInt(c.want)) {
			t.Errorf("%s: %s, want %d", c.name, got, c.want)
		}
	}
}

// The list the sync archives rows by: an answer that is not whole is an error and never "no buckets", a policy without a
// grant is none, and a bucket that is gone is left out without a write to the policy.
func TestRustFSListBuckets(t *testing.T) {
	const deny = `{"Effect":"Deny","Action":["s3:CreateBucket","s3:DeleteBucket"],"Resource":["arn:aws:s3:::*"]}`
	for _, c := range []struct {
		name, policy string
		truncated    bool
		noQuota      bool // the answer to the quota read is empty
		want         []string
		wantErr      bool
	}{
		{name: "one lives, one is gone", policy: `{"policy":{"Statement":[` + deny + `,{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::gone","arn:aws:s3:::photos"]}]}}`, want: []string{"photos"}},
		{name: "the quota answer is empty", policy: `{"policy":{"Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::photos"]}]}}`, noQuota: true, want: []string{"photos"}},
		{name: "no grant", policy: `{"policy":{"Statement":[` + deny + `]}}`, want: []string{}},
		{name: "cut off before the body", truncated: true, wantErr: true},
		{name: "empty", wantErr: true},
		{name: "no policy in it", policy: `{}`, wantErr: true},
		{name: "null", policy: `null`, wantErr: true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Errorf("%s: the list wrote: %s %s", c.name, r.Method, r.URL)
			}
			switch strings.TrimPrefix(r.URL.Path, "/rustfs/admin/v3/") {
			case "info-canned-policy":
				if c.truncated {
					w.Header().Set("Content-Length", "200")
					return
				}
				_, _ = io.WriteString(w, c.policy)
			case "datausageinfo":
				if len(c.want) == 0 {
					t.Errorf("%s: asked for sizes without any buckets", c.name)
				}
				_, _ = io.WriteString(w, `{"buckets_usage":{"photos":{"size":5,"objects_count":1}}}`)
			case "quota/photos":
				if c.noQuota {
					return
				}
				_, _ = io.WriteString(w, `{"quota":null}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		cc, err := NewRustFS(context.Background(), ObjectStoreConfig{S3Endpoint: srv.URL, Region: "us-east-1", AdminAccessKey: "AK", AdminSecretKey: "SK", RGWUID: "pc-p1"})
		if err != nil {
			t.Fatal(err)
		}
		list, err := cc.ListBuckets(context.Background())
		srv.Close()
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err %v, want an error: %v", c.name, err, c.wantErr)
			continue
		}
		names := []string{}
		for _, b := range list {
			names = append(names, b["bucketName"].(string))
			if unknown, _ := b["usageUnknown"].(bool); unknown != c.noQuota {
				t.Errorf("%s: usageUnknown %v, want %v: the old quota must stay when it was not read", c.name, unknown, c.noQuota)
			}
		}
		if !c.wantErr && !reflect.DeepEqual(names, c.want) {
			t.Errorf("%s: %v, want %v", c.name, names, c.want)
		}
	}
}

// countingStore answers for the bucket photos as RustFS 1.0.7 does: with its last count, and what it took and deleted since
// that count or since its start, whichever came later. The seconds are of its own clock, which begins at zero.
type countingStore struct {
	zero          int64
	at, up        int64 // when it answers and how long it runs then
	size, counted int64 // counted is when a count found that size, 0 = something was added up since
	walk, walked  int64 // what the last count found and when, of a bucket that changed meanwhile
	last          int64 // when the last count ended
	down          bool  // it does not say its sizes
	info          http.HandlerFunc
}

func (s *countingStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Date", time.Unix(s.zero+s.at, 0).UTC().Format(http.TimeFormat))
	when := func(at int64) string {
		if at == 0 {
			return `null`
		}
		return fmt.Sprintf(`{"secs_since_epoch":%d,"nanos_since_epoch":5}`, s.zero+at)
	}
	switch path := strings.TrimPrefix(r.URL.Path, "/rustfs/admin/v3/"); {
	case r.Method == http.MethodHead:
		w.WriteHeader(http.StatusNotFound)
	case path == "info-canned-policy":
		_, _ = io.WriteString(w, `{"policy":{"Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::photos"]}]}}`)
	case path == "datausageinfo" && s.down:
		w.WriteHeader(http.StatusServiceUnavailable)
	case path == "datausageinfo":
		state, walks := `"observed"`, ""
		if s.counted > 0 {
			state = `"carried","usage_certification":{"epoch":3,"cycle":7,"certified_at":` + when(s.counted) + `}`
		}
		if s.walked > 0 {
			walks = fmt.Sprintf(`"photos":{"usage":{"size":%d,"objects_count":%d,"usage_value_state":"observed"},"completed_at":%s}`, s.walk, s.walk/10, when(s.walked))
		}
		_, _ = fmt.Fprintf(w, `{"last_update":%s,"scanner_epoch":4,"usage_snapshot_bucket_observations":{%s},"buckets_usage":{"photos":{"size":%d,"objects_count":%d,"usage_value_state":%s}}}`,
			when(s.last), walks, s.size, s.size/10, state)
	case path == "info" && s.info != nil:
		s.info(w, r)
	case path == "info":
		_, _ = fmt.Fprintf(w, `{"info":{"servers":[{"state":"online","uptime":%d},{"state":"offline","uptime":0}]}}`, s.up)
	default:
		_, _ = io.WriteString(w, `{"quota":null}`)
	}
}

// The services gateway answers 403 to every S3 call of a bucket named like one of its reserved paths, so such a
// bucket is never created. The names are read from the gateway's own configuration.
func TestRustFSCreateRefusesNamesTheGatewayReserves(t *testing.T) {
	tpl, err := os.ReadFile("../../../deploy/charts/proxcloud-services-gateway/templates/haproxy.cfg.tpl")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range regexp.MustCompile(`(?m)^  acl reserved path_reg -i \^/\((.+)\)\(/\|\$\)$`).FindAllStringSubmatch(string(tpl), -1) {
		names = append(names, m[1])
	}
	if len(names) != strings.Count(string(tpl), "acl reserved ") || len(names) == 0 {
		t.Fatalf("read %d of the gateway's reserved lists", len(names))
	}
	if want := "^(" + strings.Join(names, "|") + ")$"; reservedBucketNameRE.String() != want {
		t.Errorf("the portal reserves %s, the gateway %s", reservedBucketNameRE, want)
	}
	var calls atomic.Int32
	cc := rustfsClient(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	for _, name := range strings.Split(strings.ReplaceAll(strings.Join(names, "|"), "[.]", "."), "|") {
		if !ValidBucketName(name) { // "ui" is too short for a bucket
			continue
		}
		if _, err := cc.CreateBucket(t.Context(), CreateBucketOpts{Name: name}); !errors.Is(err, ErrBucketNameReserved) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("%d calls to the store", calls.Load())
	}
	if reservedBucketNameRE.MatchString("assets-prod") || reservedBucketNameRE.MatchString("my.api") {
		t.Error("only the whole name is reserved")
	}
}

func rustfsClient(t *testing.T, store http.Handler) *Client {
	t.Helper()
	srv := httptest.NewServer(store)
	t.Cleanup(srv.Close)
	cc, err := NewRustFS(t.Context(), ObjectStoreConfig{S3Endpoint: srv.URL, Region: "us-east-1", AdminAccessKey: "AK", AdminSecretKey: "SK", RGWUID: "pc-p1"})
	if err != nil {
		t.Fatal(err)
	}
	return cc
}

// syncPhotos reads the store as the sync does and gives the row of photos after it, as the database keeps it, and the GB billed.
func syncPhotos(t *testing.T, cc *Client, row map[string]any) (map[string]any, float64) {
	t.Helper()
	list, err := cc.ListBuckets(t.Context())
	if err != nil || len(list) != 1 {
		t.Fatalf("%v %v", list, err)
	}
	if row != nil {
		KeepLastUsage(row, list[0])
		for _, k := range []string{"usageIfOlder", "usageUnknown"} {
			if v, ok := list[0][k]; ok {
				t.Errorf("%s %v is on the row", k, v)
			}
		}
	}
	raw, err := json.Marshal(list[0])
	if err != nil {
		t.Fatal(err)
	}
	stored := map[string]any{}
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	bill, err := billingresource.NewBucketProvider().GetBillingInformation(t.Context(), billingapi.BillingContext{},
		&cloud.CloudResource{ID: "r1", ProjectID: "p1", Type: cloud.TypeBucket, ExternalID: "photos", Data: stored})
	if err != nil {
		t.Fatal(err)
	}
	return stored, bill[0].Values["size_gb"].(float64)
}

// A store that does not say the sizes of its buckets, or has not counted one that exists for more than an hour, is logged once
// in each sync, however many projects it has, and the sync learns the reason. A new bucket and a store that has just started
// have time.
func TestRustFSSaysWhichSizesAreMissing(t *testing.T) {
	const hour = 60 * 60
	refuses := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
	}
	for _, c := range []struct {
		name   string
		store  countingStore
		lacks  bool   // the store does not list photos
		made   int64  // when photos was made
		gone   bool   // the caller of the sync has gone away
		fails  string // the path that answers 500
		reason string
		since  int64
		log    string
	}{
		{name: "counted", store: countingStore{at: 9 * hour, up: 9 * hour, counted: 60, last: 60}},
		{name: "no sizes", store: countingStore{at: 9 * hour, up: 9 * hour, down: true},
			reason: "The store does not say the sizes of its buckets: it answers /datausageinfo with HTTP 503.", log: "does not say the sizes"},
		{name: "no start", store: countingStore{at: 9 * hour, up: 9 * hour, last: 60, info: refuses(http.StatusServiceUnavailable)},
			reason: "The store does not say the sizes of its buckets: it answers /info with HTTP 503.", log: "does not say the sizes"},
		{name: "the start is no JSON", store: countingStore{at: 9 * hour, up: 9 * hour, last: 60, info: refuses(http.StatusOK)},
			reason: "The store does not say the sizes of its buckets: its answer could not be read.", log: "does not say the sizes"},
		{name: "no buckets of one project", store: countingStore{at: 9 * hour, up: 9 * hour, counted: 60, last: 60}, fails: "info-canned-policy?format=json&name=pc-p1",
			reason: "The store does not say the sizes of its buckets: it answers /info-canned-policy with HTTP 500.", log: "does not say the sizes"},
		{name: "no quota", store: countingStore{at: 9 * hour, up: 9 * hour, counted: 60, last: 60}, fails: "quota/videos?format=json",
			reason: "The store does not say the sizes of its buckets: it answers /quota/videos with HTTP 500.", log: "does not say the sizes"},
		{name: "not when a bucket was made", store: countingStore{at: 9 * hour, up: 9 * hour, last: 60}, lacks: true, fails: "/?x-id=ListBuckets",
			reason: "The store does not say the sizes of its buckets: its answer could not be read.", log: "nor when it was made"},
		{name: "the caller left", store: countingStore{at: 9 * hour, up: 9 * hour}, gone: true},
		{name: "not counted since it was made", store: countingStore{at: 9 * hour, up: 9 * hour, last: 60}, lacks: true, made: 7 * hour,
			reason: "The store has not counted 2 buckets yet, photos among them.", since: 7 * hour, log: "has not counted a bucket"},
		{name: "not counted since the store started", store: countingStore{at: 9 * hour, up: 2 * hour, last: 60}, lacks: true, made: 60,
			reason: "The store has not counted 2 buckets yet, photos among them.", since: 7 * hour, log: "has not counted a bucket"},
		{name: "a new bucket", store: countingStore{at: 9 * hour, up: 9 * hour, last: 60}, lacks: true, made: 8*hour + 60},
		{name: "a store that has just started", store: countingStore{at: 9 * hour, up: hour, last: 60}, lacks: true, made: 60},
		{name: "a store that does not say its start", store: countingStore{at: 9 * hour, last: 60, info: refuses(http.StatusForbidden)}, lacks: true, made: 60, log: "lacks a date or uptime"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var logged bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })
			c.store.zero = 1_700_000_000
			lists, leave := 0, func() {}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch path := strings.TrimPrefix(r.URL.Path, "/rustfs/admin/v3/"); {
				case c.fails != "" && strings.TrimPrefix(r.URL.RequestURI(), "/rustfs/admin/v3/") == c.fails:
					w.WriteHeader(http.StatusInternalServerError)
				case path == "datausageinfo" && c.gone:
					leave()
					<-r.Context().Done()
				case r.URL.Path == "/":
					lists++
					_, _ = io.WriteString(w, `<ListAllMyBucketsResult><Buckets>`)
					for _, name := range []string{"photos", "videos"} {
						_, _ = fmt.Fprintf(w, `<Bucket><Name>%s</Name><CreationDate>%s</CreationDate></Bucket>`, name, time.Unix(c.store.zero+c.made, 0).UTC().Format(time.RFC3339))
					}
					_, _ = io.WriteString(w, `</Buckets></ListAllMyBucketsResult>`)
				case path == "info-canned-policy" && r.URL.Query().Get("name") == "pc-p2":
					_, _ = io.WriteString(w, `{"policy":{"Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::videos"]}]}}`)
				case path == "datausageinfo" && c.lacks:
					w.Header().Set("Date", time.Unix(c.store.zero+c.store.at, 0).UTC().Format(http.TimeFormat))
					_, _ = io.WriteString(w, `{"buckets_usage":{"old":{"size":5,"objects_count":1,"usage_value_state":"carried"}}}`)
				case path == "datausageinfo" && !c.store.down: // photos and videos
					rec := httptest.NewRecorder()
					c.store.ServeHTTP(rec, r)
					_, entry, _ := strings.Cut(rec.Body.String(), `"buckets_usage":{"photos":`)
					_, _ = io.WriteString(w, strings.TrimSuffix(rec.Body.String(), "}}")+`,"videos":`+strings.TrimSuffix(entry, "}}")+"}}")
				default:
					c.store.ServeHTTP(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			cfg := ObjectStoreConfig{S3Endpoint: srv.URL, Region: "us-east-1", AdminAccessKey: "AK", AdminSecretKey: "SK"}
			for run := 1; run <= 2; run++ {
				logged.Reset()
				lists = 0
				ctx, cancel := context.WithCancel(WithRustFSUsage(t.Context()))
				leave = cancel
				for _, uid := range []string{"pc-p1", "pc-p2"} {
					cfg.RGWUID = uid
					cc, err := NewRustFS(t.Context(), cfg)
					if err != nil {
						t.Fatal(err)
					}
					unlisted := strings.HasSuffix(c.fails, "name="+uid)
					if rows, err := cc.ListBuckets(ctx); !c.gone && ((err != nil) != unlisted || (len(rows) != 1) != unlisted) {
						t.Fatalf("%v %v", rows, err)
					}
				}
				cancel()
				want := 0
				if c.log != "" {
					want = 1
				}
				if got := strings.Count(logged.String(), "level=WARN"); got != want || !strings.Contains(logged.String(), c.log) || lists > 1 {
					t.Errorf("run %d: %d lines, want %d with %q, %d lists of the buckets: %s", run, got, want, c.log, lists, logged.String())
				}
				reason, since, asked := RustFSUnmeasured(ctx, cfg)
				if at := since.Unix() - c.store.zero; !asked || reason != c.reason || (c.since != 0) != !since.IsZero() || c.since != 0 && at != c.since {
					t.Errorf("run %d: %q since %v", run, reason, since)
				}
			}
			if reason, _, asked := RustFSUnmeasured(WithRustFSUsage(t.Context()), cfg); reason != "" || asked {
				t.Errorf("a sync that did not ask the store: %q, asked %v", reason, asked)
			}
		})
	}
}

// The size on the row, and on the bill, over a store's restart. Every case runs with the store's clock right and wrong.
func TestRustFSUsageOverARestart(t *testing.T) {
	const gb, day = 1 << 30, 24 * 60 * 60
	type sync struct {
		name       string
		store      countingStore
		size, bill int64
	}
	for _, c := range []struct {
		name  string
		row   map[string]any // nil = the portal has not seen the bucket
		syncs []sync
	}{
		{"emptied before the restart", map[string]any{}, []sync{
			{"counted", countingStore{at: 900, up: 900, size: 20 * gb, counted: 60, last: 60}, 20 * gb, 20},
			{"emptied", countingStore{at: 1800, up: 1800, last: 60}, 0, 0},
			{"restarted this second", countingStore{at: 2700, up: 0, size: 20 * gb, counted: 60, last: 60}, 0, 0},
			{"restarted", countingStore{at: 2760, up: 60, size: 20 * gb, counted: 60, last: 60}, 0, 0},
			{"a small upload", countingStore{at: 2800, up: 100, size: 20*gb + 10, last: 60}, 0, 0},
			{"a count ended, and the size is corrected with the next one", countingStore{at: 3600, up: 900, size: 20*gb + 10, last: 3590}, 0, 0},
			{"counted again", countingStore{at: 4500, up: 1800, size: 10, counted: 3650, last: 3650}, 10, 1},
			{"filled", countingStore{at: 5400, up: 2700, size: 5 * gb, last: 3650}, 5 * gb, 5},
			{"emptied again", countingStore{at: 6300, up: 3600, last: 3650}, 0, 0},
			{"a count ended that found it full", countingStore{at: 7200, up: 4500, walk: 5 * gb, walked: 6200, last: 7000}, 0, 0},
		}},
		{"filled before the restart", map[string]any{}, []sync{
			{"empty", countingStore{at: 900, up: 900, counted: 60, last: 60}, 0, 0},
			{"filled", countingStore{at: 1800, up: 1800, size: 7 * gb, last: 60}, 7 * gb, 7},
			{"restarted", countingStore{at: 2760, up: 60, counted: 60, last: 60}, 7 * gb, 7},
			{"one more", countingStore{at: 3600, up: 900, size: gb, last: 60}, 7 * gb, 7},
			{"counted again", countingStore{at: 4500, up: 1800, size: 8 * gb, counted: 4400, last: 4400}, 8 * gb, 8},
		}},
		{"written to all the time", map[string]any{}, []sync{
			{"counted", countingStore{at: 900, up: 900, size: 20 * gb, counted: 60, last: 60}, 20 * gb, 20},
			{"emptied and written to", countingStore{at: 1800, up: 1800, size: gb, last: 60}, gb, 1},
			{"restarted", countingStore{at: 2760, up: 60, size: 20*gb + 10, last: 60}, gb, 1},
			{"changed while it was counted", countingStore{at: 4500, up: 1800, size: 21 * gb, walk: 2 * gb, walked: 4400, last: 4410}, 2 * gb, 2},
			{"two days on, not in the last count", countingStore{at: 2700 + 2*day, up: 2 * day, size: 22 * gb, last: 2 * day}, 2 * gb, 2},
			{"in the next one", countingStore{at: 3600 + 2*day, up: 900 + 2*day, size: 23 * gb, walk: 4 * gb, walked: 3000 + 2*day, last: 3100 + 2*day}, 4 * gb, 4},
			{"restarted again, with what that count found", countingStore{at: 4560 + 2*day, up: 60, size: 20 * gb, walk: 3 * gb, walked: 3000 + 2*day, last: 3100 + 2*day}, 4 * gb, 4},
		}},
		{"the store cannot count", map[string]any{}, []sync{
			{"counted once", countingStore{at: 900, up: 900, size: 20 * gb, counted: 60, last: 60}, 20 * gb, 20},
			{"emptied", countingStore{at: 1800, up: 1800, last: 60}, 0, 0},
			{"restarted", countingStore{at: 2700 + day - 1, up: day - 1, size: 20 * gb, counted: 60, last: 60}, 0, 0},
			{"no count in a day: as it says", countingStore{at: 2700 + day, up: day, size: 20 * gb, counted: 60, last: 60}, 20 * gb, 20},
			{"written to", countingStore{at: 3600 + day, up: 900 + day, size: 21 * gb, last: 60}, 21 * gb, 21},
		}},
		{"the store never restarts", map[string]any{}, []sync{
			{"counted", countingStore{at: 900, up: 900, size: 20 * gb, counted: 60, last: 60}, 20 * gb, 20},
			{"emptied", countingStore{at: 1800, up: 1800, last: 60}, 0, 0},
			{"filled", countingStore{at: 2700, up: 2700, size: 5 * gb, last: 60}, 5 * gb, 5},
			{"a count that found it empty", countingStore{at: 9 * day, up: 9 * day, size: 5 * gb, walked: 8 * day, last: 9*day - 60}, 5 * gb, 5},
			{"counted again", countingStore{at: 10 * day, up: 10 * day, size: 5 * gb, counted: 9 * day, last: 9 * day}, 5 * gb, 5},
		}},
		{"the portal was updated, then the store restarted", map[string]any{"sizeInBytes": 0.0, "objectCount": 0.0}, []sync{
			{"the first read", countingStore{at: 3600, up: 600, size: 20*gb + 10, last: 60}, 0, 0},
			{"two hours on", countingStore{at: 10800, up: 7800, size: 20*gb + 10, last: 60}, 0, 0},
			{"counted", countingStore{at: 11700, up: 8700, size: 10, counted: 11000, last: 11000}, 10, 1},
		}},
		{"a delayed first read after upgrade", map[string]any{"sizeInBytes": 0.0, "objectCount": 0.0}, []sync{
			{"unavailable", countingStore{at: 3500, up: 500, down: true}, 0, 0},
			{"earlier count after 75 minutes", countingStore{at: 7500, up: 4500, size: 20 * gb, counted: 60, last: 60}, 0, 0},
			{"small upload", countingStore{at: 8400, up: 5400, size: 20*gb + 10, last: 60}, 0, 0},
			{"counted again", countingStore{at: 9300, up: 6300, size: 10, counted: 9200, last: 9200}, 10, 1},
		}},
		{"the old portal already saw a deletion", map[string]any{"sizeInBytes": 0.0, "objectCount": 0.0}, []sync{
			{"an older walk on the same run", countingStore{at: 3600, up: 2400, walk: 20 * gb, walked: 1800, last: 2400}, 0, 0},
			{"no count time", countingStore{at: 4200, up: 3000, size: 10}, 10, 1},
		}},
		{"the portal was updated, the store runs on", map[string]any{"sizeInBytes": 1.0 * gb, "objectCount": 1.0}, []sync{
			{"the first read, not counted since the start", countingStore{at: 10000, up: 7200, size: 5 * gb, walk: gb, walked: 9000, last: 9100}, 5 * gb, 5},
			{"restarted", countingStore{at: 10900, up: 100, size: 20 * gb, last: 60}, 5 * gb, 5},
		}},
		{"the store does not answer once", map[string]any{}, []sync{
			{"counted", countingStore{at: 900, up: 900, size: 20 * gb, counted: 60, last: 60}, 20 * gb, 20},
			{"no answer", countingStore{at: 1800, up: 1800, down: true}, 20 * gb, 20},
			{"emptied", countingStore{at: 2700, up: 2700, last: 60}, 0, 0},
		}},
		{"restarted in the second of the count", map[string]any{}, []sync{
			{"counted", countingStore{at: 60, up: 50, size: 20 * gb, counted: 60, last: 60}, 20 * gb, 20},
			{"emptied at once", countingStore{at: 60, up: 50, last: 60}, 0, 0},
			{"restarted at once, and a small upload", countingStore{at: 61, up: 1, size: 20*gb + 10, last: 60}, 0, 0},
		}},
		{"a bucket the portal has not seen", nil, []sync{
			{"as the store says", countingStore{at: 3600, up: 600, size: 20 * gb, counted: 60, last: 60}, 20 * gb, 20},
			{"counted", countingStore{at: 4500, up: 1500, size: 3 * gb, counted: 4400, last: 4400}, 3 * gb, 3},
		}},
	} {
		for clock, wrong := range map[string]int64{"right": 0, "a year behind": -365 * day, "a year ahead": 365 * day} {
			var store countingStore
			cc, row := rustfsClient(t, &store), c.row
			zero := time.Now().Unix() + wrong
			var counted any
			for _, s := range c.syncs {
				store = s.store
				store.zero = zero
				got, bill := syncPhotos(t, cc, row)
				if store.counted > 0 {
					counted = float64(zero + store.counted)
				}
				if got["usageCountedAt"] != counted {
					t.Errorf("%s, %s: count time %v, want %v", c.name, s.name, got["usageCountedAt"], counted)
				}
				if got["sizeInBytes"] != float64(s.size) || got["objectCount"] != float64(s.size/10) || bill != float64(s.bill) {
					t.Errorf("%s, %s, clock %s: %v bytes, %v objects, %v GB billed, want %d bytes and %d GB", c.name, s.name, clock,
						got["sizeInBytes"], got["objectCount"], bill, s.size, s.bill)
				}
				row = got
			}
		}
	}
}

// The date of creation is not a count. Only a certification from the store sets the time.
func TestRustFSUsageOfANewBucket(t *testing.T) {
	const gb = 1 << 30
	store := countingStore{zero: 1_000_000_000, at: 1000, up: 100, last: 60}
	cc := rustfsClient(t, &store)
	row, err := cc.CreateBucket(t.Context(), CreateBucketOpts{Name: "photos"})
	if err != nil {
		t.Fatal(err)
	}
	if row["usageCountedAt"] != nil {
		t.Errorf("creation recorded as a count: %v", row)
	}
	store.at, store.up, store.size, store.last = 1060, 160, 5*gb, 1050
	if row, _ = syncPhotos(t, cc, row); row["sizeInBytes"] != 5.0*gb || row["usageCountedAt"] != nil {
		t.Errorf("filled: %v", row)
	}
	store.at, store.up, store.size = 1960, 60, 10
	if row, _ = syncPhotos(t, cc, row); row["sizeInBytes"] != 5.0*gb {
		t.Errorf("the store restarted: %v", row)
	}
}

// Without the time of the store's start its figures are used as before, and while that cannot be read the last size stays.
func TestRustFSUsageWithoutTheStart(t *testing.T) {
	const gb = 1 << 30
	if rustfsInfoWait != 3*time.Second {
		t.Errorf("/info timeout = %v, want 3s", rustfsInfoWait)
	}
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	body := func(s string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, s) }
	}
	for _, c := range []struct {
		name string
		info http.HandlerFunc
		want int64
	}{
		{"no such path", status(http.StatusNotFound), 20 * gb},
		{"refused", status(http.StatusForbidden), 20 * gb},
		{"too many requests", status(http.StatusTooManyRequests), gb},
		{"no servers", body(`{"info":{}}`), 20 * gb},
		{"one of its servers restarted", body(`{"info":{"servers":[{"state":"online","uptime":86400},{"state":"online","uptime":600}]}}`), gb},
		{"one just started", body(`{"info":{"servers":[{"state":"online","uptime":3600},{"state":"online","uptime":0}]}}`), gb},
		{"offline does not count", body(`{"info":{"servers":[{"state":"online","uptime":3500},{"state":"offline","uptime":0}]}}`), 20 * gb},
		{"only offline", body(`{"info":{"servers":[{"state":"offline","uptime":0}]}}`), 20 * gb},
		{"uptime missing", body(`{"info":{"servers":[{"state":"online"}]}}`), 20 * gb},
		{"uptime unavailable", body(`{"info":{"servers":[{"state":"online","uptime":"unknown"}]}}`), 20 * gb},
		{"uptime negative", body(`{"info":{"servers":[{"state":"online","uptime":-1}]}}`), 20 * gb},
		{"one missing", body(`{"info":{"servers":[{"state":"online","uptime":600},{"state":"online"}]}}`), 20 * gb},
		{"no date", func(w http.ResponseWriter, r *http.Request) {
			w.Header()["Date"] = nil
			body(`{"info":{"servers":[{"state":"online","uptime":600}]}}`)(w, r)
		}, 20 * gb},
		{"bad date", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Date", "invalid")
			body(`{"info":{"servers":[{"state":"online","uptime":600}]}}`)(w, r)
		}, 20 * gb},
		{"busy", status(http.StatusServiceUnavailable), gb},
		{"cut off", body(`{"info":{"servers":[{"upt`), gb},
		{"slow", func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				_, _ = io.WriteString(w, `{"info":{}}`)
			}
		}, gb},
	} {
		cc := rustfsClient(t, &countingStore{at: 3600, up: 600, size: 20 * gb, last: 60, info: c.info})
		row, _ := syncPhotos(t, cc, map[string]any{"sizeInBytes": 1.0 * gb, "objectCount": 1.0, "usageCountedAt": 900.0})
		if row["sizeInBytes"] != float64(c.want) {
			t.Errorf("%s: %v bytes, want %d", c.name, row["sizeInBytes"], c.want)
		}
	}
}

func TestRustFSQuotaWhileSizeIsHeld(t *testing.T) {
	const gb = 1 << 30
	for _, c := range []struct {
		name, answer string
		wantQuota    float64
	}{
		{"removed", `{"quota":null}`, 1},
		{"changed", `{"quota":2147483648}`, 2},
		{"unavailable", "", 100},
	} {
		store := countingStore{at: 3600, up: 600, size: 20 * gb, counted: 60, last: 60}
		cc := rustfsClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/quota/photos") {
				_, _ = io.WriteString(w, c.answer)
				return
			}
			store.ServeHTTP(w, r)
		}))
		row, size := syncPhotos(t, cc, map[string]any{"sizeInBytes": 1.0 * gb, "objectCount": 1.0, "quotaBytes": 100.0 * gb})
		bill, err := billingresource.NewBucketProvider().GetBillingInformation(t.Context(), billingapi.BillingContext{}, &cloud.CloudResource{Data: row})
		if err != nil {
			t.Fatal(err)
		}
		if size != 1 || bill[0].Values["quota_gb"] != c.wantQuota || row["quotaUnknown"] != nil {
			t.Errorf("%s: usage %v, row %v", c.name, bill[0].Values, row)
		}
		if c.wantQuota == 100 {
			if len(bill[0].Past) != 0 {
				t.Errorf("a failed quota read changed the bill: %v", bill[0].Past)
			}
		} else if len(bill[0].Past) != 1 || bill[0].Past[0].Values["quota_gb"] != 100.0 {
			t.Errorf("%s: lost the old quota: %v", c.name, bill[0].Past)
		}
	}
}

// A store that does not say where its figures are from (RustFS 1.0.4) is read as before, with one request, whatever the
// form of the times in its answer.
func TestRustFSUsageOfAnOlderStore(t *testing.T) {
	cc := rustfsClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch path := strings.TrimPrefix(r.URL.Path, "/rustfs/admin/v3/"); path {
		case "info-canned-policy":
			_, _ = io.WriteString(w, `{"policy":{"Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::photos"]}]}}`)
		case "datausageinfo":
			_, _ = io.WriteString(w, `{"last_update":"2026-12-01T00:00:00Z","buckets_usage":{"photos":{"size":70,"objects_count":7}}}`)
		case "quota/photos":
			_, _ = io.WriteString(w, `{"quota":null}`)
		default:
			t.Errorf("asked for %s", r.URL.Path)
		}
	}))
	row, _ := syncPhotos(t, cc, map[string]any{"sizeInBytes": 5.0})
	if _, ok := row["usageCountedAt"]; row["sizeInBytes"] != 70.0 || row["objectCount"] != 7.0 || ok {
		t.Errorf("%v", row)
	}
}

func TestRustFSBucketQuotaBeforeGrant(t *testing.T) {
	var policy struct{ Statement []rustfsPolicyStmt }
	policy.Statement = []rustfsPolicyStmt{}
	var exists, nonempty bool
	creates, quotas, grants := 0, 0, 0
	cc := rustfsClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch path := strings.TrimPrefix(req.URL.Path, rustfsAdminPath+"/"); {
		case path == "info-canned-policy":
			_ = json.NewEncoder(w).Encode(map[string]any{"policy": policy})
		case path == "list-canned-policies":
			_ = json.NewEncoder(w).Encode(map[string]any{"pc-p1": policy})
		case path == "add-canned-policy":
			if err := json.NewDecoder(req.Body).Decode(&policy); err != nil {
				t.Error(err)
			}
			if slices.Contains(policyBuckets(policy.Statement), "photos") {
				grants++
				if quotas != 2 {
					t.Error("project access before quota")
				}
			}
		case path == "set-user-or-group-policy":
		case path == "quota/photos" && req.Method == http.MethodPut:
			quotas++
			if quotas == 1 {
				w.WriteHeader(http.StatusForbidden)
			}
		case req.Method == http.MethodHead:
			if !exists {
				w.WriteHeader(http.StatusNotFound)
			}
		case req.Method == http.MethodPut && path == "/photos":
			creates++
			exists = true
		case req.URL.Query().Has("versions"):
			if nonempty {
				_, _ = io.WriteString(w, `<ListVersionsResult><Version><Key>data</Key></Version></ListVersionsResult>`)
			} else {
				_, _ = io.WriteString(w, `<ListVersionsResult/>`)
			}
		case req.URL.Query().Has("object-lock"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>ObjectLockConfigurationNotFoundError</Code></Error>`)
		default:
			t.Errorf("unexpected %s %s", req.Method, path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	r := cc.objectBackend.(*rustfsBackend)
	r.quotaBytes = 1000
	o := CreateBucketOpts{Name: "photos"}
	if _, err := cc.CreateBucket(t.Context(), o); err == nil || grants != 0 || !exists {
		t.Fatalf("quota refusal: %v, %d grants, exists %t", err, grants, exists)
	}
	nonempty = true
	if _, err := cc.CreateBucket(t.Context(), o); !errors.Is(err, ErrBucketNameTaken) || grants != 0 {
		t.Fatalf("bucket with unexpected data: %v, %d grants", err, grants)
	}
	nonempty = false
	if _, err := cc.CreateBucket(t.Context(), o); err != nil || creates != 1 || grants != 1 || len(policyNames(policy.Statement, "Deny")) != 0 {
		t.Fatalf("takeover: %v, %d creates, %d grants, %+v", err, creates, grants, policy)
	}
}

// A create that was cut off leaves its bucket named by the reservation in the project's policy only. The purge deletes
// it when it is empty and nobody else's, and otherwise keeps the reservation, so that the next purge finds it.
func TestRustFSPurgeEndsAnInterruptedCreate(t *testing.T) {
	const version = `<Version><Key>data</Key></Version>`
	for _, c := range []struct {
		name            string
		head            int
		content         string
		claimed, delete bool // by another project; the bucket goes
		done            bool
	}{
		{name: "empty", head: http.StatusOK, delete: true, done: true},
		{name: "never made", head: http.StatusNotFound, done: true},
		{name: "holds an object", head: http.StatusOK, content: version},
		{name: "holds a delete marker", head: http.StatusOK, content: `<DeleteMarker><Key>data</Key></DeleteMarker>`},
		{name: "another project's", head: http.StatusOK, claimed: true},
		{name: "cannot be asked", head: http.StatusForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			var deleted, userGone, policyGone bool
			cc := rustfsClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch path := strings.TrimPrefix(req.URL.Path, rustfsAdminPath+"/"); {
				case path == "info-canned-policy":
					_ = json.NewEncoder(w).Encode(map[string]any{"policy": projectPolicyDoc(nil, "photos")})
				case path == "list-canned-policies":
					all := map[string]any{"pc-p1": projectPolicyDoc(nil, "photos")}
					if c.claimed {
						all["pc-p2"] = projectPolicyDoc([]string{"photos"})
					}
					_ = json.NewEncoder(w).Encode(all)
				case path == "remove-user":
					userGone = true
				case path == "remove-canned-policy":
					policyGone = true
				case req.Method == http.MethodHead:
					w.WriteHeader(c.head)
				case req.URL.Query().Has("versions"):
					_, _ = io.WriteString(w, `<ListVersionsResult>`+c.content+`</ListVersionsResult>`)
				case req.Method == http.MethodDelete && path == "/photos":
					if req.Header.Get("x-rustfs-force-delete") != "" {
						t.Error("deleted by force")
					}
					deleted = true
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected %s %s", req.Method, path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			err := cc.PurgeProjectUser(t.Context())
			if (err == nil) != c.done || deleted != c.delete || userGone != c.done || policyGone != c.done {
				t.Fatalf("purge: %v, bucket deleted %t, user %t, policy %t", err, deleted, userGone, policyGone)
			}
		})
	}
}

// A bucket deleted past the portal leaves its name in the project's policy. Created again it is in there once.
func TestRustFSCreateBucketWithItsNameStillInThePolicy(t *testing.T) {
	policy := `{"Statement":[{"Effect":"Deny","Action":["s3:CreateBucket"],"Resource":["arn:aws:s3:::*"]},{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::photos","arn:aws:s3:::other"]}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/info-canned-policy"):
			_, _ = io.WriteString(w, `{"policy":`+policy+`}`)
		case strings.HasSuffix(r.URL.Path, "/list-canned-policies"):
			_, _ = io.WriteString(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/add-canned-policy"):
			body, _ := io.ReadAll(r.Body)
			policy = string(body)
		}
	}))
	defer srv.Close()
	cc, err := NewRustFS(context.Background(), ObjectStoreConfig{S3Endpoint: srv.URL, Region: "us-east-1", AdminAccessKey: "AK", AdminSecretKey: "SK", RGWUID: "pc-p1"})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := cc.CreateBucket(context.Background(), CreateBucketOpts{Name: "photos", ObjectLockEnabled: true}); err != nil || data["objectLockEnabled"] != true {
		t.Fatalf("object lock on create: %v, %v", data, err)
	}
	if n := strings.Count(policy, `"arn:aws:s3:::photos"`); n != 1 || !strings.Contains(policy, `"arn:aws:s3:::other"`) {
		t.Errorf("photos is %d times in the policy, want once and other kept: %s", n, policy)
	}
}

// A bucket create after the store was installed again: the store does not know the project's S3 user, so the policy
// attach fails before bucket creation. Only the missing user error is ErrStoreUserMissing.
func TestRustFSCreateBucketWithoutTheProjectUser(t *testing.T) {
	for _, c := range []struct {
		name    string
		code    int
		body    string
		missing bool
	}{
		{"the store does not know the user", http.StatusBadRequest, `<Error><Code>InvalidArgument</Code><Message>user not found</Message></Error>`, true},
		{"plain answer", http.StatusBadRequest, "InvalidArgument user not found", true},
		{"json answer", http.StatusBadRequest, `{"Code":"InvalidArgument","Message":"user not found"}`, true},
		{"a longer message", http.StatusBadRequest, "InvalidArgument user not found in cache", false},
		{"another InvalidArgument", http.StatusBadRequest, `<Error><Code>InvalidArgument</Code><Message>policy not found</Message></Error>`, false},
		{"access denied", http.StatusForbidden, `<Error><Code>AccessDenied</Code><Message>user not found</Message></Error>`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var bucket, deleted bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/info-canned-policy"):
					_, _ = io.WriteString(w, `{"policy":{"Statement":[{"Effect":"Deny","Action":["s3:CreateBucket"],"Resource":["arn:aws:s3:::*"]}]}}`)
				case strings.HasSuffix(r.URL.Path, "/list-canned-policies"):
					_, _ = io.WriteString(w, `{}`)
				case strings.HasSuffix(r.URL.Path, "/add-canned-policy"):
					w.WriteHeader(http.StatusOK)
				case strings.HasSuffix(r.URL.Path, "/set-user-or-group-policy"):
					http.Error(w, c.body, c.code)
				case r.Method == http.MethodHead:
					w.WriteHeader(http.StatusNotFound)
				case r.Method == http.MethodPut:
					bucket = true
				case r.Method == http.MethodDelete:
					bucket, deleted = false, true
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			cc, err := NewRustFS(context.Background(), ObjectStoreConfig{S3Endpoint: srv.URL, Region: "us-east-1", AdminAccessKey: "AK", AdminSecretKey: "SK", RGWUID: "pc-p1"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = cc.CreateBucket(context.Background(), CreateBucketOpts{Name: "photos"})
			if err == nil {
				t.Fatal("the create succeeded")
			}
			if errors.Is(err, ErrStoreUserMissing) != c.missing {
				t.Fatalf("ErrStoreUserMissing = %t, want %t: %v", errors.Is(err, ErrStoreUserMissing), c.missing, err)
			}
			if bucket || deleted {
				t.Fatalf("bucket changed before policy attach: made=%t deleted=%t", bucket, deleted)
			}
		})
	}
}

// fakeAdmin proves EnsureInternalBucket's calls: an admin endpoint (path prefix /rustfs/admin/v3/) plus the S3
// bucket calls HeadBucket/CreateBucket/PutBucketVersioning on the same server.
type fakeAdmin struct {
	mu          sync.Mutex
	auth        []string
	calls       []string
	createCode  int // status override for PUT /<bucket> create
	userKnown   bool
	bucketKnown bool
	addUsers    int
}

func (f *fakeAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	body, _ := io.ReadAll(r.Body)
	f.calls = append(f.calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	if strings.HasPrefix(r.URL.Path, "/rustfs/admin/v3/") {
		switch r.URL.Path {
		case "/rustfs/admin/v3/user-info":
			if !f.userKnown {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte("no such user"))
				return
			}
			_, _ = w.Write([]byte(`{"accessKey":"u","status":"enabled"}`))
		case "/rustfs/admin/v3/add-user":
			f.addUsers++
			f.userKnown = true
			if !strings.Contains(string(body), `"secretKey"`) || !strings.Contains(string(body), `"enabled"`) {
				t := "bad add-user body: " + string(body)
				http.Error(w, t, http.StatusBadRequest)
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
		return
	}
	switch {
	case r.Method == http.MethodHead:
		if f.bucketKnown {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodPut && strings.Contains(r.URL.RawQuery, "versioning"):
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPut:
		if f.createCode != 0 {
			http.Error(w, "fail", f.createCode)
			return
		}
		f.bucketKnown = true
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestEnsureInternalBucket(t *testing.T) {
	fa := &fakeAdmin{}
	srv := httptest.NewServer(fa)
	defer srv.Close()
	cfg := ObjectStoreConfig{AdminURL: srv.URL, Region: "us-east-1", AdminAccessKey: "AK", AdminSecretKey: "SK"}
	policy := map[string]any{"Version": "2012-10-17", "Statement": []any{}}
	if known, err := InternalUserExists(context.Background(), cfg, "cnpg-backup"); known || err != nil {
		t.Fatal("unknown user found", err)
	}
	if err := EnsureInternalBucket(context.Background(), cfg, "cnpg-backups", "cnpg-backup", "SK1", policy); err != nil {
		t.Fatal(err)
	}
	if known, err := InternalUserExists(context.Background(), cfg, "cnpg-backup"); !known || err != nil {
		t.Fatal("known user not found", err)
	}
	if len(fa.auth) == 0 {
		t.Fatal("no requests")
	}
	for _, a := range fa.auth {
		if !strings.HasPrefix(a, "AWS4-HMAC-SHA256 ") {
			t.Errorf("unsigned request: %q", a)
		}
	}
	for _, want := range []string{"HEAD /cnpg-backups", "PUT /cnpg-backups", "versioning", "add-user", "add-canned-policy", "set-user-or-group-policy"} {
		found := false
		for _, c := range fa.calls {
			if strings.Contains(c, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("missing %q in %v", want, fa.calls)
		}
	}
	if fa.addUsers != 1 {
		t.Fatalf("add-user calls = %d", fa.addUsers)
	}
	// Second call: user exists, add-user is skipped; bucket exists, create is skipped; versioning re-enabled.
	before := len(fa.calls)
	if err := EnsureInternalBucket(context.Background(), cfg, "cnpg-backups", "cnpg-backup", "SK2", policy); err != nil {
		t.Fatal(err)
	}
	if fa.addUsers != 1 {
		t.Fatalf("second run rotated the user secret: add-user calls = %d", fa.addUsers)
	}
	if len(fa.calls)-before == 0 {
		t.Fatal("second run made no calls")
	}
	for _, c := range fa.calls[before:] {
		if strings.Contains(c, "PUT /cnpg-backups") && !strings.Contains(c, "versioning") {
			t.Errorf("second run recreated the bucket: %v", fa.calls[before:])
		}
	}
	// A failed CreateBucket returns an error, never swallowed.
	fail := &fakeAdmin{createCode: http.StatusInternalServerError}
	srv2 := httptest.NewServer(fail)
	defer srv2.Close()
	if err := EnsureInternalBucket(context.Background(), ObjectStoreConfig{AdminURL: srv2.URL, AdminAccessKey: "AK", AdminSecretKey: "SK"},
		"cnpg-backups", "cnpg-backup", "SK", policy); err == nil {
		t.Fatal("a 500 on CreateBucket was swallowed")
	}
	// A 500 on the user read is returned, not treated as an absent user.
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/user-info"):
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv3.Close()
	if err := EnsureInternalBucket(context.Background(), ObjectStoreConfig{AdminURL: srv3.URL, AdminAccessKey: "AK", AdminSecretKey: "SK"},
		"cnpg-backups", "cnpg-backup", "SK", policy); err == nil {
		t.Fatal("a 500 on the user read was swallowed")
	}
	if known, err := InternalUserExists(context.Background(), ObjectStoreConfig{AdminURL: srv3.URL, AdminAccessKey: "AK", AdminSecretKey: "SK"}, "cnpg-backup"); known || err == nil {
		t.Fatal("a 500 on the user read counts as a free name")
	}
	// Invalid input is refused before any request.
	if err := EnsureInternalBucket(context.Background(), cfg, "bad bucket", "u", "s", policy); err == nil {
		t.Fatal("bad bucket name accepted")
	}
}

// The CA bundle replaces the system roots: a server certificate signed by a private CA is trusted only when its
// CA is in CABundle, and a malformed bundle is refused before any request.
func TestCABundleVerifiesGatewayCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/list-canned-policies") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_, _ = w.Write([]byte(`<ListAllMyBucketsResult><Buckets/></ListAllMyBucketsResult>`))
	}))
	defer srv.Close()
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	bad := ObjectStoreConfig{S3Endpoint: srv.URL, AdminURL: srv.URL, AdminAccessKey: "AK", AdminSecretKey: "SK"}
	if err := CheckRustFS(context.Background(), bad); err == nil {
		t.Fatal("an untrusted private CA was accepted without a bundle")
	}
	good := bad
	good.CABundle = caPEM
	if err := CheckRustFS(context.Background(), good); err != nil {
		t.Fatalf("CA bundle not trusted: %v", err)
	}
	broken := bad
	broken.CABundle = "not a pem"
	if err := CheckRustFS(context.Background(), broken); err == nil {
		t.Fatal("a malformed CA bundle was accepted")
	}
	if err := EnsureInternalBucket(context.Background(), broken, "b", "u", "s", map[string]any{}); err == nil {
		t.Fatal("malformed CA bundle reached the admin calls")
	}
}

// BackupProjectBucket names one bucket per project from the configured base name: "<base>-<projectId>". With the
// default base that is 37 characters, a valid S3 bucket name; distinct projects never share one.
func TestBackupProjectBucket(t *testing.T) {
	got := BackupProjectBucket("cnpg-backups", "665f0123456789abcdef0123")
	if got != "cnpg-backups-665f0123456789abcdef0123" || len(got) != 37 || !ValidBucketName(got) {
		t.Fatalf("bucket = %q", got)
	}
	if BackupProjectBucket("cnpg-backups", "p1") == BackupProjectBucket("cnpg-backups", "p2") {
		t.Fatal("two projects share a bucket")
	}
	for _, bad := range []string{"", "a", "A", "ab", "-a", "a-", "a..b", "10.0.0.1", "a_b", "x/y"} {
		if ValidBucketName(bad) {
			t.Errorf("ValidBucketName(%q) = true", bad)
		}
	}
	for _, ok := range []string{"cnpg-backups-p1", "abc", "a.b-c", "cnpg-backups-665f0123456789abcdef0123"} {
		if !ValidBucketName(ok) {
			t.Errorf("ValidBucketName(%q) = false", ok)
		}
	}
	if BackupProjectUser("p1") == BackupProjectUser("p2") || !strings.HasPrefix(BackupProjectUser("p1"), "cnpg-backup-") {
		t.Fatalf("project users not distinct: %q %q", BackupProjectUser("p1"), BackupProjectUser("p2"))
	}
}

// ProjectBackupPolicy is the exact canned policy of one project's backup user: the project's own bucket gets what
// barman-cloud needs with NO prefix condition on ListBucket (RustFS 1.0.7 authorizes HeadBucket as ListBucket and a
// HeadBucket carries no prefix), every other bucket is unreachable, and bucket create/delete plus bucket-config
// writes are denied everywhere. No action outside RustFS 1.0.7's action list is named (the admin API refuses
// unknown ones).
func TestProjectBackupPolicyExact(t *testing.T) {
	raw, err := json.Marshal(ProjectBackupPolicy("cnpg-backups", "p1"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Version   string `json:"Version"`
		Statement []struct {
			Effect    string   `json:"Effect"`
			Action    []string `json:"Action"`
			Resource  []string `json:"Resource"`
			Condition any      `json:"Condition"`
		} `json:"Statement"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != "2012-10-17" || len(doc.Statement) != 3 {
		t.Fatalf("policy = %s", raw)
	}
	deny, bucket, object := doc.Statement[0], doc.Statement[1], doc.Statement[2]
	if deny.Effect != "Deny" || strings.Join(deny.Resource, ",") != "arn:aws:s3:::*" {
		t.Fatalf("deny = %+v", deny)
	}
	for _, a := range []string{"s3:CreateBucket", "s3:DeleteBucket", "s3:PutBucketPolicy", "s3:DeleteBucketPolicy", "s3:PutBucketVersioning", "s3:PutBucketObjectLockConfiguration", "s3:PutBucketLifecycle", "s3:PutBucketAcl"} {
		if !slices.Contains(deny.Action, a) {
			t.Errorf("deny lacks %s", a)
		}
	}
	if bucket.Effect != "Allow" || strings.Join(bucket.Resource, ",") != "arn:aws:s3:::cnpg-backups-p1" || bucket.Condition != nil {
		t.Fatalf("bucket statement = %+v", bucket)
	}
	for _, a := range []string{"s3:ListBucket", "s3:GetBucketLocation", "s3:ListBucketMultipartUploads", "s3:ListBucketVersions"} {
		if !slices.Contains(bucket.Action, a) {
			t.Errorf("bucket statement lacks %s", a)
		}
	}
	if object.Effect != "Allow" || strings.Join(object.Resource, ",") != "arn:aws:s3:::cnpg-backups-p1/*" {
		t.Fatalf("object statement = %+v", object)
	}
	for _, a := range []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts"} {
		if !slices.Contains(object.Action, a) {
			t.Errorf("object statement lacks %s", a)
		}
	}
	// No wildcard action and no access to another project's bucket or the old prefix shape.
	blob := string(raw)
	for _, bad := range []string{`"s3:*"`, `"projects/`, `projects/p1`, "cnpg-backups-p2", "cnpg-backups/*", "p12"} {
		if strings.Contains(blob, bad) {
			t.Errorf("policy grants %s: %s", bad, blob)
		}
	}
	// Every action named is one RustFS 1.0.7's policy parser accepts (crates/policy/src/policy/action.rs):
	// s3:PutLifecycleConfiguration, the AWS name, is not one of them.
	rustfsActions := map[string]bool{}
	for _, a := range []string{"s3:CreateBucket", "s3:DeleteBucket", "s3:ForceDeleteBucket", "s3:PutBucketPolicy", "s3:DeleteBucketPolicy", "s3:PutBucketVersioning", "s3:PutBucketObjectLockConfiguration", "s3:PutBucketAcl", "s3:PutBucketLifecycle", "s3:DeleteBucketCors", "s3:PutBucketCors", "s3:PutBucketEncryption", "s3:PutBucketTagging", "s3:PutBucketLogging", "s3:PutBucketNotification", "s3:PutBucketPublicAccessBlock", "s3:DeleteBucketPublicAccessBlock", "s3:PutReplicationConfiguration", "s3:ListBucket", "s3:GetBucketLocation", "s3:ListBucketMultipartUploads", "s3:ListBucketVersions", "s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts", "s3:GetObjectAttributes", "s3:GetObjectVersion", "s3:DeleteObjectVersion", "s3:GetObjectVersionAttributes"} {
		rustfsActions[a] = true
	}
	for _, st := range doc.Statement {
		for _, a := range st.Action {
			if !rustfsActions[a] {
				t.Errorf("action %q not in the RustFS 1.0.7 set", a)
			}
		}
	}
}

// EnsureProjectBackupUser creates the PROJECT's bucket when missing, sets the user's secret, and attaches a policy
// named after that project's user only.
func TestEnsureProjectBackupUser(t *testing.T) {
	fa := &fakeAdmin{}
	srv := httptest.NewServer(fa)
	defer srv.Close()
	cfg := ObjectStoreConfig{AdminURL: srv.URL, Region: "us-east-1", AdminAccessKey: "AK", AdminSecretKey: "SK"}
	if err := EnsureProjectBackupUser(context.Background(), cfg, "cnpg-backups", "p1", "S1"); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(fa.calls, "\n")
	if strings.Contains(joined, "lifecycle") { // a store that hangs there would use up the time of the calls that a database needs
		t.Errorf("a create waits for the rules that end old backups:\n%s", joined)
	}
	for _, want := range []string{
		"HEAD /cnpg-backups-p1", "PUT /cnpg-backups-p1?versioning",
		"add-user?accessKey=cnpg-backup-p1&format=json",
		"add-canned-policy?format=json&name=cnpg-backup-p1",
		"set-user-or-group-policy?", "userOrGroup=cnpg-backup-p1",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	if strings.Contains(joined, "HEAD /cnpg-backups?") || strings.Contains(joined, "HEAD /cnpg-backups\n") {
		t.Fatalf("the shared base bucket was touched: %s", joined)
	}
	if err := EnsureProjectBackupUser(context.Background(), cfg, "cnpg-backups", "p2", "S2"); err != nil {
		t.Fatal(err)
	}
	joined = strings.Join(fa.calls, "\n")
	if !strings.Contains(joined, "userOrGroup=cnpg-backup-p2") || !strings.Contains(joined, "HEAD /cnpg-backups-p2") {
		t.Fatal("second project did not get its own user and bucket")
	}
	// Invalid project ids and derived bucket names are refused before any request.
	for _, bad := range []string{"../p1", "", "p1/../x"} {
		if err := EnsureProjectBackupUser(context.Background(), cfg, "cnpg-backups", bad, "S"); err == nil {
			t.Errorf("unsafe project id %q accepted", bad)
		}
	}
	if err := EnsureProjectBackupUser(context.Background(), cfg, "CNPG", "p1", "S"); err == nil {
		t.Fatal("invalid base bucket accepted")
	}
}

// Removing a project's backup user deletes its user and its canned policy; a missing one is not an error.
func TestRemoveBackupUser(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	cfg := ObjectStoreConfig{AdminURL: srv.URL, Region: "us-east-1", AdminAccessKey: "AK", AdminSecretKey: "SK"}
	if err := RemoveBackupUser(context.Background(), cfg, BackupProjectUser("p1")); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(calls, "\n")
	for _, want := range []string{
		"DELETE /rustfs/admin/v3/remove-user?accessKey=cnpg-backup-p1",
		"DELETE /rustfs/admin/v3/remove-canned-policy?",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	if !strings.Contains(joined, "name=cnpg-backup-p1") {
		t.Errorf("policy name missing: %s", joined)
	}
	if err := RemoveBackupUser(context.Background(), cfg, BackupProjectUser("../p1")); err == nil {
		t.Fatal("unsafe project id accepted")
	}
}

// ListProjectBackupFiles follows the pages, and passes on a bucket that is not there and a store that refuses: the
// caller must not take either for "no backups".
func TestListProjectBackupFiles(t *testing.T) {
	const project = "665f0123456789abcdef0001"
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/cnpg-backups-"+project && r.URL.Path != "/cnpg-backups-"+project+"/" || q.Get("prefix") != "proxcloud/pc-d-1/" {
			t.Errorf("listed %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		switch {
		case status == http.StatusNotFound:
			_, _ = w.Write([]byte("<Error><Code>NoSuchBucket</Code></Error>"))
		case status != http.StatusOK:
			_, _ = w.Write([]byte("<Error><Code>AccessDenied</Code></Error>"))
		case q.Get("continuation-token") == "":
			_, _ = w.Write([]byte("<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>n</NextContinuationToken><Contents><Key>a</Key></Contents></ListBucketResult>"))
		default:
			_, _ = w.Write([]byte("<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>b</Key></Contents></ListBucketResult>"))
		}
	}))
	defer srv.Close()
	cfg := ObjectStoreConfig{S3Endpoint: srv.URL, AdminURL: srv.URL, Region: "us-east-1", AdminAccessKey: "root", AdminSecretKey: "fixture"}
	list := func() ([]string, error) {
		return ListProjectBackupFiles(t.Context(), cfg, "cnpg-backups", project, "proxcloud/pc-d-1/")
	}
	if got, err := list(); err != nil || strings.Join(got, " ") != "a b" {
		t.Errorf("two pages: %v, %v", got, err)
	}
	status = http.StatusNotFound
	if got, err := list(); err == nil {
		t.Errorf("a missing bucket read as %v", got)
	}
	status = http.StatusForbidden
	if got, err := list(); err == nil {
		t.Errorf("a refusal read as %v", got)
	}
	if _, err := ListProjectBackupFiles(t.Context(), cfg, "cnpg-backups", project, ""); err == nil {
		t.Error("the whole bucket was listed")
	}
}

// A store behind a private CA gets a transport of its own for each listing, which must not leave its connection open.
func TestListFolderClosesItsConnection(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<ListBucketResult></ListBucketResult>"))
	}))
	var opened, closed atomic.Int32
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			opened.Add(1)
		case http.StateClosed:
			closed.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	cfg := ObjectStoreConfig{S3Endpoint: srv.URL, ProjectAccessKey: "a", ProjectSecretKey: "s", CABundle: ca}
	for range 3 {
		if _, err := ListFolder(t.Context(), cfg, true, "b", "p/"); err != nil {
			t.Fatal(err)
		}
	}
	for end := time.Now().Add(5 * time.Second); closed.Load() < 3 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if opened.Load() != 3 || closed.Load() != 3 {
		t.Errorf("%d connections opened, %d closed", opened.Load(), closed.Load())
	}
}

// A project that was attached to a store of an earlier install is deleted: the store that is there now knows neither its user
// nor its policy. One that fails is asked again.
func TestRustFSPurgeOfAUserTheStoreDoesNotKnow(t *testing.T) {
	status := http.StatusNotFound
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	cc, err := NewRustFS(t.Context(), ObjectStoreConfig{S3Endpoint: srv.URL, Region: "us-east-1", AdminAccessKey: "AK", AdminSecretKey: "SK", RGWUID: "pc-p1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cc.PurgeProjectUser(t.Context()); err != nil {
		t.Fatal(err)
	}
	if status = http.StatusServiceUnavailable; cc.PurgeProjectUser(t.Context()) == nil {
		t.Fatal("a store that fails has purged the user")
	}
}

// RustFS never gives a secret back: after a cut nobody can say which one counts, and the caller is told so. A refusal
// changed nothing.
func TestRustFSRotationThatWasCut(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	cc, err := NewRustFS(t.Context(), ObjectStoreConfig{S3Endpoint: srv.URL, Region: "us-east-1", AdminAccessKey: "AK", AdminSecretKey: "SK", RGWUID: "pc-p1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		status int
		save   error
		unsure bool
	}{
		{"done", http.StatusOK, nil, false},
		{"refused", http.StatusForbidden, nil, false},
		{"no clear answer", http.StatusBadGateway, nil, true},
		{"not kept", http.StatusOK, errors.New("database away"), true},
	} {
		status = c.status
		access, _, err := cc.RotateKey(t.Context(), "pc-p1", func(string, string) error { return c.save })
		if done := c.status == http.StatusOK && c.save == nil; (err == nil) != done || (access != "") != done || errors.Is(err, ErrKeyUnsure) != c.unsure {
			t.Errorf("%s: %q, %v", c.name, access, err)
		}
	}
}

func TestRustFSBucketObjectLockReadback(t *testing.T) {
	for _, tt := range []struct {
		name   string
		owned  bool
		status int
		xml    string
		want   any
		err    error
	}{
		{"enabled", true, http.StatusOK, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`, true, nil},
		{"absent", true, http.StatusNotFound, `<Error><Code>ObjectLockConfigurationNotFoundError</Code></Error>`, false, nil},
		{"empty 200", true, http.StatusOK, `<ObjectLockConfiguration/>`, nil, nil},
		{"missing bucket", true, http.StatusNotFound, `<Error><Code>NoSuchBucket</Code></Error>`, nil, nil},
		{"denied", true, http.StatusForbidden, `<Error><Code>AccessDenied</Code></Error>`, nil, nil},
		{"not owned", false, http.StatusOK, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`, nil, ErrBucketNotOwned},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var lockReads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Query().Has("object-lock"):
					lockReads.Add(1)
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(tt.status)
					_, _ = io.WriteString(w, tt.xml)
				case strings.HasSuffix(r.URL.Path, "/info-canned-policy"):
					if tt.owned {
						_, _ = io.WriteString(w, `{"policy":{"Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::b1"]}]}}`)
					} else {
						_, _ = io.WriteString(w, `{"policy":{"Statement":[{"Effect":"Deny","Action":["s3:CreateBucket"],"Resource":["arn:aws:s3:::*"]}]}}`)
					}
				case strings.HasSuffix(r.URL.Path, "/quota/b1"):
					_, _ = io.WriteString(w, `{"quota":null}`)
				case strings.HasSuffix(r.URL.Path, "/datausageinfo"):
					_, _ = io.WriteString(w, `{"buckets_usage":{"b1":{"size":0,"objects_count":0}}}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			cc, err := NewRustFS(t.Context(), ObjectStoreConfig{
				S3Endpoint: srv.URL, Region: "us-east-1",
				AdminAccessKey: "AK", AdminSecretKey: "SK",
				ProjectAccessKey: "PAK", ProjectSecretKey: "PSK", RGWUID: "pc-p1",
			})
			if err != nil {
				t.Fatal(err)
			}
			b, err := cc.GetBucketDetails(t.Context(), "b1")
			if tt.err != nil {
				if !errors.Is(err, tt.err) || lockReads.Load() != 0 {
					t.Fatalf("got (%v, %v), lockReads=%d; want err %v and 0 lock reads", b, err, lockReads.Load(), tt.err)
				}
				return
			}
			if err != nil || b["objectLockEnabled"] != tt.want || lockReads.Load() != 1 {
				t.Fatalf("got (%v, %v), lockReads=%d; want objectLockEnabled=%v", b, err, lockReads.Load(), tt.want)
			}
		})
	}
}
