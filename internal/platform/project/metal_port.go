package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	metalPortEvery = 30 * time.Second
	metalPortRetry = 5 * time.Minute // between tries to open a port that a check refused

	metalPortSuspended  = "The project is not enabled. The port opens again when it is"
	metalPortUnverified = "Proxmox did not answer the check, so the stage is not confirmed"
	metalPortRestarted  = "The port VM was stopped or started again, as after a restart of its node. It opens again after new checks"
)

// ChangeMetalPort records an operator's attach or detach and wakes the loop, which alone changes ports. The checks
// before an attach only spare the operator a wait: the loop makes them again before it opens.
func (h *Handler) ChangeMetalPort(ctx context.Context, id string, in metal.PortRequest, actor string) (metal.Port, bool, error) {
	s := h.metalNetwork
	if s == nil {
		return metal.Port{}, false, httpx.NewError(503, 503, "Metal ports are unavailable")
	}
	if in.Action == "attach" {
		l, err := s.Lease(ctx, id)
		if err != nil {
			return metal.Port{}, false, err
		}
		if l.Revision == in.Revision && l.ProjectID == in.ProjectID && l.State == metal.HandoverVerified { // else the ledger replays or refuses
			if err := h.precheckMetalPort(ctx, id); err != nil {
				return metal.Port{}, false, err
			}
		}
	}
	out, applied, err := s.ChangePort(ctx, id, in, actor)
	h.wakeMetalPorts()
	return out, applied, err
}

func (h *Handler) precheckMetalPort(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	p, err := h.metalPort(ctx, id)
	if err == nil {
		err = h.checkMetalPort(ctx, p, false)
	}
	return metalPortErr(err)
}

// RenewMetalPort deletes the closed port VM of a rental that a port fault has quarantined, once a new one may open. The
// port VM holds nothing of the customer.
func (h *Handler) RenewMetalPort(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	p, err := h.metalPort(ctx, id)
	if err == nil {
		err = h.checkMetalPort(ctx, p, true)
	}
	if err == nil {
		err = h.deleteMetalPort(ctx, id)
	}
	return metalPortErr(err)
}

// MetalStep runs a step of the ledger. When only the port VM still stands against a retirement, it deletes that VM and
// runs the step again: the ledger has checked every other proof by then.
func (h *Handler) MetalStep(ctx context.Context, id string, step func() (metal.Receipt, bool, error)) (metal.Receipt, bool, error) {
	r, applied, err := step()
	if errors.Is(err, metal.ErrPortRemains) {
		if err := h.deleteMetalPort(ctx, id); err != nil {
			return metal.Receipt{}, false, metalPortErr(err)
		}
		r, applied, err = step()
	}
	h.wakeMetalPorts() // a return, a quarantine or a drift report wants the port closed now
	return r, applied, err
}

func (h *Handler) deleteMetalPort(ctx context.Context, id string) error {
	return h.withMetalPort(ctx, id, func(ctx context.Context) error {
		row, err := h.metalNetwork.Port(ctx, id)
		if err != nil {
			return err
		}
		if row.VMID != 0 || h.metalSite != nil { // without either there is no provider assignment to look for
			p, err := h.metalPort(ctx, id)
			if err != nil {
				return err
			}
			if err := p.Delete(ctx); err != nil {
				return err
			}
		}
		return h.metalNetwork.MarkPortDeleted(ctx, id)
	})
}

func (h *Handler) withMetalPort(ctx context.Context, id string, f func(context.Context) error) error {
	ctx, release, ok, err := h.lockMetalPort(ctx, id, 20*time.Second)
	if err != nil {
		return err
	}
	if !ok {
		return httpx.NewError(409, 409, "Another operation on this port is running. Try again in a moment")
	}
	defer release()
	if err := h.checkMetalFence(ctx); err != nil {
		return err
	}
	return f(ctx)
}

// checkMetalFence refuses a change of a port or its rules after a restored database. Ask it with the port's lock held.
func (h *Handler) checkMetalFence(ctx context.Context) error {
	why, err := h.metalNetwork.Held(ctx)
	if err == nil && why != "" {
		err = fmt.Errorf("%w: %s", metal.ErrConflict, why)
	}
	return err
}

func (h *Handler) lockMetalPort(ctx context.Context, id string, wait time.Duration) (context.Context, func(), bool, error) {
	if h.sdnLock == nil {
		return nil, nil, false, httpx.NewError(503, 503, "Metal ports are unavailable")
	}
	return h.sdnLock.HoldWork(ctx, "metal-port:"+id, time.Minute, wait)
}

