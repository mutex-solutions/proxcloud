package pve

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// How a guest command ended, as the guest agent says it: exitcode for one that ended by itself, signal in its place for one that
// was killed. Read as a number with a default, the second looks like a success.
func TestGuestRunHowItEnded(t *testing.T) {
	for name, tt := range map[string]struct {
		answer string
		exit   int
		stderr string
		fails  bool
	}{
		"success":              {`{"exited":1,"exitcode":0,"out-data":"ok"}`, 0, "", false},
		"an exit code":         {`{"exited":true,"exitcode":3,"err-data":"no"}`, 3, "no", false},
		"killed":               {`{"exited":1,"signal":9,"err-data":"half"}`, 137, "half\nkilled by signal 9", false},
		"killed without words": {`{"exited":1,"signal":15}`, 143, "killed by signal 15", false},
		"nobody knows":         {`{"exited":1}`, 0, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			asked := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch asked++; {
				case strings.HasSuffix(r.URL.Path, "/agent/exec"):
					_, _ = io.WriteString(w, `{"data":{"pid":7}}`)
				case asked == 2:
					_, _ = io.WriteString(w, `{"data":{"exited":0}}`)
				default:
					_, _ = io.WriteString(w, `{"data":`+tt.answer+`}`)
				}
			}))
			defer srv.Close()
			c, err := New(Config{APIURL: srv.URL, TokenID: "proxcloud@pve!platform", Secret: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			exit, _, stderr, err := c.GuestRun(context.Background(), "pve1", 101, 5*time.Second, "true")
			if exit != tt.exit || stderr != tt.stderr || (err != nil) != tt.fails || asked != 3 {
				t.Errorf("exit %d stderr %q err %v after %d calls", exit, stderr, err, asked)
			}
		})
	}
}
