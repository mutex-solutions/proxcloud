package peering

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// twoReplicas are two handles on one new database of a real PostgreSQL (TEMPLATEUPDATES_TEST_POSTGRES, which the unit
// test job of CI sets).
func twoReplicas(t *testing.T) (a, b *Repo) {
	t.Helper()
	dsn := os.Getenv("TEMPLATEUPDATES_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set TEMPLATEUPDATES_TEST_POSTGRES to a disposable loopback PostgreSQL DSN")
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		t.Fatal("TEMPLATEUPDATES_TEST_POSTGRES must be an explicit loopback PostgreSQL URL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := "peering_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		admin.Close()
	})
	u.Path = "/" + name
	open := func() *Repo {
		db, err := pgdoc.Connect(ctx, u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close(ctx) })
		r := NewRepo(db)
		must(t, r.Ensure(ctx))
		must(t, r.cloud.Ensure(ctx))
		return r
	}
	return open(), open()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func side(n int, service string) Side {
	return Side{ProjectID: fmt.Sprintf("p%d", n), ServiceID: service, NetworkID: fmt.Sprintf("net%02d", n), VNet: fmt.Sprintf("v%d", n), CIDRs: []string{fmt.Sprintf("10.1.%d.0/24", n)}}
}

func typed(s Side) Side { return Side{ProjectID: s.ProjectID, NetworkID: s.NetworkID} }

func yes(context.Context) error { return nil }

func (r *Repo) mustRequest(t *testing.T, a, b Side) Peering {
	t.Helper()
	p, created, err := r.Request(t.Context(), Peering{Requester: a, Accepter: typed(b), CreatedBy: "ann"})
	if err != nil || !created {
		t.Fatalf("request: created %v, %v", created, err)
	}
	return p
}

func (r *Repo) mustActive(t *testing.T, a, b Side) Peering {
	t.Helper()
	p, err := r.Activate(t.Context(), r.mustRequest(t, a, b).ID, a, b, "bob", yes)
	must(t, err)
	return p
}

// age moves a time of a row into the past.
func (r *Repo) age(t *testing.T, id, field string, by time.Duration) {
	t.Helper()
	ok, err := r.rows.SetByID(t.Context(), id, pgdoc.M{field: time.Now().UTC().Add(-by)}, nil)
	if err != nil || !ok {
		t.Fatalf("age %s: %v %v", field, ok, err)
	}
}

