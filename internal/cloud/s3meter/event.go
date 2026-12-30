// Package s3meter replays trusted managed S3 gateway records into an operator-only
// usage ledger. It is separate from inventory size snapshots and invoice rating.
package s3meter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

const recordName = "s3_usage"
const gatewayTimeLayout = "02/Jan/2006:15:04:05 -0700" // HAProxy %trg

var (
	eventIDPattern = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
	bucketPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
)

type event struct {
	ID, Host, Bucket, Method, Scope string
	Started                         time.Time
	Status                          int
	BytesSent                       int64
}

// parse handles actual raw HAProxy stdout: startup notices and the other
// frontends' JSON share the stream. Only a versioned tenant record is eligible.
func parse(line []byte, host string) (event, bool, error) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return event{}, false, nil
	}
	var wire struct {
		Record    string `json:"record"`
		Version   int    `json:"version"`
		ID        string `json:"event_id"`
		Host      string `json:"host"`
		Bucket    string `json:"bucket"`
		Method    string `json:"method"`
		Scope     string `json:"scope"`
		StartedAt string `json:"started_at"`
		Status    int    `json:"status"`
		BytesSent *int64 `json:"bytes_sent"`
	}
	if err := json.Unmarshal(line, &wire); err != nil {
		return event{}, false, errors.New("invalid JSON gateway record")
	}
	if wire.Record != recordName {
		return event{}, false, nil
	}
	if wire.Version != 1 {
		return event{}, false, errors.New("unsupported S3 usage record version")
	}
	if wire.Status < 200 || wire.Status >= 300 || wire.Method == "OPTIONS" {
		return event{}, false, nil
	}
	// HAProxy renders unset variables as a dash. A service-root success
	// (ListBuckets) has no bucket; it cannot be attributed by this meter.
	if wire.Bucket == "-" || wire.Bucket == "" {
		return event{}, false, nil
	}
	if wire.Host != host {
		return event{}, false, errors.New("S3 usage host does not match selected provider")
	}
	if !eventIDPattern.MatchString(wire.ID) || !bucketPattern.MatchString(wire.Bucket) ||
		(wire.Scope != "bucket" && wire.Scope != "object") || wire.BytesSent == nil || *wire.BytesSent < 0 {
		return event{}, false, errors.New("invalid or incomplete S3 usage record")
	}
	switch wire.Method {
	case "GET", "HEAD", "PUT", "POST", "DELETE":
	default:
		return event{}, false, errors.New("invalid S3 usage method")
	}
	started, err := time.Parse(gatewayTimeLayout, wire.StartedAt)
	if err != nil || started.Year() < 1970 || !strings.HasSuffix(wire.StartedAt, " +0000") {
		return event{}, false, errors.New("invalid S3 request start time")
	}
	return event{wire.ID, wire.Host, wire.Bucket, wire.Method, wire.Scope,
		started.UTC(), wire.Status, *wire.BytesSent}, true, nil
}

type outcome struct{ inserted, attributed bool }

// ReplayResult accounts for the input lines, not for requests missing from the
// log archive. Unattributed is a subset of Inserted + Duplicates on this run.
type ReplayResult struct {
	Inserted     int64 `json:"inserted"`
	Duplicates   int64 `json:"duplicates"`
	Unattributed int64 `json:"unattributed"`
	Skipped      int64 `json:"skipped"`
}

func replay(ctx context.Context, r io.Reader, host string, save func(context.Context, event) (outcome, error)) (ReplayResult, error) {
	var result ReplayResult
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), 64*1024)
	for n := 1; scanner.Scan(); n++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		e, ok, err := parse(scanner.Bytes(), host)
		if err != nil {
			return result, fmt.Errorf("line %d: %w", n, err)
		}
		if !ok {
			result.Skipped++
			continue
		}
		out, err := save(ctx, e)
		if err != nil {
			return result, fmt.Errorf("line %d: %w", n, err)
		}
		if out.inserted {
			result.Inserted++
		} else {
			result.Duplicates++
		}
		if !out.attributed {
			result.Unattributed++
		}
	}
	return result, scanner.Err()
}
