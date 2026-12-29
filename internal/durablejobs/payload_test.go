package durablejobs

import (
	"bytes"
	"log/slog"
	"testing"
	"time"
)

func TestDecodePayload(t *testing.T) {
	for raw, want := range map[string]error{
		`null`:                                   ErrPayload,
		`{"version":1,"data":{}}`:                nil,
		`{"version":2,"data":false}`:             ErrNewerPayload,
		`{"version":1,"data":{"newField":true}}`: ErrNewerPayload,
		`{"version":1,"data":false}`:             ErrPayload,
		`{"version":"2"}`:                        ErrPayload,
		`{"version":2`:                           ErrPayload,
		`{"version":1,"extra":1} {}`:             ErrPayload,
	} {
		var p struct {
			Version int      `json:"version"`
			Data    struct{} `json:"data"`
		}
		if got := DecodePayload([]byte(raw), &p, 1); got != want {
			t.Errorf("%s: got %v, want %v", raw, got, want)
		}
	}
}

func TestNewerPayloadWait(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	j := Job{Epoch: 1, Attempts: 1, Payload: []byte(`{"private":true}`)}
	code, first := j.PayloadFailure(ErrNewerPayload, log)
	if code != waitingForWorker || first <= 0 || first >= time.Minute {
		t.Fatalf("first wait: %s %s", code, first)
	}
	j.LastError, j.Epoch = code, 100
	if _, delay := j.PayloadFailure(ErrNewerPayload, log); delay != 5*time.Minute {
		t.Fatalf("capped wait: %s", delay)
	}
	if bytes.Count(logs.Bytes(), []byte("\n")) != 1 || bytes.Contains(logs.Bytes(), []byte("private")) {
		t.Fatalf("unexpected log: %s", logs.String())
	}
	j.ageAtClaim = 24*time.Hour - time.Second
	if _, delay := j.PayloadFailure(ErrNewerPayload, log); delay != time.Second {
		t.Fatalf("last wait: %s", delay)
	}
	j.ageAtClaim = 24 * time.Hour
	if code, delay := j.PayloadFailure(ErrNewerPayload, log); code != PayloadTimeout || delay != 0 {
		t.Fatalf("expired: %s %s", code, delay)
	}
	j.LastError = "next_step"
	j.PayloadFailure(ErrNewerPayload, log)
	if bytes.Count(logs.Bytes(), []byte("\n")) != 2 {
		t.Fatalf("want one wait and one timeout: %s", logs.String())
	}
}