func TestRequest(t *testing.T) {
	r, other := twoReplicas(t)
	ctx := t.Context()
	a, b := side(1, "s1"), side(2, "s1")

	// Both sides ask at once, several times: one row, made once.
	var wg sync.WaitGroup
	var mu sync.Mutex
	ids, made := map[string]bool{}, 0
	for i := range 12 {
		repo, p := r, Peering{Requester: a, Accepter: typed(b)}
		if i%2 == 1 {
			repo, p = other, Peering{Requester: b, Accepter: typed(a)}
		}
		wg.Go(func() {
			row, created, err := repo.Request(ctx, p)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			}
			if ids[row.ID] = true; created {
				made++
			}
		})
	}
	wg.Wait()
	if len(ids) != 1 || made != 1 {
		t.Fatalf("rows %v, %d made", ids, made)
	}
	rows, err := r.Open(ctx)
	must(t, err)
	p := rows[0]
	if p.State != Pending || p.PairKey != "net01|net02" || !p.Requester.complete() || p.Accepter.complete() || p.ExpiresAt.Sub(p.CreatedAt) != 7*24*time.Hour {
		t.Fatalf("row %+v", p)
	}
	if _, err := r.End(ctx, p.ID); err != nil {
		t.Fatal(err)
	}

	first := r.mustRequest(t, a, b)
	ask := func(req, acc Side, wantNew bool, what string) Peering {
		t.Helper()
		before, found, err := other.Standing(ctx, Peering{Requester: req, Accepter: typed(acc)})
		if err != nil || found == wantNew {
			t.Fatalf("%s: standing %v, %v", what, found, err)
		}
		row, created, err := r.Request(ctx, Peering{Requester: req, Accepter: typed(acc)})
		if err != nil || created != wantNew {
			t.Fatalf("%s: created %v, %v", what, created, err)
		}
		if found && before.ID != row.ID {
			t.Fatalf("%s: standing %s, kept %s", what, before.ID, row.ID)
		}
		return row
	}
	if got := ask(a, b, false, "again"); got.ID != first.ID {
		t.Fatal("asked again: another row")
	}
	wider := a
	wider.CIDRs = []string{"10.1.9.0/24", "10.1.1.0/24"}
	second := ask(wider, b, true, "other ranges")
	if second.ID == first.ID || !slices.Equal(second.Requester.CIDRs, []string{"10.1.1.0/24", "10.1.9.0/24"}) {
		t.Fatalf("other ranges: %+v", second)
	}
	r.age(t, second.ID, "expiresAt", time.Second)
	if got := ask(b, a, false, "the other side, after the expiry"); got.ID != second.ID {
		t.Fatal("the other side replaced a request")
	}
	third := ask(wider, b, true, "expired")
	if _, err := r.Get(ctx, second.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the replaced row: %v", err)
	}
	wrong := b
	wrong.ProjectID = "typo"
	fourth := ask(wider, wrong, true, "another project")
	if fourth.ID == third.ID {
		t.Fatal("a corrected project ID kept the old row")
	}
	fifth := ask(wider, b, true, "back")
	if _, err := r.Activate(ctx, fifth.ID, wider, b, "bob", yes); err != nil {
		t.Fatal(err)
	}
	if got := ask(a, b, false, "live"); got.ID != fifth.ID || got.State != Active {
		t.Fatalf("a live pair was replaced: %+v", got)
	}
	for _, bad := range []Peering{{Requester: a, Accepter: typed(a)}, {Requester: typed(a), Accepter: typed(b)}, {Requester: a}} {
		if _, _, err := r.Request(ctx, bad); err == nil {
			t.Errorf("took %+v", bad)
		}
	}
}

