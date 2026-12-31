//go:build integration

package project

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/mailoutbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/mail"
	"github.com/mutex-solutions/proxcloud/internal/platform/message"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type vaultRelay struct {
	to   []string
	wire []string
	then func() // before the answer to the first mail
}

func (r *vaultRelay) Deliver(_ context.Context, e mailoutbox.Envelope) mailoutbox.Receipt {
	head, body, _ := strings.Cut(string(e.Wire()), "\r\n\r\n")
	text, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(body, "\r\n", ""))
	if err != nil {
		panic(err)
	}
	r.to, r.wire = append(r.to, e.To()), append(r.wire, head+string(text))
	if then := r.then; then != nil {
		r.then = nil
		then()
	}
	return mailoutbox.Receipt{Delivery: mailoutbox.RelayAccepted, Stage: mailoutbox.StageReply, Class: mailoutbox.ClassOK}
}

// The administrators of a project get one mail for each threshold of a login, and none about one that is gone, or once they do
// not administer the project any more.
func TestVaultLoginReminders(t *testing.T) {
	ctx := t.Context()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("vault"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(context.Background()) })
	must := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	v, g, owner, _ := runtimeFixture()
	if _, err := resolveVaultBinding(ctx, g, g, g.target, owner, true); err != nil {
		t.Fatal(err)
	}
	v.db, v.bindings = db, vaultBindingStore{db}
	v.quota = func(ctx context.Context, id string, site vaultSite) (*vaultQuota, error) {
		return loadVaultQuota(ctx, db, id, site)
	}
	row := g.row
	must(db.C("vault_bindings").InsertOne(ctx, row))
	item := vaultRandomID()
	must(db.C("vault_inventory").InsertOne(ctx, map[string]any{"id": row.ID, "binding": row.Namespace, "secrets": map[string]vaultSlot{"orders/db": {ID: item}}, "keys": map[string]vaultSlot{}}))
	region := map[string]any{"az1": map[string]any{}}
	must(db.C("externalService").InsertOne(ctx, externalservice.ExternalService{ID: "store", Type: externalservice.TypeCloud, Status: externalservice.StatusPrivate, Config: map[string]any{
		"provider": "vault", "platformInstallationId": owner.Installation, "services": map[string]any{"vault": map[string]any{"az1": true}}, "region": "az1", "regions": region, externalservice.AttachPolicyKey: false}}))
	must(db.C("externalService").InsertOne(ctx, externalservice.ExternalService{ID: "site", Type: externalservice.TypeCloud, Status: externalservice.StatusPrivate, Config: map[string]any{"provider": "proxmox", "region": "az1", "regions": region}}))
	must(db.C("platformInstallation").InsertOne(ctx, map[string]any{"id": owner.Installation, "serviceId": "site"}))
	project := Project{ID: vaultProjectID, Name: "Shop", OrganizationID: owner.Organization, Status: StatusEnabled,
		Services: []any{map[string]any{"serviceId": "store", "provider": "vault", "region": "az1"}, map[string]any{"serviceId": "site", "provider": "proxmox", "region": "az1"}}}
	projects, members := db.C("project"), db.C("organization_members")
	for sub, role := range map[string]string{"ann": rbac.RoleAdmin, "bob": rbac.RoleMember, "cat": rbac.RoleMember, "eve": rbac.RoleAdmin} {
		must(members.InsertOne(ctx, org.Member{ID: sub, OrganizationID: owner.Organization, Sub: sub, Roles: []string{role}}))
		must(db.C("users").InsertOne(ctx, user.User{ID: sub, Sub: sub, Email: sub + "@example.invalid"}))
	}
	// Ann is an administrator of the organization, Bob owns the project, Cat only works in it, and Eve is not in it.
	project.Memberships = []Membership{{Sub: "ann", Role: RoleMember}, {Sub: "bob", Role: RoleOwner}, {Sub: "cat", Role: RoleMember}}
	must(projects.InsertOne(ctx, project))

	keys, err := textcrypt.NewBlobKeys("fixture", map[string]string{"fixture": strings.Repeat("test-only-", 4)})
	if err != nil {
		t.Fatal(err)
	}
	outbox := mailoutbox.New(db, keys)
	if err := outbox.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	templates := message.NewRepo(db)
	message.SeedSystemTemplates(ctx, templates, nil)
	esSvc := externalservice.NewService(externalservice.NewRepo(db), nil)
	h := Handler{cloud: cloud.NewRepo(db), vaultProvider: &v, esSvc: esSvc, consoleURL: "https://portal.example.invalid",
		svc: NewService(NewRepo(db), nil, nil, user.NewRepo(db), nil), policy: NewPolicy(org.NewPolicy(org.NewRepo(db)))}
	gateway := mail.Config{}
	h.SetVaultReminders(outbox, mail.NewService(func(ctx context.Context, key string, vars map[string]any) (string, string, bool, error) {
		r, ok, err := templates.Render(ctx, key, vars)
		return r.Title, r.Body, ok, err
	}, nil, "Example", nil), func(context.Context) (mail.Config, error) {
		if !gateway.Enabled() {
			return gateway, context.DeadlineExceeded
		}
		return gateway, nil
	})
	relay := &vaultRelay{}
	h.vaultMail.transport = relay

	const day = 24 * time.Hour
	start := time.Now().UTC().Truncate(time.Second)
	logins := db.C(vaultLoginTable)
	issue := func(name string, expires time.Time) vaultLogin {
		l := vaultLogin{ID: vaultRandomID(), Scope: row, Epoch: appEpoch(&project), Name: name, Path: "orders/db", Item: item, Credential: vaultRandomID(), Days: 90,
			State: loginActive, Role: "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa", Accessor: "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb", Expires: expires}
		must(logins.InsertOne(ctx, l))
		return l
	}
	pass := func(at time.Time, want ...string) {
		t.Helper()
		relay.to, relay.wire = nil, nil
		h.remindVaultLogins(ctx, func() time.Time { return at })
		slices.Sort(relay.to)
		if !slices.Equal(relay.to, want) {
			t.Errorf("mailed %v, want %v", relay.to, want)
		}
	}
	const ann, bob = "ann@example.invalid", "bob@example.invalid"
	orders := issue("orders", start.Add(20*day))
	pass(start.Add(7 * day)) // no mail server: nothing is lost
	gateway = mail.Config{Host: "relay.invalid", From: "Portal <portal@example.invalid>"}
	pass(start)
	pass(start.Add(6*day), ann, bob)
	for _, wire := range relay.wire {
		if !strings.Contains(wire, "Application login orders of project Shop expires soon") || !strings.Contains(wire, orders.Expires.Format("2 January 2006, 15:04")+" UTC") ||
			!strings.Contains(wire, "https://portal.example.invalid/p/"+vaultProjectID+"/vault") {
			t.Errorf("the mail: %s", wire)
		}
		for _, private := range []string{"orders/db", orders.ID, orders.Credential, orders.Role, orders.Accessor, item, row.Namespace.Path} {
			if strings.Contains(wire, private) {
				t.Error("the mail names", private)
			}
		}
	}
	pass(start.Add(6 * day))
	pass(start.Add(18 * day))
	pass(start.Add(19*day), ann, bob)
	pass(start.Add(20*day - time.Minute))
	pass(start.Add(21 * day))

	// Another credential is another generation. What changed after it was queued counts: the first mail is on its way when the rest
	// stops being due.
	next := issue("reports", start.Add(10*day))
	pass(start, ann, bob)
	next.Credential = vaultRandomID()
	must(logins.Replace(ctx, next.ID, next))
	pass(start, ann, bob)

	one := func(name string, change func(l vaultLogin), undo func()) {
		t.Helper()
		l := issue(name, start.Add(10*day))
		relay.then = func() { change(l) }
		relay.to = nil
		h.remindVaultLogins(ctx, func() time.Time { return start })
		if len(relay.to) != 1 {
			t.Errorf("%s: %d mails, want the one before it", name, len(relay.to))
		}
		var suppressed int
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM mail_outbox WHERE state='suppressed'`).Scan(&suppressed); err != nil || suppressed != 1 {
			t.Errorf("%s: %d suppressed %v", name, suppressed, err)
		}
		pass(start)
		undo()
		must(logins.DeleteByID(ctx, l.ID))
		if _, err := db.Pool.Exec(ctx, `UPDATE mail_outbox SET state='expired' WHERE state='suppressed'`); err != nil {
			t.Fatal(err)
		}
	}
	none := func() {}
	one("revoke", func(l vaultLogin) { l.State = loginBlocked; must(logins.Replace(ctx, l.ID, l)) }, none)
	one("replacement", func(l vaultLogin) { l.ReplacedBy = vaultRandomID(); must(logins.Replace(ctx, l.ID, l)) }, none)
	one("transfer", func(vaultLogin) {
		must(projects.SetByID(ctx, project.ID, pgdoc.M{"vaultTransferId": "moved"}, nil))
	}, func() { must(projects.SetByID(ctx, project.ID, pgdoc.M{"vaultTransferId": ""}, nil)) })
	one("administrators", func(vaultLogin) {
		must(members.SetByID(ctx, "ann", pgdoc.M{"roles": []string{rbac.RoleMember}}, nil))
		must(members.DeleteByID(ctx, "bob"))
	}, none)
}
