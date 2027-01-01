package metal_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestMetalHostPlacement(t *testing.T) {
	ctx, db := metalDB(t)
	s := metal.New(db)
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	add := func(n int, provider, node, state string, closed bool, conflict string) string {
		t.Helper()
		id := metalEnroll(t, ctx, s, n).ID
		_, err := db.Pool.Exec(ctx, `INSERT INTO metal_hosts
			(machine_id,service_id,node,address,state,closed,created_at,created_by,updated_at)
			VALUES ($1,$2,$3,'192.0.2.1',$4,$5,now(),'operator',now())`, id, provider, node, state, closed)
		var pgerr *pgconn.PgError
		if conflict == "" && err != nil || conflict != "" && (!errors.As(err, &pgerr) || pgerr.Code != "23505" || pgerr.ConstraintName != conflict) {
			t.Fatalf("insert %s/%s: %v, want constraint %q", provider, node, err, conflict)
		}
		return id
	}
	hold := func(provider, want string) {
		t.Helper()
		if id, err := s.BlockingProvider(ctx, provider); err != nil || id != want {
			t.Fatalf("hold on %s: %q, %v; want %q", provider, id, err, want)
		}
	}
	add(1, "a", "pve4", "cancelled", false, "")
	hold("a", "")
	id := add(2, "a", "pve4", "joining", true, "")
	add(3, "a", "pve5", "checking", false, "metal_host_active")
	add(4, "a", "pve4", "open", false, "metal_host_node")
	other := add(5, "b", "pve4", "checking", false, "")
	for range 2 {
		if err := s.Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	hold("a", id)
	hold("b", other)
	if names, err := s.ClosedNodes(ctx, "b"); err != nil || len(names) != 0 {
		t.Fatalf("another provider: %v, %v", names, err)
	}
	// An uncommitted change in the caller's transaction must not admit a VM.
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := db.Tx(ctx)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE metal_hosts SET closed=false WHERE machine_id=$1`, id); err != nil {
			return err
		}
		if names, err := s.ClosedNodes(ctx, "a"); err != nil || !slices.Equal(names, []string{"pve4"}) {
			t.Errorf("committed gate: %v, %v", names, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if names, err := s.ClosedNodes(ctx, "a"); err != nil || len(names) != 0 {
		t.Fatalf("after commit: %v, %v", names, err)
	}
	hold("a", id)
	if _, err := db.Pool.Exec(ctx, `UPDATE metal_hosts SET state='open', closed=true WHERE machine_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	hold("a", id)
	if _, err := db.Pool.Exec(ctx, `UPDATE metal_hosts SET closed=false WHERE machine_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	hold("a", "")
}

func TestClosedNodesOnProviderReads(t *testing.T) {
	ctx, db := metalDB(t)
	providers := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test"))
	providers.ClosedNodes = func(_ context.Context, id string) ([]string, error) { return []string{id}, nil }
	for _, id := range []string{"a", "b"} {
		if _, err := db.C("externalService").InsertOne(ctx, pgdoc.M{"_id": id, "type": externalservice.TypeCloud, "config": pgdoc.M{"provider": "proxmox"}}); err != nil {
			t.Fatal(err)
		}
	}
	one, err := providers.Get(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	all, err := providers.List(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("List: %d providers, %v", len(all), err)
	}
	clouds, err := providers.ListByType(ctx, externalservice.TypeCloud)
	if err != nil || len(clouds) != 2 {
		t.Fatalf("ListByType: %d providers, %v", len(clouds), err)
	}
	for _, es := range append(append(all, clouds...), *one) {
		read := es.PVEConfig().ClosedNodes
		if read == nil {
			t.Fatal("missing provider callback")
		}
		if names, err := read(ctx); err != nil || !slices.Equal(names, []string{es.ID}) {
			t.Fatalf("provider %s: %v, %v", es.ID, names, err)
		}
	}
}
