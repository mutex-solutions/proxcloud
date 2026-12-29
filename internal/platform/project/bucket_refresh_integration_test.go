//go:build integration

package project

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// An upload through the portal writes the bucket's row when it ends, and has read it when it began. What was recorded in
// between stays: without it the charge would bill the time after an emptying at the size from before.
func TestBucketRefreshKeepsLaterChanges(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("bucket"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testcontainers.TerminateContainer(pgc) }()
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	h := &Handler{cloud: cloud.NewRepo(db)}
	begun, err := h.cloud.Insert(ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "s3", Region: "r1", ExternalID: "b1", Type: "BUCKET",
		Data: map[string]any{"name": "b1", "sizeInBytes": 100.0, "objectCount": 1.0}})
	if err != nil {
		t.Fatal(err)
	}
	emptied := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	meanwhile := *begun
	meanwhile.Data = map[string]any{"name": "b1", "sizeInBytes": 0.0, "objectCount": 0.0, "objectLockEnabled": true,
		"pastUsage": []any{map[string]any{"until": emptied, "sizeInBytes": 100.0, "objectCount": 1.0}}}
	if _, err := h.cloud.Insert(ctx, &meanwhile); err != nil {
		t.Fatal(err)
	}

	paused, release := make(chan struct{}), make(chan struct{})
	var read atomic.Int32
	now := time.Now().UTC()
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", now.Format(http.TimeFormat))
		switch strings.TrimPrefix(r.URL.Path, "/rustfs/admin/v3/") {
		case "info-canned-policy":
			fmt.Fprint(w, `{"policy":{"Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::b1"]}]}}`)
		case "quota/b1":
			fmt.Fprint(w, `{"quota":null}`)
		case "datausageinfo":
			switch read.Add(1) {
			case 1:
				fmt.Fprintf(w, `{"buckets_usage":{"b1":{"size":1,"objects_count":1,"usage_value_state":"certified","usage_certification":{"certified_at":{"secs_since_epoch":%d}}}}}`, now.Unix()-3600)
			case 2:
				fmt.Fprint(w, `{"buckets_usage":{"b1":{"size":21474836490,"objects_count":2,"usage_value_state":"observed"}}}`)
			default:
				fmt.Fprintf(w, `{"buckets_usage":{"b1":{"size":10,"objects_count":1,"usage_value_state":"certified","usage_certification":{"certified_at":{"secs_since_epoch":%d}}}}}`, now.Unix()-60)
			}
		case "info":
			up := 600
			switch read.Load() {
			case 1:
				up = 7200
			case 2:
				close(paused)
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}
			fmt.Fprintf(w, `{"info":{"servers":[{"state":"online","uptime":%d}]}}`, up)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer store.Close()
	cc, err := client.NewRustFS(ctx, client.ObjectStoreConfig{S3Endpoint: store.URL, Region: "r1", AdminAccessKey: "AK", AdminSecretKey: "SK", RGWUID: "pc-p1"})
	if err != nil {
		t.Fatal(err)
	}
	h.refreshBucketCache(ctx, cc, begun)

	row, err := h.cloud.FindByID(ctx, begun.ID)
	if err != nil || row == nil {
		t.Fatal(row, err)
	}
	if row.Data["objectLockEnabled"] != true {
		t.Fatalf("usage refresh lost the last known object lock setting: %v", row.Data)
	}
	past, _ := row.Data["pastUsage"].([]any)
	if len(past) != 2 {
		t.Fatalf("pastUsage %v, want the emptying and the time it was empty", past)
	}
	first, second := past[0].(map[string]any), past[1].(map[string]any)
	if first["until"] != emptied || first["sizeInBytes"] != 100.0 || second["sizeInBytes"] != 0.0 || row.Data["sizeInBytes"] != 1.0 {
		t.Errorf("pastUsage %v, size %v", past, row.Data["sizeInBytes"])
	}

	// A has the store's old size plus ten bytes. B sees a new count while A waits for /info.
	// The new count must never certify A's earlier read, even if both writers use the same updatedAt.
	other := &Handler{cloud: cloud.NewRepo(db)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.refreshBucketCache(ctx, cc, begun)
	}()
	select {
	case <-paused:
	case <-done:
		t.Fatal("first handler did not reach /info")
	}
	other.refreshBucketCache(ctx, cc, row)
	close(release)
	<-done
	stored, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || stored == nil {
		t.Fatal(stored, err)
	}
	bill, err := billingresource.NewBucketProvider().GetBillingInformation(ctx, billingapi.BillingContext{}, stored)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Data["sizeInBytes"] != 10.0 || stored.Data["usageCountedAt"] != float64(now.Unix()-60) || bill[0].Values["size_gb"] != 1.0 {
		t.Errorf("late read overwrote the count: %v, bill %v", stored.Data, bill[0].Values)
	}

	t.Run("store removed during upload", func(t *testing.T) {
		bucket := &cloud.CloudResource{ProjectID: "p1", ServiceID: "removed", Region: "r1", ExternalID: "b1", Type: cloud.TypeBucket,
			Data: map[string]any{"name": "b1", "sizeInBytes": 0.0}}
		late, err := h.cloud.Insert(ctx, bucket)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.cloud.DeleteAndArchive(ctx, late, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		// Neither the portal refresh nor a late upsert may write to a replacement of the same name.
		refresh := func() {
			h.refreshBucketCache(ctx, cc, late)
			late.Data = map[string]any{"sizeInBytes": 10.0}
			if _, err := h.cloud.Upsert(ctx, late, client.KeepLastUsage); !errors.Is(err, cloud.ErrRowGone) {
				t.Fatalf("late upsert: %v, want ErrRowGone", err)
			}
		}
		refresh()
		if got, err := h.cloud.FindByServiceIDAndExternalID(ctx, bucket.ServiceID, bucket.ExternalID); err != nil || got != nil {
			t.Fatalf("late refresh recreated the bucket: %v %v", got, err)
		}
		if _, err := h.cloud.Insert(ctx, bucket); err != nil {
			t.Fatal(err)
		}
		refresh()
		if got, err := h.cloud.FindByServiceIDAndExternalID(ctx, bucket.ServiceID, bucket.ExternalID); err != nil || got == nil || got.Data["sizeInBytes"] != 0.0 {
			t.Errorf("late refresh overwrote the replacement: %v %v", got, err)
		}
	})
}