// metalPort is the port of a lease as it was recorded, else as the site file, the machine and the address describe it.
// A recorded port can so be watched and closed without a site file.
func (h *Handler) metalPort(ctx context.Context, id string) (*pve.MetalPort, error) {
	s := h.metalNetwork
	if s == nil || h.pveFor == nil {
		return nil, httpx.NewError(503, 503, "Metal ports are unavailable")
	}
	b, err := s.Network(ctx, id)
	if errors.Is(err, metal.ErrNotFound) {
		return nil, fmt.Errorf("%w: the lease holds no private address", metal.ErrConflict)
	}
	if err != nil {
		return nil, err
	}
	es, err := h.esSvc.Get(ctx, b.ServiceID)
	if err != nil {
		return nil, err
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return nil, err
	}
	p := &pve.MetalPort{Service: ps, CIDRPool: es.PVENetworkConfig().CIDRPool, Journal: s}
	saved, err := s.PortIdentity(ctx, id)
	if err != nil {
		return nil, err
	}
	if saved != nil {
		p.MetalPortSpec = saved.MetalPortSpec
	} else if p.MetalPortSpec, _, err = h.metalPortSpec(ctx, ps, b); err != nil {
		return nil, err
	}
	p.WorkerRules = func(ctx context.Context) (*pve.MetalWorkerPortPolicy, bool, error) {
		held, err := s.BoundWorkerForLease(ctx, id)
		if errors.Is(err, metal.ErrNotFound) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if held.Binding != b {
			return nil, false, metal.ErrConflict
		}
		if held.Detach != nil && held.Detach.Step == metal.DetachFence {
			return nil, false, fmt.Errorf("%w: a detach is removing the worker rules of this port", metal.ErrConflict)
		}
		return h.metalWorkerPortPolicy(ctx, held)
	}
	p.Blocked = func(ctx context.Context) ([]string, error) { return s.BlockedEndpoints(ctx, id) }
	p.Admit = func(ctx context.Context) error {
		row, err := s.Port(ctx, id)
		if err != nil {
			return err
		}
		if !row.Open() {
			return fmt.Errorf("%w: the port is no longer wanted open", metal.ErrConflict)
		}
		return h.checkMetalPort(ctx, p, row.Reopens)
	}
	return p, nil
}

func (h *Handler) metalPortSpec(ctx context.Context, ps *pve.Service, b metal.NetworkBinding) (pve.MetalPortSpec, metal.Identity, error) {
	if h.metalSite == nil {
		return pve.MetalPortSpec{}, metal.Identity{}, fmt.Errorf("%w: a port needs the Metal site file", metal.ErrConflict)
	}
	l, err := h.metalNetwork.Lease(ctx, b.LeaseID)
	if err != nil {
		return pve.MetalPortSpec{}, metal.Identity{}, err
	}
	m, err := h.metalNetwork.Machine(ctx, l.MachineID)
	if err != nil {
		return pve.MetalPortSpec{}, metal.Identity{}, err
	}
	i, w := m.Identity, h.metalSite
	ca := ps.C.ClusterCAFingerprint(ctx, i.ProxmoxNode)
	if ca == "" {
		return pve.MetalPortSpec{}, i, fmt.Errorf("node %s did not report the certificate of its cluster", i.ProxmoxNode)
	}
	return pve.MetalPortSpec{LeaseID: l.ID, ProjectID: l.ProjectID, ServiceID: b.ServiceID, ClusterCA: ca, Node: i.ProxmoxNode, Generation: l.Generation,
		Template: w.PortTemplate, Storage: w.PortStorage, WireBridge: w.Bridge, MAC: i.DataMAC, WireVLAN: i.WireVLAN, MTU: w.MTU,
		VNet: b.VNet, CIDR: b.CIDR, IP: b.IP, Gateway: b.Gateway}, i, nil
}

