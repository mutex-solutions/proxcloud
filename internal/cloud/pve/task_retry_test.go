package pve

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const retryUPID = "UPID:pve1:0:0:0:qmclone:9000:u:"

func waitCluster(t *testing.T, answers ...func(http.ResponseWriter, *http.Request)) (*Client, *int) {
	t.Helper()
	polls := 0
	_, c := fakePVE(t, fakeRoutes{"GET /api2/json/nodes/pve1/tasks/" + retryUPID + "/status": func(w http.ResponseWriter, r *http.Request) {
		polls++
		answers[min(polls, len(answers))-1](w, r)
	}})
	return c, &polls
}

func status(code int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "x", code) }
}

// One poll that does not get through must not end the wait for a task that goes on at PVE.
func TestWaitTaskRidesOutLostPolls(t *testing.T) {
	running := say(`{"data":{"status":"running"}}`)
	done := say(`{"data":{"status":"stopped","exitstatus":"OK"}}`)
	for _, code := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 595, 596, 599, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			c, polls := waitCluster(t, running, status(code), status(code), done)
			if err := c.WaitTask(context.Background(), retryUPID); err != nil {
				t.Fatalf("err = %v after %d polls", err, *polls)
			}
			if *polls != 4 {
				t.Fatalf("polls = %d, want 4", *polls)
			}
		})
	}
}

// An answer of the API itself is final: a wait must not spend minutes on a task PVE refuses to show.
func TestWaitTaskStopsOnAFinalAnswer(t *testing.T) {
	for _, code := range []int{http.StatusInternalServerError, http.StatusForbidden, http.StatusNotFound, http.StatusBadRequest} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			c, polls := waitCluster(t, status(code))
			start := time.Now()
			if err := c.WaitTask(context.Background(), retryUPID); err == nil || *polls != 1 {
				t.Fatalf("err = %v, polls = %d", err, *polls)
			}
			if time.Since(start) > 2*time.Second {
				t.Fatalf("took %s", time.Since(start))
			}
		})
	}
	c, _ := waitCluster(t, say(`{"data":{"status":"stopped","exitstatus":"clone failed"}}`))
	if err := c.WaitTask(context.Background(), retryUPID); err == nil || !strings.Contains(err.Error(), "clone failed") {
		t.Fatalf("a failed task: %v", err)
	}
}

// The patience has an end of its own (a caller without a deadline) and follows the caller's context.
func TestWaitTaskGivesUp(t *testing.T) {
	t.Run("no answer for the whole tolerance", func(t *testing.T) {
		taskPollTolerance = 700 * time.Millisecond
		t.Cleanup(func() { taskPollTolerance = 2 * time.Minute })
		c, polls := waitCluster(t, status(http.StatusBadGateway))
		err := c.WaitTask(context.Background(), retryUPID)
		if err == nil || !strings.Contains(err.Error(), "no answer for") || *polls < 2 {
			t.Fatalf("err = %v, polls = %d", err, *polls)
		}
	})
	t.Run("an answer in between starts the tolerance again", func(t *testing.T) {
		taskPollTolerance = 700 * time.Millisecond
		t.Cleanup(func() { taskPollTolerance = 2 * time.Minute })
		bad, running := status(http.StatusBadGateway), say(`{"data":{"status":"running"}}`)
		c, _ := waitCluster(t, bad, running, bad, running, bad, say(`{"data":{"status":"stopped","exitstatus":"OK"}}`))
		if err := c.WaitTask(context.Background(), retryUPID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the caller's deadline", func(t *testing.T) {
		c, _ := waitCluster(t, status(http.StatusBadGateway))
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := c.WaitTask(ctx, retryUPID); err == nil || time.Since(start) > 3*time.Second {
			t.Fatalf("err = %v after %s", err, time.Since(start))
		}
	})
}
