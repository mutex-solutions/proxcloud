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
	"strings"
	"syscall"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "s3-meter:", err)
		os.Exit(1)
	}
}

func openPrimary(ctx context.Context) (*pgdoc.DB, error) {
	dsn := os.Getenv("S3_METER_POSTGRES_DSN")
	if dsn == "" {
		return nil, errors.New("S3_METER_POSTGRES_DSN is required")
	}
	db, err := pgdoc.ConnectWith(ctx, dsn, pgdoc.PoolOptions{MaxConns: 2})
	if err != nil {
		return nil, errors.New("could not connect to the portal PostgreSQL primary")
	}
	return db, nil
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "draft", "capture-owners", "export-counters", "export-owners":
			return archiveCommand(ctx, args[0], args[1:], out)
		}
	}
	if len(args) > 0 && args[0] == "publish" {
		flags := flag.NewFlagSet("publish", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		topic := flags.String("topic", "", "dedicated metering topic (partition 0)")
		archive := flags.String("archive", "", "private archive directory")
		spool := flags.String("spool", "", "private collector spool on the same filesystem")
		resume := flags.Bool("offset", false, "recover and print the next broker offset without reading stdin")
		if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 || *topic == "" || *archive == "" || *spool == "" {
			return errors.New("usage: s3-meter publish -topic NAME -archive DIR -spool DIR [-offset]")
		}
		if *resume {
			in = nil
		}
		next, err := s3meter.Publish(ctx, *topic, *archive, *spool, in)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, next)
		return err
	}
	const usage = "usage: s3-meter publish -topic NAME -archive DIR -spool DIR [-offset] | replay -provider ID < gateway.ndjson | collect -provider ID -source NAME -spool DIR | report -provider ID -month YYYY-MM | reconcile -provider ID -month YYYY-MM -requests-a N -requests-b N -gateway-response-bytes N | capture-owners -provider ID -month YYYY-MM -out NEW_FILE | export-counters -provider ID -month YYYY-MM -source NAME -requests FILE -deliveries FILE -out NEW_FILE | export-owners -provider ID -month YYYY-MM -counters FILE -before FILE -after FILE -out NEW_FILE | draft -provider ID -month YYYY-MM -counters FILE -owners FILE -out NEW_FILE | check-draft -provider ID -month YYYY-MM < draft.json | authorize -provider ID -month YYYY-MM -payer ID -plan ID | seal -provider ID < signed-envelope.json | post -provider ID -month YYYY-MM -seal SHA256 -payer ID -plan ID | approve -provider ID -month YYYY-MM -seal SHA256 -payer ID -plan ID | no-charge -provider ID -month YYYY-MM -payer ID -reason TEXT | settlements -provider ID"
	if len(args) == 0 || (args[0] != "replay" && args[0] != "report" && args[0] != "collect" && args[0] != "reconcile" && args[0] != "seal" && args[0] != "post" && args[0] != "authorize" && args[0] != "check-draft" && args[0] != "approve" && args[0] != "no-charge" && args[0] != "settlements") {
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
	var digest, payer, plan, reason string
	if args[0] == "post" || args[0] == "approve" {
		flags.StringVar(&digest, "seal", "", "exact confirmed month evidence digest")
	}
	if args[0] == "no-charge" {
		flags.StringVar(&payer, "payer", "", "billing profile")
		flags.StringVar(&reason, "reason", "", "why nothing is charged for the month")
	}
	if args[0] == "post" || args[0] == "authorize" || args[0] == "approve" {
		flags.StringVar(&payer, "payer", "", "billing profile")
		flags.StringVar(&plan, "plan", "", "explicit assigned S3 plan")
	}
	if args[0] == "report" || args[0] == "reconcile" || args[0] == "post" || args[0] == "authorize" || args[0] == "check-draft" || args[0] == "approve" || args[0] == "no-charge" {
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
	if args[0] == "approve" && (digest == "" || payer == "" || plan == "") {
		return errors.New("approve requires a confirmed seal, payer and plan")
	}
	if args[0] == "no-charge" && (payer == "" || strings.TrimSpace(reason) == "") {
		return errors.New("no-charge requires a payer and a reason")
	}
	if args[0] == "post" && (digest == "" || payer == "" || plan == "" || os.Getenv("PROXCLOUD_BILLING_PROVIDER") != "native") {
		return errors.New("post requires an explicit native billing provider, confirmed seal, payer and plan")
	}
	if args[0] == "authorize" && (payer == "" || plan == "" || os.Getenv("PROXCLOUD_BILLING_PROVIDER") != "native") {
		return errors.New("authorize requires an explicit native billing provider, payer and plan")
	}
	db, err := openPrimary(ctx)
	if err != nil {
		return err
	}
	defer db.Close(ctx)
	enc := json.NewEncoder(out)
	// These work on stored records only, also when the provider is gone.
	switch args[0] {
	case "settlements":
		all, err := billingjob.S3Settlements(ctx, db, *provider, "", "")
		if err != nil {
			return err
		}
		return enc.Encode(all)
	case "approve":
		if err := billingjob.ApproveS3Period(ctx, db, *provider, *month, digest, payer, plan); err != nil {
			return err
		}
		return enc.Encode(map[string]string{"month": *month, "payer": payer, "approvedEvidenceSHA256": digest})
	case "no-charge":
		if err := billingjob.WaiveS3Period(ctx, db, *provider, *month, payer, reason); err != nil {
			return err
		}
		return enc.Encode(map[string]string{"month": *month, "payer": payer, "noChargeReason": strings.TrimSpace(reason)})
	}
	if args[0] == "check-draft" {
		l, err := s3meter.ForProvider(ctx, db, *provider)
		if err != nil {
			return err
		}
		report, err := l.CheckDraft(ctx, *month, in)
		if err != nil {
			return err
		}
		if err := enc.Encode(report); err != nil {
			return err
		}
		if !report.LedgerFieldsMatch {
			return errors.New("draft differs from eligible ledger events")
		}
		return nil
	}
	if args[0] == "post" {
		l, err := s3meter.ForProvider(ctx, db, *provider)
		if err != nil {
			return err
		}
		id, err := billingjob.PostS3Period(ctx, db, l, *month, digest, payer, plan)
		if err != nil {
			return err
		}
		return enc.Encode(map[string]string{"billId": id, "month": *month, "evidenceSHA256": digest})
	}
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
	if args[0] == "seal" {
		p, err := ledger.Seal(ctx, in, os.Getenv("S3_METER_COUNTER_PUBLIC_KEY"), os.Getenv("S3_METER_OWNERSHIP_PUBLIC_KEY"))
		if err != nil {
			return err
		}
		return enc.Encode(p)
	}
	if args[0] == "authorize" {
		d, err := billingjob.AuthorizeS3Tariff(ctx, db, *provider, *month, payer, plan)
		if err != nil {
			return err
		}
		return enc.Encode(map[string]string{"month": *month, "plan": plan, "ruleSHA256": d})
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