// checkMetalPort reads again what a port must agree with before it may open. The rule on the node is not among it: the
// API cannot see it, and the guard on the node holds it. delivered: see checkMetalQualified.
func (h *Handler) checkMetalPort(ctx context.Context, p *pve.MetalPort, delivered bool) error {
	if err := p.Validate(ctx); err != nil {
		return err
	}
	b, err := h.metalNetwork.Network(ctx, p.LeaseID)
	if err != nil {
		return err
	}
	now, machine, err := h.metalPortSpec(ctx, p.Service, b)
	if err != nil {
		return err
	}
	if now != p.MetalPortSpec {
		return fmt.Errorf("%w: the site file or the cluster is not the one the port VM was made for", metal.ErrConflict)
	}
	proj, err := h.svc.GetProjectByID(ctx, b.ProjectID)
	if err != nil {
		return err
	}
	es, err := h.esSvc.Get(ctx, b.ServiceID)
	if err != nil {
		return err
	}
	if !h.metalProviderOK(proj, es, machine.Site) {
		return fmt.Errorf("%w: the project or its provider is not enabled at the site of the machine", metal.ErrConflict)
	}
	return h.checkMetalNetwork(ctx, es, p.Service, b.NetworkRequest, machine, delivered)
}

// checkMetalNetwork is the gate before an address is held and before a port opens.
func (h *Handler) checkMetalNetwork(ctx context.Context, es *externalservice.ExternalService, ps *pve.Service, in metal.NetworkRequest, m metal.Identity, delivered bool) error {
	if h.metalSite != nil { // without a site file there is no wire of ours to qualify and nothing to open
		if err := h.checkMetalQualified(ctx, es, ps, m, delivered); err != nil {
			return err
		}
	}
	if err := ps.CheckMetalVNet(ctx, in.ProjectID, in.VNet, in.CIDR, m.ProxmoxNode); err != nil {
		return pveVolumeErr(err)
	}
	netCfg := es.PVENetworkConfig()
	if err := ps.CheckIsolation(ctx, netCfg.CIDRPool, netCfg.BlockedCIDRs, netCfg.SandboxCIDRs, es.PVESandboxEndpoints()...); err != nil {
		return httpx.NewError(409, 409, "Metal requires verified provider isolation rules")
	}
	return nil
}

func metalPortErr(err error) error {
	if err == nil || errors.Is(err, metal.ErrConflict) || errors.Is(err, metal.ErrNotFound) {
		return err
	}
	return pveVolumeErr(err)
}

// metalPortReason is what the operator reads. The words of Proxmox stay in the log.
func metalPortReason(err error) string {
	var ce *pve.ConflictError
	var he *httpx.HTTPError
	switch {
	case errors.As(err, &he):
		return he.Msg
	case errors.As(err, &ce):
		return ce.Msg
	case errors.Is(err, metal.ErrConflict):
		return err.Error()
	}
	return metalPortUnverified
}

func (h *Handler) wakeMetalPorts() {
	select {
	case h.metalWake <- struct{}{}:
	default:
	}
}

