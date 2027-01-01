package project

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type noRunnerSite struct{}

func (noRunnerSite) ResolveRunner(context.Context, string, string, runners.Config, runners.Binding) (runners.Admission, error) {
	return runners.Admission{}, runners.ErrBlocked
}

// runnerSite is a project with a registered runners App on a real PostgreSQL (TEMPLATEUPDATES_TEST_POSTGRES, which the unit
// test job of CI sets) and a GitHub in memory.
type runnerSite struct {
	*testing.T
	h            *Handler
	db           *pgdoc.DB
	enc          *textcrypt.Encryptor
	key          string
	installation string // what the user's list at GitHub names
	installed    int    // status of the App's read of installation 14
	sets         string // the scale sets that GitHub lists; none can be read by its ID
}

func projectPostgresDB(t *testing.T, prefix string) *pgdoc.DB {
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
	name := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := pgdoc.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close(ctx)
		_, _ = admin.Exec(ctx, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		admin.Close()
	})
	return db
}

func newRunnerSite(t *testing.T) *runnerSite {
	t.Helper()
	db := projectPostgresDB(t, "runners")
	ctx := context.Background()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := &runnerSite{T: t, db: db, enc: textcrypt.New(strings.Repeat("k", 32)), installation: "14", installed: 200,
		key: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
	s.fakeGitHub()

	orgs := org.NewRepo(db)
	s.h = &Handler{cloud: cloud.NewRepo(db), svc: NewService(NewRepo(db), orgs, nil, nil, nil), policy: NewPolicy(org.NewPolicy(orgs)),
		audit: audit.NewService(audit.NewRepo(db), nil), runnerGate: noRunnerSite{}, pveReservations: NewPVEReservationRepo(db)}
	keys, err := textcrypt.NewBlobKeys("fixture", map[string]string{"fixture": strings.Repeat("z", 32)})
	if err != nil {
		t.Fatal(err)
	}
	s.must(s.h.ConfigureRunnerLinks(ctx, db, s.enc, keys, "https://console.example.invalid", "p"))
	s.must(runners.NewStore(db).Ensure(ctx))
	s.must(db.C("auditEvent").Ensure(ctx))
	s.must(db.C("project").Upsert(ctx, "p", Project{Name: "p", Status: StatusEnabled, Memberships: []Membership{{Sub: "linker", Role: "OWNER"}},
		Services: []any{map[string]any{"serviceId": "compute"}}, Quota: map[string]any{"servers": 6}}))
	s.must(db.C("externalService").Upsert(ctx, "compute", externalservice.ExternalService{Type: externalservice.TypeCloud, Status: externalservice.StatusPublic, Config: map[string]any{"provider": "proxmox"}}))
	return s
}

func (s *runnerSite) must(err error) {
	s.Helper()
	if err != nil {
		s.Fatal(err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (s *runnerSite) fakeGitHub() {
	mux := http.NewServeMux()
	say := func(pattern string, body func() (int, string)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
			status, text := body()
			w.WriteHeader(status)
			_, _ = io.WriteString(w, text)
		})
	}
	ok := func(text string) func() (int, string) { return func() (int, string) { return 200, text } }
	say("POST github.com/login/oauth/access_token", ok(`{"access_token":"fixture","token_type":"bearer"}`))
	say("GET api.github.com/user", ok(`{"id":5}`))
	say("GET api.github.com/user/installations", func() (int, string) {
		return 200, `{"total_count":1,"installations":[{"id":` + s.installation + `,"app_id":7,"account":{"id":9,"type":"Organization","login":"acme"}}]}`
	})
	say("GET api.github.com/orgs/acme/actions/runners", ok(`{"total_count":0,"runners":[]}`))
	say("GET api.github.com/app", ok(`{"id":7,"slug":"pool-app","client_id":"client","permissions":{"organization_self_hosted_runners":"write"}}`))
	say("GET api.github.com/app/installations/14", func() (int, string) {
		return s.installed, `{"id":14,"app_id":7,"account":{"id":9,"type":"Organization","login":"acme"}}`
	})
	mux.HandleFunc("POST api.github.com/app/installations/14/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		access := "read"
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), `"write"`) {
			access = "write"
		}
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z","permissions":{"organization_self_hosted_runners":%q}}`, access)
	})
	say("POST api.github.com/orgs/acme/actions/runners/registration-token", func() (int, string) {
		return 201, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`
	})
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":4070908800}`))
	say("POST api.github.com/actions/runner-registration", ok(`{"url":"https://fixture.actions.githubusercontent.com/","token":"eyJhbGciOiJIUzI1NiJ9.`+claims+`.c2ln"}`))
	say("GET fixture.actions.githubusercontent.com/_apis/runtime/runnerscalesets/42", func() (int, string) { return 404, "{}" })
	say("GET fixture.actions.githubusercontent.com/_apis/runtime/runnerscalesets", func() (int, string) { return 200, s.sets })
	group := `{"id":99,"name":"Default","inherited":false,"allows_public_repositories":false}`
	say("GET api.github.com/orgs/acme/actions/runner-groups", ok(`{"total_count":1,"runner_groups":[`+group+`]}`))
	say("GET api.github.com/orgs/acme/actions/runner-groups/99", ok(group))
	say("GET api.github.com/orgs/acme/actions/runners/73", ok(`{"id":73,"name":"pc-runner-slot","status":"online","busy":false}`))
	real := http.DefaultTransport
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Result(), nil
	})
	s.Cleanup(func() { http.DefaultTransport = real })
}