func TestActivate(t *testing.T) {
	r, other := twoReplicas(t)
	ctx := t.Context()
	a, b := side(1, "s1"), side(2, "s1")
	p := r.mustRequest(t, a, b)
	pending := func(what string) {
		t.Helper()
		if got, err := other.Get(ctx, p.ID); err != nil || got.State != Pending || got.Accepter.complete() {
			t.Fatalf("%s: %+v, %v", what, got, err)
		}
	}

	no := errors.New("settings changed")
	if _, err := r.Activate(ctx, p.ID, a, b, "bob", func(ctx context.Context) error {
		// It runs in the transaction, under the lock of the provider saves.
		if err := other.db.WithTx(t.Context(), func(ctx context.Context) error {
			if free, err := other.db.TryLockXact(ctx, externalservice.PVEProvidersLock); err != nil || free {
				t.Errorf("the lock of the providers is free: %v, %v", free, err)
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
		if _, err := r.db.Tx(ctx); err != nil {
			t.Error(err)
		}
		return no
	}); !errors.Is(err, no) {
		t.Fatalf("refused by the caller: %v", err)
	}
	pending("refused by the caller")

	wider := a
	wider.CIDRs = append([]string{"10.1.9.0/24"}, a.CIDRs...)
	moved := a
	moved.VNet = "v9"
	stranger := b
	stranger.NetworkID = "net77"
	for _, c := range [][2]Side{{wider, b}, {moved, b}, {a, stranger}, {a, typed(b)}} {
		if _, err := r.Activate(ctx, p.ID, c[0], c[1], "bob", yes); !errors.Is(err, ErrChanged) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	pending("changed")

	var wg sync.WaitGroup
	results := make([]error, 2)
	for i, repo := range []*Repo{r, other} {
		wg.Go(func() { _, results[i] = repo.Activate(ctx, p.ID, a, b, "bob", yes) })
	}
	wg.Wait()
	if (results[0] == nil) == (results[1] == nil) || !errors.Is(errors.Join(results...), ErrState) {
		t.Fatalf("accepted twice at once: %v", results)
	}
	got, err := r.Get(ctx, p.ID)
	if must(t, err); got.State != Active || !got.Accepter.equal(b) || got.AcceptedBy != "bob" || got.AcceptedAt == nil || got.AppliedAt != nil {
		t.Fatalf("accepted: %+v", got)
	}

	// Nobody ran the job that deletes expired requests.
	late := r.mustRequest(t, side(3, "s1"), side(4, "s1"))
	r.age(t, late.ID, "expiresAt", time.Second)
	if _, err := r.Activate(ctx, late.ID, side(3, "s1"), side(4, "s1"), "bob", yes); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired: %v", err)
	}
	if _, err := r.Activate(ctx, "nothing", a, b, "bob", yes); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
}

// The limit counts what is live on either side of either network, and two accepts at once do not pass it together.
func TestActivateLimit(t *testing.T) {
	r, other := twoReplicas(t)
	ctx := t.Context()
	hub := side(50, "s1")
	var first Peering
	for i := range 9 {
		a, b := hub, side(i+1, "s1")
		if i%2 == 1 {
			a, b = b, a
		}
		if p := r.mustActive(t, a, b); i == 0 {
			first = p
		}
	}
	x, y := r.mustRequest(t, hub, side(20, "s1")), r.mustRequest(t, side(21, "s2"), hub)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Go(func() { _, errs[0] = r.Activate(ctx, x.ID, hub, side(20, "s1"), "bob", yes) })
	wg.Go(func() { _, errs[1] = other.Activate(ctx, y.ID, side(21, "s2"), hub, "bob", yes) })
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs...), ErrLimit) {
		t.Fatalf("the tenth and eleventh at once: %v", errs)
	}
	z := r.mustRequest(t, side(22, "s1"), hub)
	try := func() error {
		_, err := r.Activate(ctx, z.ID, side(22, "s1"), hub, "bob", yes)
		return err
	}
	if _, err := r.End(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := try(); !errors.Is(err, ErrLimit) {
		t.Fatalf("one is being removed, its rules may still stand: %v", err)
	}
	must(t, r.Withdrawn(ctx, first.ID))
	must(t, try())
}

func TestEnd(t *testing.T) {
	r, _ := twoReplicas(t)
	ctx := t.Context()
	waiting := r.mustRequest(t, side(1, "s1"), side(2, "s1"))
	if p, err := r.End(ctx, waiting.ID); err != nil || p.State != Pending {
		t.Fatalf("waiting: %+v, %v", p, err)
	}
	if _, err := r.End(ctx, waiting.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("waiting, again: %v", err)
	}

	p := r.mustActive(t, side(1, "s1"), side(2, "s1"))
	for what, err := range map[string]error{"Withdrawn": r.Withdrawn(ctx, p.ID), "Finish": r.Finish(ctx, p.ID)} {
		if !errors.Is(err, ErrState) {
			t.Errorf("%s of a live one: %v", what, err)
		}
	}
	must(t, r.Applied(ctx, p.ID))
	applied, err := r.Get(ctx, p.ID)
	must(t, err)
	must(t, r.Applied(ctx, p.ID))
	must(t, r.SetHealth(ctx, p.ID, Unconfirmed, "no answer"))
	now, err := r.Get(ctx, p.ID)
	if must(t, err); applied.AppliedAt == nil || !now.AppliedAt.Equal(*applied.AppliedAt) || now.Problem != Unconfirmed || now.LastError != "no answer" {
		t.Fatalf("applied %+v, then %+v", applied, now)
	}

	ended, err := r.End(ctx, p.ID)
	if must(t, err); ended.State != Removing || ended.RemovingSince == nil || ended.Problem != "" {
		t.Fatalf("live: %+v", ended)
	}
	if again, err := r.End(ctx, p.ID); err != nil || !reflect.DeepEqual(again, ended) {
		t.Fatalf("live, again: %+v, %v; want %+v", again, err, ended)
	}
	if err := r.Applied(ctx, p.ID); !errors.Is(err, ErrState) {
		t.Errorf("applied after the end: %v", err)
	}
	if err := r.Finish(ctx, p.ID); !errors.Is(err, ErrState) {
		t.Errorf("finished with its rules in place: %v", err)
	}
	live := func(want int) {
		t.Helper()
		if l, err := r.Live(ctx, "s1", "net02"); err != nil || len(l) != want {
			t.Fatalf("live: %+v, %v", l, err)
		}
	}
	live(1)
	must(t, r.Withdrawn(ctx, p.ID))
	live(0)
	r.age(t, p.ID, "withdrawnAt", 3*time.Minute-20*time.Second)
	must(t, r.Withdrawn(ctx, p.ID)) // does not start the wait again
	if err := r.Finish(ctx, p.ID); !errors.Is(err, ErrState) {
		t.Fatalf("finished too early: %v", err)
	}
	r.age(t, p.ID, "withdrawnAt", 3*time.Minute)
	must(t, r.Finish(ctx, p.ID))
	must(t, r.Finish(ctx, p.ID))
	if _, err := r.End(ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("gone: %v", err)
	}
}

func TestEndAllAndLists(t *testing.T) {
	r, _ := twoReplicas(t)
	ctx := t.Context()
	same := r.mustActive(t, side(1, "s1"), side(2, "s1"))
	out := r.mustActive(t, side(3, "s1"), side(4, "s2"))
	in := r.mustActive(t, side(5, "s2"), side(6, "s1"))
	elsewhere := r.mustActive(t, side(7, "s2"), side(8, "s2"))
	waits := r.mustRequest(t, side(9, "s1"), side(1, "s1"))
	ids := func(ps []Peering, err error) (out []string) {
		t.Helper()
		must(t, err)
		for _, p := range ps {
			out = append(out, p.ID)
		}
		return out
	}
	for what, c := range map[string][2][]string{
		"all rows":             {ids(r.Open(ctx)), {same.ID, out.ID, in.ID, elsewhere.ID, waits.ID}},
		"live anywhere":        {ids(r.Live(ctx, "", "")), {same.ID, out.ID, in.ID, elsewhere.ID}},
		"live at s1":           {ids(r.Live(ctx, "s1", "")), {same.ID, out.ID, in.ID}},
		"live of a network":    {ids(r.Live(ctx, "", "net04")), {out.ID}},
		"network at a service": {ids(r.Live(ctx, "s1", "net04")), nil},
		"project, both sides":  {ids(r.ForProject(ctx, "p1")), {same.ID, waits.ID}},
	} {
		if !slices.Equal(c[0], c[1]) {
			t.Errorf("%s: %v, want %v", what, c[0], c[1])
		}
	}
	state := func(want ...string) {
		t.Helper()
		rows, err := r.Open(ctx)
		must(t, err)
		for i, p := range rows {
			if p.State != want[i] || (p.RemovingSince != nil) != (want[i] == Removing) {
				t.Errorf("row %d: %s since %v, want %s", i, p.State, p.RemovingSince, want[i])
			}
		}
	}
	// In the caller's transaction: rolled back with it.
	_ = r.db.WithTx(ctx, func(ctx context.Context) error {
		if n, err := r.EndAll(ctx, "s1", false); err != nil || n != 3 {
			t.Errorf("end all: %d, %v", n, err)
		}
		return errors.New("roll back")
	})
	state(Active, Active, Active, Active, Pending)
	if n, err := r.EndAll(ctx, "s1", true); err != nil || n != 2 {
		t.Fatalf("between locations: %d, %v", n, err)
	}
	state(Active, Removing, Removing, Active, Pending)
	for _, want := range []int{1, 0} {
		if n, err := r.EndAll(ctx, "s1", false); err != nil || n != want {
			t.Fatalf("all: %d, %v; want %d", n, err, want)
		}
	}
	state(Removing, Removing, Removing, Active, Pending)
}

func TestGrants(t *testing.T) {
	r, _ := twoReplicas(t)
	ctx := t.Context()
	store := r.db.C("cloudResource")
	network := func(s Side, cidrs ...string) cloud.CloudResource {
		subs := []any{}
		for _, c := range cidrs {
			subs = append(subs, c)
		}
		return cloud.CloudResource{ProjectID: s.ProjectID, ServiceID: s.ServiceID, ExternalID: s.VNet, Type: cloud.TypeNetwork,
			Data: map[string]any{"network": map[string]any{"subnets": subs}}}
	}
	a, b, far := side(1, "s1"), side(2, "s1"), side(3, "s2")
	a.CIDRs = []string{"10.1.1.0/24", "10.1.11.0/24"}
	rows := map[string]cloud.CloudResource{a.NetworkID: network(a, "10.1.11.0/24", "10.1.1.0/24"), b.NetworkID: network(b, b.CIDRs...), far.NetworkID: network(far, far.CIDRs...)}
	restore := func() {
		t.Helper()
		_, err := store.DeleteMany(ctx, pgdoc.M{})
		must(t, err)
		for id, row := range rows {
			must(t, store.Upsert(ctx, id, &row))
		}
	}
	restore()
	same := r.mustActive(t, a, b)
	tunnel := r.mustActive(t, far, a)
	r.mustRequest(t, far, b) // waits: grants nothing
	end := func(s Side) pve.PeerEnd { return pve.PeerEnd{ProjectID: s.ProjectID, VNet: s.VNet, CIDRs: s.CIDRs} }
	local := pve.PeerGrant{ID: same.ID, Here: []pve.PeerEnd{end(a), end(b)}}
	check := func(what, service, project string, want ...pve.PeerGrant) {
		t.Helper()
		if got, err := r.Grants(ctx, service, project); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v; want %+v", what, got, err, want)
		}
	}
	remote := pve.PeerGrant{ID: tunnel.ID, Here: []pve.PeerEnd{end(a)}, Remote: far.CIDRs}
	check("requester", "s1", "p1", local, remote)
	check("accepter at the same location", "s1", "p2")
	check("requester at the other location", "s2", "p3", pve.PeerGrant{ID: tunnel.ID, Here: []pve.PeerEnd{end(far)}, Remote: a.CIDRs})
	check("project at a location it has no network in", "s2", "p1")

	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	set := func(id, field string, v any) func() {
		return func() {
			if ok, err := store.SetByID(ctx, id, pgdoc.M{field: v}, nil); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
	}
	for what, change := range map[string]func(){
		"network deleted": func() { _, err := store.DeleteByID(ctx, b.NetworkID); must(t, err) },
		"same vnet name for another project": func() {
			_, err := store.DeleteByID(ctx, b.NetworkID)
			must(t, err)
			must(t, store.Upsert(ctx, "net99", network(Side{ProjectID: "p9", ServiceID: "s1", VNet: b.VNet}, b.CIDRs...)))
		},
		"row replaced": func() {
			_, err := store.DeleteByID(ctx, b.NetworkID)
			must(t, err)
			must(t, store.Upsert(ctx, "net99", network(b, b.CIDRs...)))
		},
		"owner changed":  set(b.NetworkID, "projectId", "p9"),
		"vnet changed":   set(b.NetworkID, "externalId", "v9"),
		"ranges changed": set(b.NetworkID, "data.network.subnets", []string{"10.1.2.0/24", "10.1.12.0/24"}),
		"not a network":  set(b.NetworkID, "type", cloud.TypeServer),
	} {
		restore()
		change()
		log.Reset()
		check(what, "s1", "p1", remote)
		if n := strings.Count(log.String(), "\n"); n != 1 || !strings.Contains(log.String(), same.ID) {
			t.Errorf("%s: logged %q", what, log.String())
		}
	}
	restore()
	set(a.NetworkID, "data.network.subnets", []string{"10.1.1.0/24"})()
	log.Reset()
	check("the requester's own ranges changed", "s1", "p1")
	if strings.Count(log.String(), "\n") != 1 {
		t.Errorf("two peerings left out in one call: logged %q", log.String())
	}
	restore()
	if _, err := r.End(ctx, same.ID); err != nil {
		t.Fatal(err)
	}
	check("ended", "s1", "p1", remote)
}
