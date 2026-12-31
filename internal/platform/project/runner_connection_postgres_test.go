package project

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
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
}

func newRunnerSite(t *testing.T) *runnerSite {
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
	name := "runners_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
	say("POST api.github.com/app/installations/14/access_tokens", func() (int, string) {
		return 201, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z","permissions":{"organization_self_hosted_runners":"read"}}`
	})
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
		if err := s.h.ReconcileRunnerListener(t.Context(), "p", "pool"); !errors.Is(err, runners.ErrBlocked) {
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

	for _, status := range []int{200, 401, 403, 429, 503} {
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
	if len(events) != 2 {
		t.Fatalf("%d records of a scale set left at GitHub", len(events))
	}
	for _, ev := range events {
		if id, _ := ev.ResourceMetadata["scaleSetId"].(float64); id != 42 || ev.ProjectID != "p" || ev.Actor.Type != audit.ActorSystem {
			t.Fatalf("record %+v", ev)
		}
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

// A start without an admitted site, and here even without GitHub links, still ends the VMs past their deadline.
func TestRunnerCleanupWithoutSite(t *testing.T) {
	s := newRunnerSite(t)
	s.register("g1")
	revision := s.connect()
	uuid, gone, stops := "owned", false, 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api2/json") {
		case "GET /nodes/pve1/certificates/info":
			fmt.Fprintf(w, `{"data":[{"filename":"pve-root-ca.pem","fingerprint":%q}]}`, strings.Repeat("a", 64))
		case "GET /nodes":
			fmt.Fprint(w, `{"data":[{"node":"pve1","status":"online"}]}`)
		case "GET /pools/proxcloud-runners":
			members := `{"type":"qemu","node":"pve1","vmid":150}`
			if gone {
				members = ""
			}
			fmt.Fprintf(w, `{"data":{"poolid":"proxcloud-runners","members":[%s]}}`, members)
		case "GET /cluster/nextid":
			fmt.Fprint(w, `{"data":"150"}`)
		case "GET /nodes/pve1/storage/runner/content":
			fmt.Fprint(w, `{"data":[]}`)
		case "GET /nodes/pve1/qemu/150/config":
			fmt.Fprintf(w, `{"data":{"name":"pc-build-1800000000-0123456789ab","smbios1":"uuid=%s"}}`, uuid)
		case "GET /nodes/pve1/qemu/150/status/current":
			fmt.Fprint(w, `{"data":{"status":"running"}}`)
		case "POST /nodes/pve1/qemu/150/status/stop":
			stops++
			fmt.Fprint(w, `{"data":"UPID:pve1:stop"}`)
		default:
			t.Errorf("unexpected call to the provider: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(backend.Close)
	ps, err := pve.NewService(pve.Config{APIURL: backend.URL, TokenID: "t", Secret: "s"}, "compute", "pc-")
	s.must(err)
	h := s.h
	h.runnerGate, h.sdnLock = nil, lock.New(s.db)
	h.esSvc = externalservice.NewService(externalservice.NewRepo(s.db), s.enc)
	h.pveFor = func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
	s.must(s.db.C("externalService").Upsert(t.Context(), "compute", externalservice.ExternalService{Type: externalservice.TypeCloud, Status: externalservice.StatusPublic, Config: map[string]any{"provider": "proxmox", "poolPrefix": "pc-"}}))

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
		if pass(); stops != 0 || s.vm().State != v.State {
			t.Fatalf("a runner before its deadline was stopped: %+v", s.vm())
		}
	}
	v := s.slot(p, runners.Idle, time.Now().Add(-time.Minute))
	uuid = "reused"
	if pass(); stops != 0 {
		t.Fatal("stopped a VM with another UUID")
	}
	uuid, v.ProviderRevision = "owned", "another"
	s.must(s.db.C("runner_vm").Upsert(t.Context(), v.ID, v))
	if pass(); stops != 0 {
		t.Fatal("stopped a VM through another provider connection")
	}
	s.slot(p, runners.Idle, time.Now().Add(-time.Minute))
	if pass(); stops != 1 || s.vm().State != runners.Removing || s.vm().StopTask == "" {
		t.Fatalf("overdue VM after a pass with %d stops: %+v", stops, s.vm())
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
	gone = true
	if pass(); s.vm().State != runners.Removing || !held() {
		t.Fatal("the address was released before GitHub confirmed the removal")
	}
	h.runnerRuntime.registrar = absentRunner{}
	if pass(); s.vm().State != runners.Gone || held() || stops != 1 {
		t.Fatalf("finished removal: %+v, address held %t, %d stops", s.vm(), held(), stops)
	}
}