// register saves the App's credentials, as an operator's save of the integration does: every save is a new generation.
func (s *runnerSite) register(generation string) {
	s.Helper()
	s.must(s.db.C(ghApps).Upsert(s.Context(), "github-app-runners", map[string]any{"thirdParty": "GitHubApp", "generation": generation,
		"config": map[string]any{"purpose": "runners", "appId": 7, "clientId": "client", "slug": "pool-app"},
		"secret": map[string]any{"clientSecret": s.enc.Encrypt("fixture-secret"), "privateKey": s.enc.Encrypt(s.key)}}))
}

// connect goes through the connect and callback routes' own code and returns the new grant's revision.
func (s *runnerSite) connect() string {
	s.Helper()
	r := httptest.NewRequest("POST", "/", nil)
	r = r.WithContext(httpx.WithRC(r.Context(), &httpx.RequestContext{Sub: "linker"}))
	w := httptest.NewRecorder()
	s.h.runnerConnect(w, r, "p", "acme", true)
	_, state, found := strings.Cut(w.Body.String(), "state=")
	if state, _, _ = strings.Cut(state, `"`); !found {
		s.Fatal(w.Code, w.Body)
	}
	state, _, _ = strings.Cut(state, `\u0026`)
	state, err := url.QueryUnescape(state)
	s.must(err)
	w = httptest.NewRecorder()
	if s.h.runnerCallback(w, r, "p", "code", state); w.Code != 200 {
		s.Fatal(w.Code, w.Body)
	}
	var row runnerGrant
	if ok, err := s.db.C(runnerGrants).Get(s.Context(), "p", &row); err != nil || !ok || row.Revision == "" {
		s.Fatal("no grant", err)
	}
	return row.Revision
}

func (s *runnerSite) pool(id string) runners.Pool {
	s.Helper()
	p, err := runners.NewStore(s.db).Get(s.Context(), "p", id)
	s.must(err)
	return p
}

func (s *runnerSite) write(op string, old, next runners.Pool, revision string) error {
	s.Helper()
	es := &externalservice.ExternalService{ID: "compute"}
	a := runners.Admission{Binding: next.Binding, PoolLimit: 10, SiteLimit: 10, Effective: 2, VMQualified: true, ScaleSetID: old.ScaleSetID}
	a.Binding.GrantRevision = revision
	if op == "drain" || op == "delete" {
		es, a = nil, runners.Admission{}
	}
	_, err := s.h.runnerWrite(s.Context(), runners.NewStore(s.db), &user.User{Sub: "linker"}, &Project{ID: "p", Name: "p"}, op, old, next, es, a)
	return err
}

// used is a pool that has run on scale set 42 up to message 7 and was drained.
func (s *runnerSite) used(id string, installation int64, revision string) runners.Pool {
	s.Helper()
	p, _, now := runnerFixture(s.T)
	p.ID, p.Name = id, id
	p.Binding.InstallationID, p.Binding.GrantRevision, p.Binding.CheckedAt = installation, revision, now
	store := runners.NewStore(s.db)
	s.must(store.Create(s.Context(), p))
	_, err := s.h.cloud.UpsertOwn(s.Context(), runnerRow(p, now), nil)
	s.must(err)
	p, err = store.Change(s.Context(), "p", id, func(p *runners.Pool, _ int) error {
		p.ScaleSetID, p.Stored, p.Acknowledged = 42, 7, 7
		return nil
	})
	s.must(err)
	return p
}

func TestRunnerPoolResizeKeepsItsScaleSet(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	revision := s.connect()
	old := s.used("pool", 14, revision)
	next := old
	next.Max, next.MinIdle, next.Size.RAMMiB, next.FlavorID = 6, 2, 4096, "s"
	next.ScaleSetID, next.Stored, next.Acknowledged = 0, 0, 0 // the request's own pool knows nothing of the set
	s.must(s.write("edit", old, next, revision))
	got := s.pool("pool")
	want := next
	want.ScaleSetID, want.Stored, want.Acknowledged = 42, 7, 7
	if got != want {
		t.Fatalf("resized pool %+v, want %+v", got, want)
	}
	rows, err := s.h.cloud.FindAllByProjectID(t.Context(), "p")
	s.must(err)
	if u := pveUsageOf(rows, "compute"); len(rows) != 1 || u != runnerDemand(next) || u.Servers != 6 {
		t.Fatalf("quota after the resize: %d rows, %+v", len(rows), u)
	}
	larger := got
	larger.Max = 7
	if err := s.write("edit", got, larger, revision); err == nil || s.pool("pool") != got {
		t.Fatal("a resize above the project quota went through", err)
	}
	s.must(s.write("resume", got, got, revision))
	if p := s.pool("pool"); p.Control != runners.ResumePool || p.ScaleSetID != 42 {
		t.Fatalf("resume after the resize: %+v", p)
	}
	if err := s.write("edit", s.pool("pool"), next, revision); !errors.Is(err, runners.ErrConflict) {
		t.Fatal("resized a pool with a pending resume:", err)
	}
}

