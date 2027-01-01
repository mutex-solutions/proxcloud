//go:build integration

package project

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// An open console ends when the person it was given to loses the project, when their delete begins and when their
// permission cannot be read; the token they still have opens no other.
func TestConsoleEndsWithTheAccessOfItsPerson(t *testing.T) {
	h, ctx, router := consoleSessionFixture(t)
	db := h.sbTemplates.DB()
	if err := db.C("cloudDownload").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"owner-p", "owner-foreign", "reader"} {
		if err := db.C("users").Upsert(ctx, sub, pgdoc.M{"sub": sub}); err != nil {
			t.Fatal(err)
		}
	}
	h.downloads = cloud.NewDownloadRepo(db)
	before := consoleRecheck
	consoleRecheck = 50 * time.Millisecond
	t.Cleanup(func() { consoleRecheck = before })

	// The node: it sends back what it gets.
	var calls atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			kind, data, err := c.Read(r.Context())
			if err != nil || c.Write(r.Context(), kind, data) != nil {
				return
			}
		}
	}))
	t.Cleanup(node.Close)
	if err := db.C("externalService").Upsert(ctx, "pve", &externalservice.ExternalService{ID: "pve", Type: "CLOUD", Config: map[string]any{"provider": "proxmox", "apiUrl": node.URL}}); err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(router)
	t.Cleanup(api.Close)
	token := func(sub, projectID string) string {
		t.Helper()
		tok, err := h.downloads.CreateWithTTL(ctx, &cloud.CloudDownload{Type: cloud.DownloadTypeConsole, ServiceID: "pve", ProjectID: projectID,
			Metadata: map[string]string{"consoleUrl": "ws" + strings.TrimPrefix(node.URL, "http") + "/vncwebsocket?port=5900&vncticket=t", consoleSub: sub}}, cloud.ConsoleTokenTTL)
		if err != nil {
			t.Fatal(err)
		}
		return api.URL + "/console/" + tok.ID + "/websockify"
	}
	refused := func(url string) {
		t.Helper()
		if c, res, err := websocket.Dial(ctx, url, nil); err == nil {
			c.CloseNow()
			t.Fatal("the console opened")
		} else if res == nil || res.StatusCode != http.StatusNotFound {
			t.Fatalf("refused with %v, %v", res, err)
		}
	}
	// endsAfter opens a console that is asked about again and still works, and then ends after lose.
	endsAfter := func(url string, lose func()) {
		t.Helper()
		c, _, err := websocket.Dial(ctx, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		wait, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		time.Sleep(4 * consoleRecheck)
		if err := c.Write(wait, websocket.MessageBinary, []byte("ls")); err != nil {
			t.Fatal(err)
		}
		if _, data, err := c.Read(wait); err != nil || string(data) != "ls" {
			t.Fatalf("echo %q, %v", data, err)
		}
		lose()
		if _, _, err := c.Read(wait); err == nil || wait.Err() != nil {
			t.Fatalf("the console is still open: %v", err)
		}
	}
	refused(token("reader", "p")) // in the project, without the permission
	refused(token("", "p"))

	url := token("owner-p", "p")
	// The provider moved since the link was made: the old address does not get the token of the new one.
	setAPI := func(address string) {
		t.Helper()
		if _, err := db.C("externalService").SetByID(ctx, "pve", pgdoc.M{"config.apiUrl": address}, nil); err != nil {
			t.Fatal(err)
		}
	}
	setAPI("https://192.0.2.9:8006")
	refused(url)
	if n := calls.Load(); n != 0 {
		t.Fatalf("the old address was called %d times", n)
	}
	setAPI(node.URL)
	// The database does not answer: the check gives up and the console ends. The link is good again after it.
	if err := db.WithTx(ctx, func(locked context.Context) error {
		tx, err := db.Tx(locked)
		if err != nil {
			return err
		}
		endsAfter(url, func() {
			if _, err := tx.Exec(locked, `LOCK TABLE users IN ACCESS EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	endsAfter(url, func() {
		if n, err := db.C("organization_members").DeleteMany(ctx, pgdoc.M{"sub": "owner-p"}); err != nil || n != 1 {
			t.Fatalf("removed %d, %v", n, err)
		}
	})
	refused(url)

	// A delete that stopped after its mark leaves the memberships. Neither the console nor the event stream counts them.
	member := func(want bool) {
		t.Helper()
		if in, err := h.svc.IsProjectMember(ctx, "foreign", "owner-foreign"); err != nil || in != want {
			t.Fatalf("member %v, %v, want %v", in, err, want)
		}
	}
	member(true)
	url = token("owner-foreign", "foreign")
	endsAfter(url, func() {
		if err := h.users.MarkDeleting(ctx, "owner-foreign"); err != nil {
			t.Fatal(err)
		}
	})
	refused(url)
	member(false)
	if _, err := db.C("users").DeleteByID(ctx, "owner-foreign"); err != nil {
		t.Fatal(err)
	}
	refused(url)
	member(false)
}
