//go:build integration

package project

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/observability"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"go.opentelemetry.io/otel/trace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestCreateAttemptTraces(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	db, jobs := serverJobDB(ctx, t, map[string]int{"project-canary": 1})
	pve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer pve.Close()
	h := serverJobHandler(ctx, t, db, jobs, pve.URL)
	runner := &ServerJobRunner{Jobs: jobs, Handler: h, Lease: time.Minute}
	queueServerJob(ctx, t, h, "project-canary", "server-canary")
	if _, err := jobs.Enqueue(ctx, durablejobs.LoadBalancerCreate, "lb-canary", []byte(`{}`), 2); err != nil {
		t.Fatal(err)
	}
	// An unreadable journal makes the image attempt return an error. Expire the
	// test job's lease below to exercise a second attempt of the same job.
	if _, err := db.C("pveImageBuild").InsertOne(ctx, pgdoc.M{"_id": "image-canary", "State": "error-canary"}); err != nil {
		t.Fatal(err)
	}
	imageID, err := jobs.Enqueue(ctx, durablejobs.ImageCreate, "image-canary", []byte(`{"buildId":"image-canary"}`), 2)
	if err != nil {
		t.Fatal(err)
	}

	batches := make(chan []byte, 10)
	otlp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		batches <- body
		w.WriteHeader(http.StatusOK)
	}))
	defer otlp.Close()
	log := slog.New(slog.DiscardHandler)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", otlp.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_SDK_DISABLED", "false")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	if err := observability.InitTracing(ctx, "test", log); err != nil {
		t.Fatal(err)
	}
	defer func() {
		flush, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		observability.Shutdown(flush)
	}()
	// Even an inherited recording span does not parent a create attempt.
	ctx, parent := observability.Start(ctx, "test caller", trace.WithNewRoot())
	parent.End()
	for _, wantError := range []bool{false, false, true, true} {
		run := runner.RunOnce
		if wantError { // the image
			run = runner.RunImageOnce
		}
		if did, err := run(ctx); !did || (err != nil) != wantError {
			t.Fatalf("claimed=%v error=%v; want claimed, error=%v", did, err != nil, wantError)
		}
		if wantError {
			if _, err := db.Pool.Exec(ctx, "UPDATE durable_job SET lease_until=clock_timestamp() WHERE id=$1", imageID); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, run := range []func(context.Context) (bool, error){runner.RunOnce, runner.RunImageOnce} {
		if did, err := run(ctx); did || err != nil {
			t.Fatal("expected an empty poll")
		}
	}
	flush, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	observability.Shutdown(flush)

	roots := map[string]int{}
	seenIDs := map[string]bool{}
	var clientSpans []*tracepb.Span
	var serverRoot *tracepb.Span
	for len(batches) > 0 {
		body := <-batches
		if bytes.Contains(body, []byte("-canary")) || bytes.Contains(body, []byte(imageID)) {
			t.Fatal("create spans leaked job data")
		}
		var upload collector.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &upload); err != nil {
			t.Fatal(err)
		}
		for _, rs := range upload.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, span := range ss.Spans {
					if span.Kind == tracepb.Span_SPAN_KIND_CLIENT {
						clientSpans = append(clientSpans, span)
						continue
					}
					if span.Name == "server create" {
						serverRoot = span
					}
					if len(span.ParentSpanId) != 0 || len(span.TraceId) != 16 || seenIDs[string(span.TraceId)] ||
						(span.Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR) != (span.Name == "image create") || span.Status.GetMessage() != "" {
						t.Fatalf("%s: invalid root or status", span.Name)
					}
					seenIDs[string(span.TraceId)] = true
					roots[span.Name]++
				}
			}
		}
	}
	if len(roots) != 4 || roots["server create"] != 1 || roots["load balancer create"] != 1 || roots["image create"] != 2 || roots["test caller"] != 1 {
		t.Fatalf("unexpected create attempt spans: %v", roots)
	}
	if len(clientSpans) == 0 {
		t.Fatal("claimed server did not trace its Proxmox calls")
	}
	for _, span := range clientSpans {
		if !bytes.Equal(span.ParentSpanId, serverRoot.SpanId) || !bytes.Equal(span.TraceId, serverRoot.TraceId) {
			t.Fatal("Proxmox call did not inherit the create attempt")
		}
	}
}