// The person who connected the organization leaves the project and stays in its ProxCloud organization, whose members
// manage the projects they are in: from then on their connection authorizes no runner.
func TestRunnerLinkEndsWithTheLinkersMembership(t *testing.T) {
	s := newRunnerSite(t)
	s.must(s.db.C("organization_members").Upsert(t.Context(), "m", map[string]any{"organizationId": "org", "sub": "linker", "roles": []string{"MEMBER"}}))
	p := Project{ID: "p", Name: "p", Status: StatusEnabled, OrganizationID: "org", Memberships: []Membership{{Sub: "linker", Role: RoleMember}}}
	s.must(s.db.C("project").Upsert(t.Context(), "p", p))
	s.register("g1")
	revision := s.connect()
	for _, want := range []string{revision, ""} {
		s.must(s.db.WithTx(t.Context(), func(ctx context.Context) error {
			_, row, _, err := s.h.runnerAuthorization(ctx, &p)
			if row.Revision != want {
				t.Errorf("authorized by connection %q, want %q", row.Revision, want)
			}
			return err
		}))
		if left, err := s.db.C(runnerGrants).Get(t.Context(), "p", new(runnerGrant)); err != nil || left != (want != "") {
			t.Fatalf("connection kept: %t, %v", left, err)
		}
		p.Memberships = nil
	}
}

// The network and its address mode are stored together: VMs start only while the live mode is the stored one.
func TestRunnerPoolEditsItsNetwork(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	revision := s.connect()
	pool := s.used("pool", 14, revision)
	for _, want := range [][2]string{{"v1", runners.NetworkStatic}, {"v2", runners.NetworkDHCP}, {}} {
		next := pool
		next.NetworkID, next.NetworkMode = want[0], want[1]
		s.must(s.write("edit", pool, next, revision))
		if pool = s.pool("pool"); pool != next {
			t.Fatalf("stored %+v, want %+v", pool, next)
		}
	}
}

