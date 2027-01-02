package project

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// lbCardSite is a Proxmox whose VM 500 is locked for the first write of its public card. With swap the number is another
// VM's right after that.
type lbCardSite struct {
	swap          bool
	mu            sync.Mutex
	cards, strays int // writes of the card, and any write to the other VM
}

func (f *lbCardSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	swapped := f.swap && f.cards > 0
	if r.Method != http.MethodGet && swapped {
		f.strays++
	}
	switch p := r.URL.Path; {
	case strings.HasSuffix(p, "/qemu/500/config") && r.Method == http.MethodGet:
		fmt.Fprintf(w, `{"data":{"smbios1":"uuid=%s"}}`, map[bool]string{false: "ours", true: "theirs"}[swapped])
	case strings.HasSuffix(p, "/qemu/500/config"):
		if r.PostForm.Get("net1") != "" {
			f.cards++
		}
		fmt.Fprintf(w, `{"data":"UPID:pve1:0:0:%d:qmconfig:500:u:"}`, f.cards)
	case strings.Contains(p, "/tasks/UPID:pve1:0:0:1:"):
		_, _ = io.WriteString(w, `{"data":{"status":"stopped","exitstatus":"can't lock file '/var/lock/qemu-server/lock-500.conf' - got timeout"}}`)
	case strings.Contains(p, "/tasks/"):
		_, _ = io.WriteString(w, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
	case r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `{"data":[]}`)
	default:
		_, _ = io.WriteString(w, `{"data":null}`)
	}
}

// testCard runs plug against a VM that is busy for a moment, which gets its card at the next try, and against one whose
// number is another VM's by then, which gets nothing.
func testCard(t *testing.T, plug func(ps *pve.Service) error) {
	t.Helper()
	for _, swap := range []bool{false, true} {
		site := &lbCardSite{swap: swap}
		srv := httptest.NewServer(site)
		defer srv.Close()
		ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
		if err != nil {
			t.Fatal(err)
		}
		err = plug(ps)
		if !swap && (err != nil || site.cards != 2) {
			t.Fatalf("%v after %d writes; want the card at the second", err, site.cards)
		}
		if swap && (!errors.Is(err, pve.ErrOtherVM) || site.cards != 1 || site.strays != 0) {
			t.Fatalf("%v after %d writes, %d to the other VM; want it untouched", err, site.cards, site.strays)
		}
	}
}

func TestLoadBalancerPublicCardWaitsForABusyVM(t *testing.T) {
	testCard(t, func(ps *pve.Service) error {
		lb := &loadBalancer{PrivateIP: "10.0.0.5", PrivatePrefix: 24}
		err := lbConfigurePublic(t.Context(), ps, &externalservice.PVEPublicNetwork{ID: "pub", Gateway: "192.0.2.1"}, lb, "pve1", 500, "ours", &PublicIP{IP: "192.0.2.7", Prefix: 24}, "nic")
		if err == nil && lb.PublicIP != "192.0.2.7" {
			t.Errorf("no address in %+v", lb)
		}
		return err
	})
}
