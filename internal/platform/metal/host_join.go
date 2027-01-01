package metal

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// HostService leads an installed server to an open Proxmox node. The installer host joins it between Join and Test, and
// may call everything twice. The node's name is closed for placement from before it exists until Open.
type HostService struct {
	Runner   *Maintainer
	ReadOnly bool // maintenance jobs are off; even reads must not update test results
	// Provider gives a provider and its client without the gate: no other client sees a closed node.
	Provider func(ctx context.Context, serviceID string) (*externalservice.ExternalService, *pve.Client, error)
	// RunTest runs one VM on the node and removes it again, within HostTestEnds. It saves each step and, last, a test that
	// is no longer running. An error of save ends the test: it was cut off.
	RunTest func(ctx context.Context, h Host, save func(HostTest) error)
}

// HostTestEnds is when a test that still shows as running has died with its process.
const HostTestEnds = 12 * time.Minute

const (
	hostTestRunning = "running"
	hostTestPassed  = "passed"
	hostTestFailed  = "failed"
	hostTestError   = "error"
)

// ErrUnread: the host is as it was. Ask again.
var ErrUnread = errors.New("Proxmox or the install engine did not answer")

const removeNodeFirst = "A node that has joined the cluster is first taken out of it with make remove-node"

func unreadHost(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrUnread, fmt.Sprintf(format, a...))
}

func hostConflict(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrConflict, fmt.Sprintf(format, a...))
}

func (h Host) notFor(what string) error {
	return hostConflict("a node that is %s cannot be %s", h.State, what)
}

// Host also ends a test whose process died.
func (s *HostService) Host(ctx context.Context, id string) (Host, error) {
	if err := s.EndDeadTests(ctx); err != nil {
		return Host{}, err
	}
	return s.ours(ctx, id)
}

// Hosts returns the site's hosts, newest first. The marker names the first row of the next page.
func (s *HostService) Hosts(ctx context.Context, marker string, limit int) ([]Host, error) {
	if err := s.EndDeadTests(ctx); err != nil {
		return nil, err
	}
	rows, err := s.Runner.Store.db.Pool.Query(ctx, hosts+` WHERE h.service_id=$1 AND m.identity->>'site'=$2 AND ($3='' OR
		(h.created_at,h.machine_id) <= (SELECT created_at,machine_id FROM metal_hosts WHERE service_id=$1 AND machine_id=$3))
		ORDER BY h.created_at DESC,h.machine_id DESC LIMIT $4`, s.Runner.Wiring.ServiceID, s.Runner.Wiring.Site, marker, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Host, error) { return scanHost(row) })
}

// EndDeadTests stops the hosts whose test died with its process. Call it before hosts are read. Behind the fence it
// changes nothing.
func (s *HostService) EndDeadTests(ctx context.Context) error {
	if s.ReadOnly {
		return nil
	}
	_, err := s.Runner.Store.db.Pool.Exec(ctx, `UPDATE metal_hosts SET state='stopped',reason=$1,updated_at=clock_timestamp(),
test=(test-'step')||jsonb_build_object('state',$2::text,'message',$1::text,
'left',jsonb_build_array('Check for VM pc-probe-host-'||left(machine_id,12)||' in pool '||$3::text||' and its SDN network or zone. The next test removes tagged test VMs and networks it can identify. Verify ownership before manually removing an untagged VM or a zone left without its network.'))
WHERE state='testing' AND (test->>'started_at')::timestamptz <= clock_timestamp()-$4::interval
AND service_id=$5 AND EXISTS(SELECT 1 FROM metal_machines WHERE id=metal_hosts.machine_id AND identity->>'site'=$6)
AND EXISTS(SELECT 1 FROM metal_fence WHERE closed_at IS NULL AND server=`+databaseServer+`)`,
		"The test did not end: the portal was restarted while it ran. Check what it left before retrying", hostTestError, pve.TemplatePool, HostTestEnds,
		s.Runner.Wiring.ServiceID, s.Runner.Wiring.Site)
	return err
}