// The console offers what each of the project's sites qualifies for the linked organization, and nothing else.
func TestRunnerStatusNamesNetworkModes(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	s.connect()
	now := time.Now().UTC()
	doc, _ := runnerEvidenceFixture(now)
	site := &doc.Sites[0]
	s.h.runnerGate = &qualifiedRunnerSite{h: s.h, proof: doc}
	gate := runnerGateProof{ID: networkGate(runners.NetworkStatic), Result: "pass", ReviewRef: "synthetic/fixture-1", MeasuredAt: now.Add(-time.Hour), ValidUntil: now.Add(time.Hour)}
	expired := gate
	expired.ID, expired.ValidUntil = networkGate(runners.NetworkDHCP), now.Add(-time.Minute)
	for _, tc := range []struct {
		service, organization string
		gates                 []runnerGateProof
		want                  string
	}{
		{"compute", "acme", nil, `{}`},
		{"compute", "acme", []runnerGateProof{gate, expired}, `{"compute":["project-static"]}`},
		{"compute", "other", []runnerGateProof{gate}, `{}`},
		{"elsewhere", "acme", []runnerGateProof{gate}, `{}`},
	} {
		site.Service, site.AllowedOrganizations, site.Nodes[0].NetworkGates = tc.service, []string{tc.organization}, tc.gates
		r := httptest.NewRequest("GET", "/", nil)
		w := httptest.NewRecorder()
		s.h.runnerLinkStatus(w, r.WithContext(httpx.WithRC(r.Context(), &httpx.RequestContext{Sub: "linker"})), "p")
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"organization":"acme"`) || !strings.Contains(w.Body.String(), `"networkModes":`+tc.want) {
			t.Errorf("%s/%s: %d %s", tc.service, tc.organization, w.Code, w.Body)
		}
	}
}

// fullSite answers every admission with one error.
type fullSite struct{ err error }

func (f fullSite) ResolveRunner(context.Context, string, string, runners.Config, runners.Binding) (runners.Admission, error) {
	return runners.Admission{}, f.err
}

func TestRunnerListenerStoresTheShortage(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	s.active("pool", 14, s.connect())
	for _, tc := range []struct {
		err  error
		want runners.Shortage
	}{
		{runners.Short(runners.ShortStorage, "store", nil), runners.ShortStorage},
		{runners.Short(runners.ShortNode, "memory", nil), runners.ShortNode},
		{runners.Refused("provider could not be read", nil), runners.ShortNode}, // says nothing about the room
	} {
		s.h.runnerGate = fullSite{tc.err}
		if err := s.h.ReconcileRunnerListener(t.Context(), "p", "pool", 0); !errors.Is(err, runners.ErrBlocked) {
			t.Fatal(err)
		}
		if p := s.pool("pool"); p.Shortage != tc.want || p.State != runners.Active {
			t.Fatalf("after %v: %q, %s", tc.err, p.Shortage, p.State)
		}
	}
}

func TestRunnerReconnectKeepsPools(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	first := s.connect()
	p := s.used("pool", 14, first)
	s.used("other", 15, "elsewhere")

	s.register("g2") // rotated credentials end the grant until somebody connects again
	if err := s.write("resume", p, p, first); !errors.Is(err, runners.ErrBlocked) {
		t.Fatal("a grant of the old registration still works:", err)
	}
	second := s.connect()
	if got := s.pool("pool").Binding; second == first || got.GrantRevision != second || got.InstallationID != 14 {
		t.Fatalf("pool of the same installation after a reconnect: %+v", got)
	}
	if got := s.pool("other").Binding.GrantRevision; got != "elsewhere" {
		t.Fatal("a pool of another installation got the new grant:", got)
	}
	p = s.pool("pool")
	s.must(s.write("resume", p, p, second))

	s.installation = "16" // the App was installed anew: another installation, no authority over the old pools
	if s.connect(); s.pool("pool").Binding.GrantRevision != second {
		t.Fatal("a pool followed a different installation")
	}
}

func TestRunnerReconnectDuringScaleSetCreate(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	store := runners.NewStore(s.db)
	s.used("pool", 14, s.connect())
	p, err := store.Change(t.Context(), "p", "pool", func(p *runners.Pool, _ int) error {
		p.ScaleSetID, p.Control = 0, runners.ResumePool
		return nil
	})
	s.must(err)
	s.must(store.BeginSetCreate(t.Context(), p))
	revision := s.connect()
	s.must(store.RecordSetCreated(t.Context(), p, 43))
	if got := s.pool("pool"); got.ScaleSetID != 43 || got.SetCreatePending || got.Binding.GrantRevision != revision {
		t.Fatalf("scale set created during a reconnect: %+v", got)
	}
}

func TestRunnerPoolLeavesAfterItsInstallation(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	revision := s.connect()
	store := runners.NewStore(s.db)
	pass := func(id string) error {
		return s.h.reconcileRunnerControl(t.Context(), runners.PoolWork{PoolID: id, ProjectID: "p", InstallationID: 14})
	}
	p := s.used("deleted", 14, revision)
	s.must(s.write("delete", p, p, ""))
	unread := s.used("draining", 14, revision)
	_, err := store.Change(t.Context(), "p", "draining", func(p *runners.Pool, _ int) error {
		p.State, p.Stored = runners.Draining, 8 // the last message is not acknowledged
		return nil
	})
	s.must(err)

	for _, status := range []int{200, 401, 403, 503} {
		s.installed = status
		if pass("deleted") == nil || pass("draining") == nil {
			t.Fatalf("GitHub answered %d and a pool let go of its scale set", status)
		}
	}
	s.installed = 404
	s.must(s.db.C("runner_vm").Upsert(t.Context(), "slot", runners.VM{ID: "slot", PoolID: "draining", State: runners.Busy, Deadline: time.Now().Add(time.Hour)}))
	if pass("draining") == nil || s.pool("draining").ScaleSetID != 42 {
		t.Fatal("a live slot did not hold its pool")
	}
	_, err = s.db.C("runner_vm").DeleteByID(t.Context(), "slot")
	s.must(err)

	s.must(pass("deleted"))
	if _, err := store.Get(t.Context(), "p", "deleted"); !errors.Is(err, runners.ErrNotFound) {
		t.Fatal("the pool stayed:", err)
	}
	s.must(pass("draining"))
	left := s.pool("draining")
	if left.State != runners.Paused || left.ScaleSetID != 0 || left.Stored != 0 || left.Config != unread.Config {
		t.Fatalf("drained pool %+v", left)
	}
	s.must(s.write("delete", left, left, ""))
	rows, err := s.h.cloud.FindAllByProjectID(t.Context(), "p")
	s.must(err)
	if len(rows) != 0 {
		t.Fatalf("quota still held by %d rows", len(rows))
	}
	var events []audit.AuditEvent
	s.must(s.db.C("auditEvent").Find(t.Context(), pgdoc.M{"requestInterface": audit.InterfaceSystemJob}, &events))
	events = slices.DeleteFunc(events, func(ev audit.AuditEvent) bool { return ev.ResourceMetadata["verb"] == "drain" })
	if len(events) != 2 {
		t.Fatalf("%d records of a scale set left at GitHub", len(events))
	}
	for _, ev := range events {
		if id, _ := ev.ResourceMetadata["scaleSetId"].(float64); id != 42 || ev.ProjectID != "p" || ev.Actor.Type != audit.ActorSystem {
			t.Fatalf("record %+v", ev)
		}
	}
}

func TestRunnerGitHubHoldSurvivesListenerHandoff(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	rev := s.connect()
	s.used("first", 14, rev)
	p := s.active("second", 14, rev)
	s.used("other", 15, rev)
	host, _ := s.controlled()
	deadline := time.Now().Add(-time.Second).UTC()
	v := s.slot(p, runners.Busy, deadline.Add(time.Hour))
	v.Job = &runners.Job{Deadline: deadline}
	s.must(s.db.C("runner_vm").Upsert(t.Context(), v.ID, v))
	hold := &runners.RetryAfterError{After: 8 * time.Minute}
	var first *runners.RetryAfterError
	if err := s.h.withRunnerGitHubListener(t.Context(), runners.NewStore(s.db), "p", "first", func(context.Context, runners.Pool) error {
		return hold
	}); !errors.As(err, &first) || first.Until.IsZero() {
		t.Fatalf("first controller did not record the hold: %v", err)
	}

	replica, err := pgdoc.Connect(t.Context(), s.db.Pool.Config().ConnString())
	s.must(err)
	t.Cleanup(func() { _ = replica.Close(context.Background()) })
	store := runners.NewStore(replica)
	s.must(store.HoldInstallation(t.Context(), 14, first.Until.Add(-time.Minute)))
	calls := 0
	github := func(context.Context, runners.Pool) error { calls++; return nil }
	for _, db := range []*pgdoc.DB{replica, s.db} { // another replica, then a fresh controller after a restart
		h := &Handler{}
		var wait *runners.RetryAfterError
		err := h.withRunnerGitHubListener(t.Context(), runners.NewStore(db), "p", "first", github)
		if !errors.As(err, &wait) || !wait.Until.Equal(first.Until) || calls != 0 {
			t.Fatalf("hold lost or moved on handoff: %v, %d provider calls", err, calls)
		}
	}
	s.must(s.h.withRunnerGitHubListener(t.Context(), store, "p", "other", github))
	work := runners.PoolWork{PoolID: p.ID, ProjectID: "p", InstallationID: 14, HostOnly: true}
	s.must(s.h.reconcileRunnerControl(t.Context(), work))
	if calls != 1 || host.stops != 1 || s.vm().State != runners.Removing {
		t.Fatalf("next installation or local cutoff was held: provider calls %d, stops %d, VM %s", calls, host.stops, s.vm().State)
	}
}

// The log names the failed check, and the error beside it still tells the listener to drain or to wait.
func TestRunnerAdmissionNamesTheCheckAndKeepsTheVerdict(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	p := s.used("pool", 14, s.connect())
	resolve := func(check string) (runners.Admission, error) {
		t.Helper()
		a, err := s.h.resolveRunner(t.Context(), "p", "", p.Config)
		if !errors.Is(err, runners.ErrBlocked) || !strings.Contains(runners.Reason(err), check) {
			t.Fatalf("%q is not named: %q", check, runners.Reason(err))
		}
		return a, err
	}
	const group = "runner group is missing, public or could not be verified on GitHub"
	s.installed = 404
	if a, err := resolve(group); runnerDrainVerdict(p, a.Binding, err) != runners.DrainInstallationLost {
		t.Fatal("a lost installation gives no drain verdict:", err)
	}
	s.installed = 429
	var limit *runners.RetryAfterError
	if a, err := resolve(group + ": GitHub HTTP 429"); runnerDrainVerdict(p, a.Binding, err) != "" || !errors.As(runnerControllerError(err), &limit) {
		t.Fatal("a rate limit is not a wait:", err)
	}
	s.must(s.db.C("project").Upsert(t.Context(), "p", Project{Name: "p", Status: StatusDisabled}))
	if a, err := resolve("project is disabled"); runnerDrainVerdict(p, a.Binding, err) != runners.DrainBillingSuspended {
		t.Fatal("a suspended project gives no drain verdict:", err)
	}
}

// slot is a registered runner VM of the pool, with its address held.
func (s *runnerSite) slot(p runners.Pool, state string, deadline time.Time) runners.VM {
	s.Helper()
	var es externalservice.ExternalService
	if ok, err := s.db.C("externalService").Get(s.Context(), p.ServiceID, &es); err != nil || !ok {
		s.Fatal("no provider", err)
	}
	cluster := strings.Repeat("a", 64)
	v := runners.VM{ID: "slot", PoolID: p.ID, State: state, Runtime: runners.Registered, Prepared: true, VMID: 150, UUID: "owned", Cluster: cluster, RunnerID: 73, ScaleSetID: p.ScaleSetID,
		BuildName: "pc-build-1800000000-0123456789ab", RunnerName: "pc-runner-slot", ProviderRevision: externalservice.RawPVEObservationGeneration(&es), ReservedAt: time.Now().UTC(), Deadline: deadline.UTC(),
		Placement:  runners.Placement{ServiceID: p.ServiceID, Node: "pve1", Storage: "runner", TemplateID: 9010},
		Attachment: pve.RunnerAttachment{Slot: "slot", Cluster: cluster, UUID: "owned", Lease: "lease", CIDR: "10.55.0.0/24", IP: "10.55.0.3", Gateway: "10.55.0.1", Resolver: "1.1.1.1", Deny: "192.0.2.0/24", MAC: "02:00:00:00:00:01"}}
	s.must(s.db.C("runner_vm").Upsert(s.Context(), v.ID, v))
	row := runnerLeaseOwner(p, v)
	row.Attachment = v.Attachment
	s.must(s.db.C("runner_address").Ensure(s.Context()))
	s.must(s.db.C("runner_address").Upsert(s.Context(), v.ID, row))
	return s.vm()
}

func (s *runnerSite) vm() (v runners.VM) {
	s.Helper()
	if ok, err := s.db.C("runner_vm").Get(s.Context(), "slot", &v); err != nil || !ok {
		s.Fatal("no runner VM", err)
	}
	return v
}

func (s *runnerSite) active(id string, installation int64, revision string) runners.Pool {
	s.Helper()
	s.used(id, installation, revision)
	p, err := runners.NewStore(s.db).Change(s.Context(), "p", id, func(p *runners.Pool, _ int) error {
		p.State = runners.Active
		return nil
	})
	s.must(err)
	return p
}

// The registration of a VM on its way out is reached with the grant alone, whatever became of the project and the site.
func TestRunnerRemovalNeedsNoAdmission(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	revision := s.connect()
	for _, status := range []string{StatusEnabled, StatusDisabled, StatusDeleteInProgress} {
		_, err := s.db.C("project").SetFields(t.Context(), pgdoc.M{"_id": "p"}, pgdoc.M{"status": status}, nil)
		s.must(err)
		for _, state := range []string{runners.Active, runners.Draining} {
			p := s.active(status+state, 14, revision)
			if state == runners.Draining {
				p, err = runners.NewStore(s.db).Change(t.Context(), "p", p.ID, func(p *runners.Pool, _ int) error { p.State = state; return nil })
				s.must(err)
			}
			v := s.slot(p, runners.Removing, time.Now().Add(time.Hour))
			scope, err := s.h.runnerRegistrarScope(t.Context(), p, v)
			if err != nil || scope.Admission.VMQualified || scope.Admission.ScaleSetID != 42 {
				t.Fatalf("%s project, %s pool: %+v %v", status, state, scope.Admission, err)
			}
			if got, err := scope.Status(t.Context(), 73, v.RunnerName); err != nil || !got.Online || got.Busy {
				t.Fatalf("%s project, %s pool: status %+v %v", status, state, got, err)
			}
			mint := v
			mint.State, mint.Runtime, mint.RunnerID = runners.Starting, runners.MintIntent, 0
			if _, err := s.h.SDKRunnerRegistrar().Mint(t.Context(), p, mint); !errors.Is(err, runners.ErrBlocked) {
				t.Fatalf("%s project, %s pool: mint %v", status, state, err)
			}
			changed := v
			changed.UUID = "reused"
			s.must(s.db.C("runner_vm").Upsert(t.Context(), v.ID, changed))
			if scope.Verify(t.Context()) == nil {
				t.Fatal("the scope outlived its VM record")
			}
			_, err = s.db.C("runner_pool").DeleteByID(t.Context(), p.ID)
			s.must(err)
		}
	}
	foreign := s.active("foreign", 15, revision)
	if _, err := s.h.runnerRegistrarScope(t.Context(), foreign, s.slot(foreign, runners.Removing, time.Now())); !errors.Is(err, runners.ErrBlocked) {
		t.Fatal("removed through another installation:", err)
	}
}

type absentRunner struct{ runners.RunnerRegistrar }

func (absentRunner) Observed(context.Context, runners.Pool, runners.VM) (runners.Registration, error) {
	return runners.Registration{Absent: true}, nil
}

// runnerHost is the Proxmox host of slot's VM.
type runnerHost struct {
	cluster, uuid string
	gone          bool
	stops         int
}

func (s *runnerSite) host() *runnerHost {
	s.Helper()
	v := &runnerHost{cluster: strings.Repeat("a", 64), uuid: "owned"}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api2/json") {
		case "GET /nodes/pve1/certificates/info":
			fmt.Fprintf(w, `{"data":[{"filename":"pve-root-ca.pem","fingerprint":%q}]}`, v.cluster)
		case "GET /nodes/pve2/certificates/info": // pve2 is off
			w.WriteHeader(595)
		case "GET /nodes":
			fmt.Fprint(w, `{"data":[{"node":"pve1","status":"online"}]}`)
		case "GET /pools/proxcloud-runners":
			members := `{"type":"qemu","node":"pve1","vmid":150}`
			if v.gone {
				members = ""
			}
			fmt.Fprintf(w, `{"data":{"poolid":"proxcloud-runners","members":[%s]}}`, members)
		case "GET /cluster/nextid":
			fmt.Fprint(w, `{"data":"150"}`)
		case "GET /nodes/pve1/storage/runner/content":
			fmt.Fprint(w, `{"data":[]}`)
		case "GET /nodes/pve1/qemu/150/config":
			fmt.Fprintf(w, `{"data":{"name":"pc-build-1800000000-0123456789ab","smbios1":"uuid=%s"}}`, v.uuid)
		case "GET /nodes/pve1/qemu/150/status/current":
			fmt.Fprint(w, `{"data":{"status":"running"}}`)
		case "POST /nodes/pve1/qemu/150/status/stop":
			v.stops++
			fmt.Fprint(w, `{"data":"UPID:pve1:stop"}`)
		default:
			s.Errorf("unexpected call to the provider: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	s.Cleanup(backend.Close)
	ps, err := pve.NewService(pve.Config{APIURL: backend.URL, TokenID: "t", Secret: "s"}, "compute", "pc-")
	s.must(err)
	h := s.h
	h.sdnLock = lock.New(s.db)
	h.esSvc = externalservice.NewService(externalservice.NewRepo(s.db), s.enc)
	h.pveFor = func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
	s.must(s.db.C("externalService").Upsert(s.Context(), "compute", externalservice.ExternalService{Type: externalservice.TypeCloud, Status: externalservice.StatusPublic, Config: map[string]any{"provider": "proxmox", "poolPrefix": "pc-"}}))
	return v
}

// A start without an admitted site, and here even without GitHub links, still ends the VMs past their deadline.
func TestRunnerCleanupWithoutSite(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	revision := s.connect()
	host := s.host()
	h := s.h
	h.runnerGate = nil

	if on, err := h.ConfigureRunnerCleanup(t.Context()); on || err != nil || h.runnerGate != nil {
		t.Fatal("cleanup without a pool:", on, err)
	}
	p := s.active("pool", 14, revision)
	if on, err := h.ConfigureRunnerCleanup(t.Context()); !on || err != nil || len(h.RunnerSites()) != 0 {
		t.Fatal("no cleanup of an existing pool:", on, err)
	}
	links := h.runnerLinks
	h.runnerLinks = nil
	s.must(h.ConfigureRunnerController(true, h.RunnerRuntimeConfigured))
	controller, err := h.ActiveRunnerController(nil)
	s.must(err)
	pass := func() {
		_ = controller.Pass(t.Context(), runners.PoolWork{PoolID: "pool", ProjectID: "p", InstallationID: 14})
	}

	for _, busy := range []bool{false, true} {
		v := s.slot(p, runners.Idle, time.Now().Add(time.Hour))
		if busy {
			v.State, v.Job = runners.Busy, &runners.Job{}
			s.must(s.db.C("runner_vm").Upsert(t.Context(), v.ID, v))
		}
		if pass(); host.stops != 0 || s.vm().State != v.State {
			t.Fatalf("a runner before its deadline was stopped: %+v", s.vm())
		}
	}
	v := s.slot(p, runners.Idle, time.Now().Add(-time.Minute))
	host.uuid = "reused"
	if pass(); host.stops != 0 {
		t.Fatal("stopped a VM with another UUID")
	}
	// The operator saved another token since: the deadline still holds, on the cluster that has the VM and nowhere else.
	host.uuid, host.cluster, v.ProviderRevision = "owned", strings.Repeat("b", 64), "another"
	s.must(s.db.C("runner_vm").Upsert(t.Context(), v.ID, v))
	if pass(); host.stops != 0 {
		t.Fatal("stopped a VM on another cluster")
	}
	host.cluster = v.Cluster
	if pass(); host.stops != 1 || s.vm().State != runners.Removing || s.vm().StopTask == "" {
		t.Fatalf("overdue VM after a pass with %d stops: %+v", host.stops, s.vm())
	}
	h.runnerLinks = links
	if _, err := h.ReserveRunner(t.Context(), "p", "pool"); !errors.Is(err, runners.ErrBlocked) {
		t.Fatal("a new runner without a site:", err)
	}

	held := func() bool {
		ok, err := s.db.C("runner_address").Exists(t.Context(), pgdoc.M{"_id": "slot"})
		s.must(err)
		return ok
	}
	host.gone = true
	if pass(); s.vm().State != runners.Removing || !held() {
		t.Fatal("the address was released before GitHub confirmed the removal")
	}
	h.runnerRuntime.registrar = absentRunner{}
	if pass(); s.vm().State != runners.Gone || held() || host.stops != 1 {
		t.Fatalf("finished removal: %+v, address held %t, %d stops", s.vm(), held(), host.stops)
	}
}

// A VM that was not registered yet when the provider's connection changed can never boot: it goes, and frees its slot.
func TestRunnerProviderChangeRetiresUnfinishedVM(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	host := s.host()
	p := s.active("pool", 14, s.connect())
	if on, err := s.h.ConfigureRunnerCleanup(t.Context()); !on || err != nil {
		t.Fatal(on, err)
	}
	v := s.slot(p, runners.Starting, time.Now().Add(time.Hour))
	v.Runtime, v.RunnerID = runners.NetworkIntent, 0
	s.must(s.db.C("runner_vm").Upsert(t.Context(), v.ID, v))
	if err := s.h.ReconcileRunnerVM(t.Context(), "p", "pool", "slot"); !errors.Is(err, runners.ErrBlocked) || host.stops != 0 || s.vm().State != runners.Starting {
		t.Fatalf("unchanged provider: %v, %+v", err, s.vm())
	}
	v.ProviderRevision = "before the change"
	s.must(s.db.C("runner_vm").Upsert(t.Context(), v.ID, v))
	if err := s.h.ReconcileRunnerVM(t.Context(), "p", "pool", "slot"); !errors.Is(err, runners.ErrVMPending) || host.stops != 1 || s.vm().State != runners.Removing {
		t.Fatalf("changed provider: %v, %+v", err, s.vm())
	}
	host.gone = true
	if err := s.h.ReconcileRunnerVM(t.Context(), "p", "pool", "slot"); err != nil || s.vm().State != runners.Gone {
		t.Fatalf("slot still held: %v, %+v", err, s.vm())
	}
}

// openRunnerSite admits every pool, so that a pass reaches GitHub's scale-set service.
type openRunnerSite struct{}

func (openRunnerSite) ResolveRunner(_ context.Context, _, _ string, _ runners.Config, b runners.Binding) (runners.Admission, error) {
	return runners.Admission{Binding: b, PoolLimit: 10, SiteLimit: 10, Effective: 2, ScaleSetID: 42, VMQualified: true, OpenUntil: time.Now().Add(time.Hour)}, nil
}

// controlled is a pass of the controller over a pool of installation 14, on a host that cleans up.
func (s *runnerSite) controlled() (*runnerHost, func(string) error) {
	s.Helper()
	host := s.host()
	s.h.SetRunnerRuntime(NewRunnerSiteLeases(s.db, &qualifiedRunnerSite{h: s.h}), s.h.SDKRunnerRegistrar())
	s.must(s.h.ConfigureRunnerController(true, s.h.RunnerRuntimeConfigured))
	return host, func(id string) error {
		return s.h.reconcileRunnerControl(s.Context(), runners.PoolWork{PoolID: id, ProjectID: "p", InstallationID: 14})
	}
}

func TestRunnerPoolDrainsAfterItsAppWasUninstalled(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	p := s.active("pool", 14, s.connect())
	host, pass := s.controlled()
	s.slot(p, runners.Busy, time.Now().Add(time.Hour))

	s.installed = 404
	_ = pass("pool")
	if got := s.pool("pool"); got.State != runners.Draining || got.InstallationLosses != 1 {
		t.Fatalf("first loss: %+v", got)
	}
	s.installed = 503
	if _ = pass("pool"); s.pool("pool").InstallationLosses != 1 {
		t.Fatal("an unreachable GitHub counted as a loss")
	}
	s.installed = 404
	_ = pass("pool")
	if got := s.pool("pool"); got.InstallationLosses != 2 || got.DrainReason != runners.DrainInstallationDisconnected || s.vm().State != runners.Busy || host.stops != 0 {
		t.Fatalf("second loss with a running job: %+v, %+v, %d stops", got, s.vm(), host.stops)
	}
	host.gone = true // the guest ended its job, long before the deadline
	for range 3 {
		_ = pass("pool")
	}
	if got := s.pool("pool"); got.State != runners.Paused || got.ScaleSetID != 0 || s.vm().State != runners.Gone {
		t.Fatalf("the pool did not finish its drain: %+v, %+v", got, s.vm())
	}
}

func TestRunnerPoolDrainsAfterItsScaleSetWasDeleted(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	revision := s.connect()
	host, pass := s.controlled()
	s.h.runnerGate = openRunnerSite{}
	p := s.active("pool", 14, revision)
	s.slot(p, runners.Idle, time.Now().Add(time.Hour))

	s.sets = `{"count":1,"value":[{"id":42,"name":"pool"}]}`
	if err := pass("pool"); err == nil || s.pool("pool").State != runners.Active {
		t.Fatal("a set that GitHub still lists was given up:", err)
	}
	s.sets = `{"count":0,"value":[]}`
	s.must(pass("pool"))
	if got := s.pool("pool"); got.State != runners.Draining || got.DrainReason != runners.DrainSetRemoved {
		t.Fatalf("active pool without a set: %+v", got)
	}
	s.must(pass("pool"))
	if _ = pass("pool"); host.stops != 1 || s.vm().RetireReason != runners.UnconfirmedRemoval {
		t.Fatalf("idle VM of the deleted set: %d stops, %+v", host.stops, s.vm())
	}
	host.gone = true
	s.must(pass("pool"))
	if got := s.pool("pool"); got.State != runners.Paused || got.ScaleSetID != 0 || s.vm().State != runners.Gone {
		t.Fatalf("the pool did not finish its drain: %+v, %+v", got, s.vm())
	}

	p = s.used("deleted", 14, revision)
	s.must(s.write("delete", p, p, ""))
	s.must(pass("deleted"))
	if _, err := runners.NewStore(s.db).Get(t.Context(), "p", "deleted"); !errors.Is(err, runners.ErrNotFound) {
		t.Fatal("the deleted pool stayed:", err)
	}
	s.used("resumed", 14, revision)
	_, err := runners.NewStore(s.db).Change(t.Context(), "p", "resumed", func(p *runners.Pool, live int) error { return p.RequestResume(live) })
	s.must(err)
	if err := pass("resumed"); !errors.Is(err, runners.ErrVMPending) || s.pool("resumed").ScaleSetID != 0 || s.pool("resumed").Control != runners.ResumePool {
		t.Fatalf("resume without the old set: %v, %+v", err, s.pool("resumed"))
	}
}

// A VM on a node that is off stays held, and its pool goes on: the other VM ends at its deadline and the pass reaches GitHub.
func TestRunnerPoolGoesOnNextToAnUnprovenVM(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	p := s.active("pool", 14, s.connect())
	host, pass := s.controlled()
	s.h.runnerGate = openRunnerSite{}
	v := s.slot(p, runners.Idle, time.Now().Add(-time.Minute))
	v.ID, v.RunnerName, v.State, v.VMID, v.Placement.Node, v.Attachment.Slot = "off", "pc-runner-off", runners.Removing, 151, "pve2", "off"
	s.must(s.db.C("runner_vm").Upsert(t.Context(), v.ID, v))

	s.sets = `{"count":0,"value":[]}`
	s.must(pass("pool"))
	if got := s.pool("pool"); got.State != runners.Draining || got.DrainReason != runners.DrainSetRemoved || host.stops != 1 {
		t.Fatalf("the pass ended at the held VM: %+v, %d stops", got, host.stops)
	}
	var off runners.VM
	if ok, err := s.db.C("runner_vm").Get(t.Context(), "off", &off); err != nil || !ok || off.State != runners.Removing {
		t.Fatal("released a VM on a node that is off", off, err)
	}
}

// An operator gives back a slot whose clone nobody saw, and no other.
func TestRunnerSlotReleasedByOperator(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	p := s.active("pool", 14, s.connect())
	store, now := runners.NewStore(s.db), time.Now().UTC()
	known := s.slot(p, runners.Removing, now.Add(time.Hour))
	lost := known
	lost.UUID, lost.RunnerID, lost.Runtime, lost.Prepared, lost.Attachment = "", 0, "", false, pve.RunnerAttachment{}
	fresh, planned := lost, lost
	known.CloneAt, lost.CloneAt, fresh.CloneAt = now.Add(-time.Hour), now.Add(-time.Hour), now
	planned.CloneAt, planned.Cluster, planned.VMID = known.CloneAt, "", 0
	for name, tc := range map[string]struct {
		vm   runners.VM
		want error
	}{"known VM": {known, runners.ErrConflict}, "recent clone": {fresh, runners.ErrConflict}, "nothing asked for": {planned, runners.ErrConflict}, "lost clone": {lost, nil}} {
		s.must(s.db.C("runner_vm").Upsert(t.Context(), "slot", tc.vm))
		if err := store.ReleaseUnproven(t.Context(), "slot", now); !errors.Is(err, tc.want) || (s.vm().State == runners.Gone) != (tc.want == nil) {
			t.Fatalf("%s: %v, %+v", name, err, s.vm())
		}
	}
	if err := store.ReleaseUnproven(t.Context(), "another", now); !errors.Is(err, runners.ErrNotFound) {
		t.Fatal(err)
	}
}