// RunMetalPorts keeps every saved port as it is wanted and carries on every detach of a worker. It runs with the
// operator routes off too: a port that is open still needs a watcher. A slow port holds up no other one.
func (h *Handler) RunMetalPorts(ctx context.Context) {
	var passes sync.WaitGroup
	defer passes.Wait()
	tick := time.NewTicker(metalPortEvery)
	defer tick.Stop()
	for {
		ids, err := h.metalNetwork.PortLeases(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("Metal ports could not be read; no port is checked", "err", err)
		}
		for _, id := range ids {
			passes.Go(func() {
				if err := h.ReconcileMetalPort(ctx, id); err != nil && ctx.Err() == nil {
					slog.Error("Metal port pass failed", "lease", id, "err", err)
				}
			})
		}
		leaving, err := h.metalNetwork.LeavingWorkers(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("Metal worker detaches could not be read; none goes on", "err", err)
		}
		for _, hold := range leaving {
			passes.Go(func() {
				if err := h.ReconcileMetalDetach(ctx, hold); err != nil && ctx.Err() == nil {
					slog.Error("Metal worker detach pass failed", "lease", hold.LeaseID, "err", err)
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-h.metalWake:
		}
	}
}

// ReconcileMetalPort is one pass over one port. Only the holder of the port's lock changes or judges it; whoever finds
// the lock taken leaves, because the holder looks again when what is wanted changed meanwhile.
func (h *Handler) ReconcileMetalPort(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	ctx, release, ok, err := h.lockMetalPort(ctx, id, 0)
	if err != nil || !ok {
		return err
	}
	defer release()
	if why, err := h.metalNetwork.Held(ctx); err != nil || why != "" {
		return err
	}
	row, err := h.metalNetwork.Port(ctx, id)
	for err == nil {
		opening := row.Open() && row.Seen != metal.PortCustomer
		if row.Seen == metal.PortDeleted || opening && row.CheckError != "" && row.CheckError != metalPortUnverified && row.CheckedAt != nil && time.Since(*row.CheckedAt) < metalPortRetry {
			return nil
		}
		check := h.checkPortStage(ctx, row)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var now metal.Port
		if now, err = h.metalNetwork.SavePort(ctx, id, check); err != nil {
			break
		}
		if check.Drift {
			slog.Error("Metal port changed outside the portal: it is being closed and its lease is quarantined", "lease", id, "reason", check.Fault)
		} else if check.Fault == metalPortRestarted && row.Fault != check.Fault {
			slog.Warn("Metal port VM was stopped or started again: its port is being opened again", "lease", id)
		} else if check.Error != "" && check.Error != row.CheckError {
			slog.Error("Metal port is not verified", "lease", id, "stage", check.Seen, "reason", check.Error)
		}
		// A restarted port goes on at once, for as long as it gets further.
		restarted := now.Fault == metalPortRestarted && (row.Fault != now.Fault || row.Seen != now.Seen)
		if now.Open() == row.Open() && !(now.Open() && restarted) {
			return nil
		}
		row = now
	}
	if errors.Is(err, metal.ErrNotFound) { // retired meanwhile
		return nil
	}
	return err
}

func (h *Handler) checkPortStage(ctx context.Context, row metal.Port) metal.PortCheck {
	out := metal.PortCheck{Seen: row.Seen, Fault: row.Fault}
	if !row.Open() && row.VMID == 0 { // nothing was recorded, so nothing was ever started
		out.Seen = metal.PortClosed
		return out
	}
	unsure := func(err error) metal.PortCheck {
		slog.Warn("Metal port check", "lease", row.LeaseID, "err", err)
		out.Error = metalPortReason(err)
		return out
	}
	p, err := h.metalPort(ctx, row.LeaseID)
	if err != nil {
		return unsure(err)
	}
	p.Task = func(up pve.UPID) { out.Task = string(up) }
	var refused *pve.ConflictError
	switch {
	case !row.Open():
		if err := p.SetStage(ctx, metal.PortClosed); err != nil {
			return unsure(err)
		}
		if row.Seen == metal.PortClosed && row.Verified && out.Task != "" {
			out.Drift, out.Fault = true, "The links of the closed port were opened outside the portal"
		} else if row.Wanted == metal.PortCustomer {
			out.Fault = metalPortSuspended
		} else if row.Fault == metalPortSuspended || row.Fault == metalPortRestarted {
			out.Fault = "" // returned meanwhile: it does not open again
		}
		out.Seen = metal.PortClosed
	case row.Seen == metal.PortCustomer:
		o, err := p.Observe(ctx)
		switch {
		case row.Reopens && errors.Is(err, pve.ErrPortRestarted) && row.Fault != metalPortRestarted:
			// Saved before anything is changed: a pass that stops half way must not take our own close for somebody's.
			out.Fault, out.Error = metalPortRestarted, metalPortRestarted
		case row.Reopens && errors.Is(err, pve.ErrPortRestarted):
			if err := p.SetStage(ctx, metal.PortClosed); err != nil {
				return unsure(err)
			}
			out.Seen = metal.PortClosed
		case err == nil && o.Stage == metal.PortCustomer:
			out.Fault = ""
		case err == nil && row.CheckError != "": // it was closed when its opening could not be read back: open it again
			out.Seen = metal.PortClosed
		case err == nil:
			out.Drift, out.Fault = true, "The links of the open port were closed outside the portal"
		case errors.As(err, &refused):
			out.Drift, out.Fault = true, refused.Msg
		default: // no answer proves nothing, neither that it is open nor that it is closed
			return unsure(err)
		}
	default:
		if row.Reopens && row.Fault == metalPortRestarted { // only the port that was open before may open again
			if _, err := p.Observe(ctx); errors.As(err, &refused) && !errors.Is(err, pve.ErrPortRestarted) {
				out.Drift, out.Fault = true, refused.Msg
				return out
			}
		}
		tried := false
		err := p.SetStage(ctx, metal.PortClosed)
		if err == nil {
			err = p.EnsurePort(ctx)
		}
		if err == nil {
			tried = true
			err = p.SetStage(ctx, metal.PortCustomer)
		}
		if err == nil {
			out.Seen, out.Fault = metal.PortCustomer, ""
			return out
		}
		if tried && p.SetStage(ctx, metal.PortClosed) != nil {
			out.Seen = metal.PortCustomer // it may be open: the next pass must look, not wait
		}
		return unsure(err)
	}
	return out
}
