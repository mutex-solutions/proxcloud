// Command s3-meter replays trusted HAProxy stdout and reports measured usage.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "s3-meter:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	const usage = "usage: s3-meter replay -provider ID < gateway.ndjson | collect -provider ID -source NAME -spool DIR | report -provider ID -month YYYY-MM | reconcile -provider ID -month YYYY-MM -requests-a N -requests-b N -gateway-response-bytes N"
	if len(args) == 0 || (args[0] != "replay" && args[0] != "report" && args[0] != "collect" && args[0] != "reconcile") {
		return errors.New(usage)
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	provider := flags.String("provider", "", "managed gateway's external service ID")
	var month *string
	var spool, source string
	if args[0] == "collect" {
		flags.StringVar(&spool, "spool", "", "trusted directory of complete numbered segments")
		flags.StringVar(&source, "source", "", "stable source identifier, unique within provider")
	}
	var expected s3meter.Counters
	if args[0] == "reconcile" {
		flags.Int64Var(&expected.RequestsA, "requests-a", -1, "independent class A count")
		flags.Int64Var(&expected.RequestsB, "requests-b", -1, "independent class B count")
		flags.Int64Var(&expected.GatewayResponseBytes, "gateway-response-bytes", -1, "independent successful GET HAProxy %B sum, not payload bytes")
	}
	if args[0] == "report" || args[0] == "reconcile" {
		month = flags.String("month", "", "UTC usage month in YYYY-MM")
	}
	if err := flags.Parse(args[1:]); err != nil || *provider == "" || flags.NArg() != 0 || (args[0] == "collect" && (spool == "" || source == "")) {
		return errors.New(usage)
	}
	var start time.Time
	if month != nil {
		var err error
		if start, err = s3meter.ParseMonth(*month); err != nil {
			return err
		}
	}
	if args[0] == "reconcile" && (expected.RequestsA < 0 || expected.RequestsB < 0 || expected.GatewayResponseBytes < 0) {
		return errors.New("all three independent nonnegative counters are required")
	}
	dsn := os.Getenv("S3_METER_POSTGRES_DSN")
	if dsn == "" {
		return errors.New("S3_METER_POSTGRES_DSN is required")
	}
	db, err := pgdoc.ConnectWith(ctx, dsn, pgdoc.PoolOptions{MaxConns: 2})
	if err != nil {
		return errors.New("could not connect to the portal PostgreSQL primary")
	}
	defer db.Close(ctx)
	enc := json.NewEncoder(out)
	if args[0] == "reconcile" {
		ledger, err := s3meter.ForProvider(ctx, db, *provider)
		if err != nil {
			return err
		}
		p, err := ledger.PreviewMonth(ctx, *month)
		if err != nil {
			return err
		}
		comparison, err := p.Compare(expected)
		if err != nil {
			return err
		}
		if err := enc.Encode(comparison); err != nil {
			return err
		}
		if !comparison.CountersMatch {
			return errors.New("observed counters differ from independent totals")
		}
		return nil
	}
	ledger, err := s3meter.Open(ctx, db, *provider)
	if err != nil {
		return err
	}
	if args[0] == "collect" {
		return ledger.Collect(ctx, source, spool, func(c s3meter.Checkpoint) error { return enc.Encode(c) })
	}
	if month != nil {
		report, err := ledger.Monthly(ctx, start)
		if err != nil {
			return err
		}
		return enc.Encode(report)
	}
	result, err := ledger.Replay(ctx, in)
	return errors.Join(err, enc.Encode(result))
}