func (s *HostService) ours(ctx context.Context, id string) (Host, error) {
	r := s.Runner
	return scanHost(r.Store.db.Pool.QueryRow(ctx, siteHost, id, r.Wiring.ServiceID, r.Wiring.Site))
}

// change compares the host again under its lock and commits before it answers.
func (s *HostService) change(ctx context.Context, id string, do func(ctx context.Context, tx pgx.Tx, h Host) error) (Host, error) {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return Host{}, err
	}
	if err := s.Runner.Store.checkHostFence(ctx); err != nil {
		return Host{}, err
	}
	return s.locked(ctx, id, do)
}

func (s *HostService) locked(ctx context.Context, id string, do func(ctx context.Context, tx pgx.Tx, h Host) error) (h Host, err error) {
	db := s.Runner.Store.db
	err = db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := db.Tx(ctx)
		if err != nil {
			return err
		}
		if err := lockHostFence(ctx, tx); err != nil {
			return err
		}
		h, err = s.Runner.Store.lockHost(ctx, tx, id, s.Runner.Wiring)
		if err != nil {
			return err
		}
		before := h.updated
		if err := do(ctx, tx, h); err != nil {
			return err
		}
		h, err = s.Runner.Store.Host(ctx, id)
		h.changed = !h.updated.Equal(before)
		return err
	})
	if err != nil {
		return Host{}, err
	}
	return h, nil
}

func (s *HostService) connect(ctx context.Context, h Host) (*externalservice.ExternalService, *pve.Client, error) {
	es, c, err := s.Provider(ctx, h.ServiceID)
	if err != nil {
		return nil, nil, unreadHost("could not connect to Proxmox provider %q", h.ServiceID)
	}
	return es, c, nil
}

// member finds the host among the members of its cluster. Another member with its name or its address is a conflict.
func (h Host) member(members map[string]pve.ClusterMember) (m pve.ClusterMember, found bool, err error) {
	for name, other := range members {
		a, _ := netip.ParseAddr(other.Address)
		placed := a.Unmap().String() == h.Address
		switch {
		case name == h.Node && placed:
			m, found = other, true
		case strings.EqualFold(name, h.Node) || placed:
			return m, false, hostConflict("the name or address belongs to Proxmox member %q with address %q", name, other.Address)
		}
	}
	return m, found, nil
}

// notReady says why the host is no working member of its cluster.
func (h Host) notReady(members map[string]pve.ClusterMember, quorate bool) (out []string) {
	m, found, err := h.member(members)
	switch {
	case err != nil:
		out = append(out, strings.TrimPrefix(err.Error(), ErrConflict.Error()+": "))
	case !found:
		out = append(out, fmt.Sprintf("node %s is not a member of the cluster", h.Node))
	case !m.Online:
		out = append(out, fmt.Sprintf("node %s is not online", h.Node))
	}
	if !quorate {
		out = append(out, "the cluster has no quorum")
	}
	return out
}

// Join closes the name for placement and commits that before it answers: only then may the installer host join the node.
func (s *HostService) Join(ctx context.Context, id string) (Host, error) {
	h, err := s.Host(ctx, id)
	if err != nil {
		return Host{}, err
	}
	may := func(h Host) bool { return h.State == HostInstalled || h.State == HostJoining }
	if !may(h) {
		return Host{}, h.notFor("joined")
	}
	_, c, err := s.connect(ctx, h)
	if err != nil {
		return Host{}, err
	}
	members, _, err := c.ClusterMembers(ctx)
	if err != nil {
		return Host{}, unreadHost("could not read the cluster members")
	}
	_, joined, err := h.member(members)
	if err != nil {
		return Host{}, err
	}
	return s.change(ctx, id, func(ctx context.Context, tx pgx.Tx, h Host) error {
		switch {
		case !may(h):
			return h.notFor("joined")
		case joined && !h.Closed: // nobody closed it before it joined, so it can hold servers already
			return hostConflict("node %s is a member of the cluster already and was not joined by this portal", h.Node)
		case h.State == HostJoining && h.Closed:
			return nil
		}
		_, err := tx.Exec(ctx, `UPDATE metal_hosts SET closed=true,state='joining',reason='',updated_at=clock_timestamp() WHERE machine_id=$1`, id)
		return err
	})
}

