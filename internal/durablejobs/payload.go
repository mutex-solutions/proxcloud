package durablejobs

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"time"
)

var ErrNewerPayload = errors.New("durable job payload needs a newer worker")

// DecodePayload checks the version before applying this release's field types:
// a later version may have changed those too. Unversioned kinds pass zero.
// Never return a JSON error: it can quote the payload.
func DecodePayload(raw []byte, dst any, maxVersion int) error {
	var header *struct {
		Version int `json:"version"`
	}
	if json.Unmarshal(raw, &header) != nil || header == nil || header.Version < 0 {
		return ErrPayload
	}
	if header.Version > maxVersion {
		return ErrNewerPayload
	}
	err := json.Unmarshal(raw, dst, json.RejectUnknownMembers(true))
	// Strict decoding stops at the first unknown name. Check the remaining
	// known fields before treating this as a compatible extension.
	if errors.Is(err, json.ErrUnknownName) && json.Unmarshal(raw, dst) == nil {
		return ErrNewerPayload
	}
	if err != nil {
		return ErrPayload
	}
	return nil
}

const (
	waitingForWorker = "waiting_for_newer_worker"
	PayloadTimeout   = "newer_worker_timeout"
)

// PayloadFailure returns a fixed code and a delay (zero means terminal). Use
// the primary's clock and the acquisition epoch: a deferral refunds the attempt
// but never rolls back the epoch. Only log the first wait, not every poll.
func (j *Job) PayloadFailure(err error, log *slog.Logger) (string, time.Duration) {
	if !errors.Is(err, ErrNewerPayload) {
		return "invalid_payload", 0
	}
	if log == nil {
		log = slog.Default()
	}
	remaining := 24*time.Hour - j.ageAtClaim
	if remaining <= 0 {
		// Cleanup can take several claims after the wait ends.
		if j.LastError == "" || j.LastError == waitingForWorker {
			log.Warn("durable job still needs a newer worker after 24 hours", "id", j.ID, "kind", j.Kind)
		}
		return PayloadTimeout, 0
	}
	delay := min(Backoff(int(j.Epoch)+4), 5*time.Minute, remaining)
	if j.LastError != waitingForWorker {
		log.Warn("durable job deferred for a newer worker", "id", j.ID, "kind", j.Kind, "delay", delay)
	}
	return waitingForWorker, delay
}

// RejectPayload is for workers with no failure receipt to write.
func (j *Job) RejectPayload(ctx context.Context, store interface {
	Defer(context.Context, *Job, time.Duration, string) error
	Fail(context.Context, *Job, time.Duration, bool, string) error
}, log *slog.Logger, err error) error {
	code, delay := j.PayloadFailure(err, log)
	if delay > 0 {
		return store.Defer(ctx, j, delay, code)
	}
	return store.Fail(ctx, j, 0, true, code)
}
