package pve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

const (
	deleteSnapshotPath = "/api2/json/nodes/pve1/qemu/101/snapshot"
	deleteSnapshotUPID = "UPID:pve1:0:0:0:qmdelsnapshot:101:u:"
	deleteSnapshotTask = "/api2/json/nodes/pve1/tasks/" + deleteSnapshotUPID + "/status"
	deleteSnapshotList = `{"data":[{"name":"current","parent":"s1"},{"name":"s1","snaptime":1}]}`
)

func TestSnapshotDeleteInProgress(t *testing.T) {
	for _, err := range []error{
		&TaskFailedError{ExitStatus: "VM is locked (snapshot-delete)"},
		&APIError{Status: http.StatusInternalServerError, Message: "VM is locked (snapshot-delete)"},
	} {
		if !snapshotDeleteInProgress(err) {
			t.Errorf("did not recognize overlapping delete: %v", err)
		}
	}
	if snapshotDeleteInProgress(&TaskFailedError{ExitStatus: "VM is locked (backup)"}) {
		t.Error("backup lock was reported as an overlapping delete")
	}
}

func TestConcurrentSnapshotDeletesReturnNotFoundForSecond(t *testing.T) {
	for _, failTask := range []bool{false, true} {
		t.Run(fmt.Sprintf("task_failure=%t", failTask), func(t *testing.T) {
			const loserUPID = "UPID:pve1:0:1:0:qmdelsnapshot:101:u:"
			var lists, deletes atomic.Int32
			bothSawSnapshot := make(chan struct{})
			gone := make(chan struct{})
			routes := rebuildRoutes("", nil, nil)
			routes["GET "+deleteSnapshotPath] = func(w http.ResponseWriter, r *http.Request) {
				attempt := lists.Add(1)
				if attempt == 2 {
					close(bothSawSnapshot)
				}
				if attempt <= 2 {
					select {
					case <-bothSawSnapshot:
						fmt.Fprint(w, deleteSnapshotList)
					case <-r.Context().Done():
					}
					return
				}
				fmt.Fprint(w, `{"data":[{"name":"current"}]}`)
			}
			routes["DELETE "+deleteSnapshotPath+"/s1"] = func(w http.ResponseWriter, r *http.Request) {
				if deletes.Add(1) == 1 {
					fmt.Fprintf(w, `{"data":%q}`, deleteSnapshotUPID)
					return
				}
				select {
				case <-gone:
				case <-r.Context().Done():
					return
				}
				if failTask {
					fmt.Fprintf(w, `{"data":%q}`, loserUPID)
				} else {
					http.Error(w, "snapshot does not exist", http.StatusInternalServerError)
				}
			}
			routes["GET "+deleteSnapshotTask] = func(w http.ResponseWriter, _ *http.Request) {
				close(gone)
				fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
			}
			routes["GET /api2/json/nodes/pve1/tasks/"+loserUPID+"/status"] = say(`{"data":{"status":"stopped","exitstatus":"snapshot does not exist"}}`)
			_, c := fakePVE(t, routes)
			s := &Service{C: c, PoolPrefix: "tp-"}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			results := make(chan error, 2)
			for range 2 {
				go func() { results <- s.DeleteServerSnapshot(ctx, "p1", "101", "s1") }()
			}
			var success, missing int
			for range 2 {
				var nf *NotFoundError
				switch err := <-results; {
				case err == nil:
					success++
				case errors.As(err, &nf) && nf.Msg == "Server web has no snapshot named s1":
					missing++
				default:
					t.Errorf("unexpected delete outcome: %v", err)
				}
			}
			if success != 1 || missing != 1 || lists.Load() != 3 || deletes.Load() != 2 {
				t.Errorf("success=%d missing=%d lists=%d deletes=%d; want 1/1/3/2", success, missing, lists.Load(), deletes.Load())
			}
		})
	}
}

func TestSnapshotDeleteRecheckPreservesRealErrorsAndReplacement(t *testing.T) {
	for _, tt := range []struct {
		name, exit, secondList string
		wantConflict           bool
		wantRetry              bool
	}{
		{"still present", "storage I/O failure", deleteSnapshotList, false, false},
		{"read failed", "storage I/O failure", "", false, false},
		{"null list is not absence", "storage I/O failure", `{"data":null}`, false, false},
		{"unnamed row is not absence", "storage I/O failure", `{"data":[null]}`, false, false},
		{"recreated name", "can't lock file: got timeout", `{"data":[{"name":"s1","snaptime":2}]}`, true, false},
		{"original name after lock timeout", "can't lock file: got timeout", deleteSnapshotList, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var lists, deletes atomic.Int32
			routes := rebuildRoutes("", nil, nil)
			routes["GET "+deleteSnapshotPath] = func(w http.ResponseWriter, _ *http.Request) {
				if lists.Add(1) == 1 {
					fmt.Fprint(w, deleteSnapshotList)
				} else if tt.secondList == "" {
					http.Error(w, "unreadable", http.StatusBadGateway)
				} else {
					fmt.Fprint(w, tt.secondList)
				}
			}
			routes["DELETE "+deleteSnapshotPath+"/s1"] = func(w http.ResponseWriter, _ *http.Request) {
				deletes.Add(1)
				fmt.Fprintf(w, `{"data":%q}`, deleteSnapshotUPID)
			}
			routes["GET "+deleteSnapshotTask] = func(w http.ResponseWriter, _ *http.Request) {
				exit := tt.exit
				if deletes.Load() > 1 {
					exit = "OK"
				}
				fmt.Fprintf(w, `{"data":{"status":"stopped","exitstatus":%q}}`, exit)
			}
			_, c := fakePVE(t, routes)
			err := (&Service{C: c, PoolPrefix: "tp-"}).DeleteServerSnapshot(t.Context(), "p1", "101", "s1")
			var conflict *ConflictError
			var task *TaskFailedError
			switch {
			case tt.wantConflict:
				if !errors.As(err, &conflict) || deletes.Load() != 1 {
					t.Fatalf("err=%v deletes=%d; want conflict and no retry", err, deletes.Load())
				}
			case tt.wantRetry:
				if err != nil || deletes.Load() != 2 {
					t.Fatalf("err=%v deletes=%d; want success on retry", err, deletes.Load())
				}
			default:
				if !errors.As(err, &task) || task.ExitStatus != tt.exit || deletes.Load() != 1 {
					t.Fatalf("err=%v deletes=%d; want original backend failure and no retry", err, deletes.Load())
				}
			}
		})
	}
}