// Test starts the test VM on the joined node and answers at once. A test that is under way is answered as it is.
func (s *HostService) Test(ctx context.Context, id string) (Host, error) {
	h, err := s.ours(ctx, id)
	if err != nil {
		return Host{}, err
	}
	may := func(h Host, now time.Time) (running bool, err error) {
		switch h.State {
		case HostJoining, HostTested:
			return false, nil
		case HostTesting:
			return h.Test != nil && now.Sub(h.Test.StartedAt) < HostTestEnds, nil
		}
		return false, h.notFor("tested")
	}
	if running, err := may(h, time.Now()); running || err != nil {
		return h, err
	}
	_, c, err := s.connect(ctx, h)
	if err != nil {
		return Host{}, err
	}
	members, quorate, err := c.ClusterMembers(ctx)
	if err != nil {
		return Host{}, unreadHost("could not read the cluster members")
	}
	if why := h.notReady(members, quorate); len(why) > 0 {
		return Host{}, hostConflict("the node cannot be tested: %s", strings.Join(why, "; "))
	}
	var start bool
	h, err = s.change(ctx, id, func(ctx context.Context, tx pgx.Tx, h Host) error {
		var now time.Time // the database's clock: another replica may judge the age of this test
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return err
		}
		running, err := may(h, now)
		if running || err != nil {
			return err
		}
		start = true
		_, err = tx.Exec(ctx, `UPDATE metal_hosts SET state='testing',reason='',test=$2,joined_at=coalesce(joined_at,$3),updated_at=$3 WHERE machine_id=$1`,
			id, HostTest{State: hostTestRunning, StartedAt: now.UTC()}, now)
		return err
	})
	if err == nil && start {
		go s.runTest(context.WithoutCancel(ctx), h)
	}
	return h, err
}

func (s *HostService) runTest(ctx context.Context, h Host) {
	last, saved := HostTest{State: hostTestError, Message: "The test ended without a result"}, false
	save := func(t HostTest) error {
		t.StartedAt = h.Test.StartedAt
		err := s.saveTest(ctx, h.ID, t)
		if t.State != hostTestRunning {
			last, saved = t, err == nil
		}
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			s.Runner.Log.Error("the test of a new node stopped on an internal error", "machine", h.ID)
			if !saved {
				last = HostTest{State: hostTestError, Message: "The test stopped on an internal error"}
			}
		}
		if saved {
			return
		}
		if err := save(last); err != nil {
			s.Runner.Log.Warn("the result of the test of a new node was not saved", "machine", h.ID, "error_type", fmt.Sprintf("%T", err))
		}
	}()
	s.RunTest(ctx, h, save)
}

// saveTest writes only to the test that was started: one that was cut off may have a successor.
func (s *HostService) saveTest(ctx context.Context, id string, t HostTest) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := s.locked(ctx, id, func(ctx context.Context, tx pgx.Tx, h Host) error {
		if h.State != HostTesting || h.Test == nil || !h.Test.StartedAt.Equal(t.StartedAt) {
			return hostConflict("this test was cut off")
		}
		state, reason := HostTesting, ""
		if t.State != hostTestRunning {
			if t.State == hostTestPassed && len(t.Left) > 0 {
				t.State = hostTestFailed
			}
			if state = HostTested; t.State != hostTestPassed {
				state, reason = HostStopped, t.Message
			}
		}
		_, err := tx.Exec(ctx, `UPDATE metal_hosts SET state=$2,reason=$3,test=$4,updated_at=clock_timestamp() WHERE machine_id=$1`, id, state, reason, t)
		return err
	})
	return err
}

func (h Host) notTested() string {
	if h.Test == nil || h.Test.State != hostTestPassed || h.JoinedAt == nil || h.Test.StartedAt.Before(*h.JoinedAt) {
		return "no test passed since the node joined"
	}
	return ""
}

