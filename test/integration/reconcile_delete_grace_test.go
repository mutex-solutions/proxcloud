//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
)

// overlapProv is a provider with the vanish grace of the database and cluster providers, whose list is taken before
// onList runs: what is done while a refresh is under way, between its list and its read of the rows.
type overlapProv struct {
	list   []cloud.CloudResource
	onList func()
}

func (p *overlapProv) Type() string               { return cloud.TypeDatabaseCluster }
func (p *overlapProv) ProjectID() string          { return "proj1" }
func (p *overlapProv) VanishGrace() time.Duration { return 2 * time.Minute }
func (p *overlapProv) List(context.Context) ([]cloud.CloudResource, error) {
	snapshot := append([]cloud.CloudResource(nil), p.list...)
	if then := p.onList; then != nil {
		p.onList = nil
		then()
	}
	return snapshot, nil
}

func overlapRes(extID string) cloud.CloudResource {
	return cloud.CloudResource{ExternalID: extID, ProjectID: "proj1", Type: cloud.TypeDatabaseCluster, Region: "r1",
		Data: map[string]any{"database": map[string]any{"id": extID}}}
}

// #780: the grace keeps a row younger than two minutes that a list does not hold. It must keep a row a create has
// just written, and must not keep, or write back, a row a delete has just archived. Both happen while a refresh is
// under way: the refresh's list holds the deleted database and not the created one.
func TestReconcileGraceKeepsACreateAndNotADelete(t *testing.T) {
	ctx := context.Background()
	repo := cloud.NewRepo(freshPG(t))
	young := time.Now().UTC().Add(-30 * time.Second)
	doomed := overlapRes("db-deleted")
	doomed.ServiceID, doomed.CreatedAt, doomed.UpdatedAt = "svc1", &young, &young
	deleted, err := repo.Insert(ctx, &doomed)
	if err != nil {
		t.Fatal(err)
	}

	var created *cloud.CloudResource
	p := &overlapProv{list: []cloud.CloudResource{overlapRes("db-deleted")}}
	p.onList = func() {
		if err := repo.DeleteAndArchive(ctx, deleted, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		fresh := overlapRes("db-created")
		fresh.ServiceID, fresh.CreatedAt, fresh.UpdatedAt = "svc1", &now, &now
		if created, err = repo.Insert(ctx, &fresh); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := providers.Reconcile(ctx, p, repo, "svc1", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	// A second refresh whose list still lags: the deleted database is listed (its Application is not gone yet) and the
	// created one is now on the cluster.
	p.list = []cloud.CloudResource{overlapRes("db-deleted"), overlapRes("db-created")}
	if _, err := providers.Reconcile(ctx, p, repo, "svc1", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	// A third once the deleted database is gone from the cluster.
	p.list = []cloud.CloudResource{overlapRes("db-created")}
	if _, err := providers.Reconcile(ctx, p, repo, "svc1", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	if row, err := repo.FindByServiceIDAndExternalID(ctx, "svc1", "db-deleted"); err != nil || row != nil {
		t.Errorf("the deleted database after the refreshes: %+v (%v), want no row", row, err)
	}
	if row, err := repo.FindByServiceIDAndExternalID(ctx, "svc1", "db-created"); err != nil || row == nil || row.ID != created.ID {
		t.Errorf("the created database after the refreshes: %+v (%v), want its row under the id its create wrote, %s", row, err, created.ID)
	}
}

// A delete takes the row away and writes its history in one commit, so a refresh that finds no row finds the history
// its recreate guard reads. Written apart, a refresh reading between the two found neither and wrote the row back from
// a list taken before the delete; the grace then kept that row two minutes. The window is two statements wide, so the
// check runs many deletes, each watched by a reader.
func TestDeleteAndArchiveIsOneCommit(t *testing.T) {
	ctx := context.Background()
	repo := cloud.NewRepo(freshPG(t))
	before := time.Now().UTC().Add(-time.Minute)
	for i := range 100 {
		r := overlapRes(fmt.Sprintf("db-%d", i))
		r.ServiceID = "svc1"
		row, err := repo.Insert(ctx, &r)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- repo.DeleteAndArchive(ctx, row, time.Now().UTC()) }()
		for {
			cur, err := repo.FindByServiceIDAndExternalID(ctx, "svc1", r.ExternalID)
			if err != nil {
				t.Fatal(err)
			}
			if cur != nil {
				continue
			}
			if archived, err := repo.WasUserDeletedAfter(ctx, "svc1", r.ExternalID, &before); err != nil || !archived {
				t.Fatalf("delete %d: the row was gone and its history not written yet (%v)", i, err)
			}
			break
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