// Open lets placement use the node, after the live node was read once more.
func (s *HostService) Open(ctx context.Context, id string) (Host, error) {
	h, err := s.Host(ctx, id)
	if err != nil || h.State == HostOpen {
		return h, err
	}
	if h.State != HostTested {
		return Host{}, h.notFor("opened")
	}
	es, c, err := s.connect(ctx, h)
	if err != nil {
		return Host{}, err
	}
	why, unread := h.notOpenable(ctx, es, c)
	switch {
	case len(why) > 0:
		return Host{}, hostConflict("the node stays closed: %s", strings.Join(append(why, unread...), "; "))
	case len(unread) > 0:
		return Host{}, unreadHost("the node stays closed: %s", strings.Join(unread, "; "))
	}
	return s.change(ctx, id, func(ctx context.Context, tx pgx.Tx, h Host) error {
		if h.State == HostOpen {
			return nil
		}
		if h.State != HostTested {
			return h.notFor("opened")
		}
		if why := h.notTested(); why != "" {
			return hostConflict("the node stays closed: %s", why)
		}
		_, err := tx.Exec(ctx, `UPDATE metal_hosts SET closed=false,state='open',reason='',opened_at=clock_timestamp(),updated_at=clock_timestamp() WHERE machine_id=$1`, id)
		return err
	})
}

// notOpenable makes every check, so that the operator sees all that is wrong at once.
func (h Host) notOpenable(ctx context.Context, es *externalservice.ExternalService, c *pve.Client) (why, unread []string) {
	if members, quorate, err := c.ClusterMembers(ctx); err != nil {
		unread = append(unread, "could not read the cluster members")
	} else {
		why = append(why, h.notReady(members, quorate)...)
	}
	if on, err := c.NodeNFTables(ctx, h.Node); err != nil {
		unread = append(unread, "could not read the host firewall")
	} else if !on {
		why = append(why, "the host firewall is not the nftables one (Node > Firewall > Options, nftables: 1)")
	}
	if slug := es.PVEDefaultStorageProfile(); slug != "" { // without one, disks go to the store of their template
		store := es.PVEStorageProfiles()[slug].StorageFor(h.Node)
		if store == "" {
			why = append(why, fmt.Sprintf("the default storage profile %q names no storage for the node", slug))
		} else if rows, err := c.NodeStorages(ctx, h.Node); err != nil {
			unread = append(unread, "could not read the storages of the node")
		} else if !slices.ContainsFunc(rows, func(r pve.NodeStorage) bool { return r.Storage == store && r.Active == 1 }) {
			why = append(why, fmt.Sprintf("storage %q of the default storage profile is not active on the node", store))
		}
	}
	if t := h.notTested(); t != "" {
		why = append(why, t)
	}
	if rows, err := c.ClusterResources(ctx, "vm"); err != nil {
		unread = append(unread, "could not read the VMs of the node")
	} else {
		var vms []string
		for _, r := range rows {
			if r.Node == h.Node && (r.Template != 1 || r.Pool != pve.TemplatePool) {
				vms = append(vms, fmt.Sprint(r.VMID))
			}
		}
		if len(vms) > 0 {
			why = append(why, "the node has VMs already: "+strings.Join(vms, ", "))
		}
	}
	return why, unread
}

// Stop is how the installer host reports a failure. The node stays closed.
func (s *HostService) Stop(ctx context.Context, id, reason string) (Host, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || !utf8.ValidString(reason) || utf8.RuneCountInString(reason) > 500 ||
		strings.ContainsFunc(reason, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return Host{}, fmt.Errorf("%w: the reason must have 1 to 500 printable characters", ErrInvalid)
	}
	if _, err := s.Host(ctx, id); err != nil {
		return Host{}, err
	}
	return s.change(ctx, id, func(ctx context.Context, tx pgx.Tx, h Host) error {
		if h.State != HostJoining && h.State != HostTested {
			return h.notFor("stopped")
		}
		_, err := tx.Exec(ctx, `UPDATE metal_hosts SET state='stopped',reason=$2,updated_at=clock_timestamp() WHERE machine_id=$1`, id, reason)
		return err
	})
}

// Retry goes on with a stopped host: with a new check before the installation, with the join after it. It never installs.
func (s *HostService) Retry(ctx context.Context, id, actor string) (Host, error) {
	h, err := s.Host(ctx, id)
	if err != nil {
		return Host{}, err
	}
	if h.State != HostStopped {
		return Host{}, h.notFor("retried")
	}
	if h.InstalledAt == nil {
		return s.Runner.recheckHost(ctx, id, actor, true)
	}
	return s.change(ctx, id, func(ctx context.Context, tx pgx.Tx, h Host) error {
		if h.State != HostStopped || h.InstalledAt == nil {
			return h.notFor("retried")
		}
		_, err := tx.Exec(ctx, `UPDATE metal_hosts SET state=CASE WHEN closed THEN 'joining' ELSE 'installed' END,reason='',updated_at=clock_timestamp() WHERE machine_id=$1`, id)
		return err
	})
}

// Cancel forgets a server that is no member of any cluster, so that it can be enrolled again. Not while it joins: the
// installer host can add the member at any moment until it reports the end of its work with Test or Stop.
func (s *HostService) Cancel(ctx context.Context, id string) (Host, error) {
	h, err := s.Host(ctx, id)
	if err != nil || h.State == HostCancelled {
		return h, err
	}
	busy := func(h Host) error {
		switch {
		case h.State == HostJoining:
			return hostConflict("the installer host may be joining this server now. Let make servers finish: when it reports a failure, the server is stopped and can be cancelled")
		case h.State == HostChecking, h.State == HostInstalling, h.State == HostTesting, h.Step != "" && h.Step != stepQuarantined:
			return hostConflict("the portal is working on this server. Cancel it when that has ended")
		}
		return nil
	}
	if err := busy(h); err != nil {
		return Host{}, err
	}
	seen := h.updated
	members, err := s.Runner.Fleet.Read(ctx)
	if err == nil {
		err = refuseMember(members, h.ServiceID, h.Node, h.Address, nil)
	} else if !errors.Is(err, ErrConflict) && !errors.Is(err, ErrUnread) {
		err = unreadHost("could not read the Proxmox fleet")
	}
	if err != nil {
		return Host{}, fmt.Errorf("%w. %s", err, removeNodeFirst)
	}
	return s.change(ctx, id, func(ctx context.Context, tx pgx.Tx, h Host) error {
		if h.State == HostCancelled {
			return nil
		}
		if err := busy(h); err != nil {
			return err
		}
		if !h.updated.Equal(seen) { // it can have joined since the members were read
			return hostConflict("the server changed while the cluster members were read. Look at it, then cancel again")
		}
		// Under the lock, so that no new check begins with the record that goes here.
		mc, err := machine(tx.QueryRow(ctx, machines+` WHERE id=$1`, id))
		if err != nil {
			return err
		}
		var wait waiting
		var no refusal
		switch err := s.Runner.deleteRecord(ctx, mc); {
		case errors.As(err, &wait), errors.As(err, &no):
			return hostConflict("%v", err)
		case err != nil:
			return unreadHost("the engine did not delete its record of the server. Try again")
		}
		for _, sql := range []string{
			`UPDATE metal_maintenance SET ended_at=clock_timestamp() WHERE machine_id=$1 AND ended_at IS NULL`,
			`DELETE FROM metal_machine_disks WHERE machine_id=$1`,
			`UPDATE metal_machines SET stock_state='retired',bmc_address='',bmc_username='',bmc_secret='' WHERE id=$1`,
			`UPDATE metal_hosts SET state='cancelled',closed=false,root_hash='',updated_at=clock_timestamp(),
reason='The power of the server was not touched: if it still runs, switch it off by hand' WHERE machine_id=$1`,
		} {
			if _, err := tx.Exec(ctx, sql, id); err != nil {
				return err
			}
		}
		return nil
	})
}
