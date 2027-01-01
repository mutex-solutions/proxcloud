package project

// cloud_lb_cluster_tls.go — TLS for a cluster's Services. proxcloud.io/lb-certificate names certificates
// of the credential's project by id. Only proxcloud.io/lb-tls-secret sends anything beyond the annotation.
//
// The cluster's controller sends the hash of each Secret a Service names. A hash this portal holds no certificate
// for is asked for in the answer, and the controller sends that Secret once. What arrives is checked exactly as a
// certificate a tenant uploads (pve.CheckLBCertificate: the key fits the certificate, RSA of 2048 to 8192 bits or
// ECDSA P-256 / P-384, a chain of five at most that signs in order, 16 KiB, no passphrase) and stored as a row of
// lb_certificates, sealed with the portal's key. The row belongs to the cluster's balancer and to no project
// (lbClusterCertOwner): its blob opens for that cluster and that row alone, no route of a project lists, names or
// deletes it, and it goes with the cluster. The cluster's state holds the hashes; nothing but the sealed blob and an
// appliance's certificate file holds a key, and no log line, audit event, Event or error text holds any of it.
//
// From the row on a certificate travels as one of the project's does: a file named by its chain's SHA-256, written
// before the config that names it, the standby first, checked and rolled back with the config (pve/lbtls.go). A
// Secret that changed is another hash: a new row, a new file, a new config line, one push; the file of before goes
// from the appliances after the new config was seen to be served, and its row when no state names it any more.
//
// A Service with no usable certificate gets no new address. An existing Service keeps its old certificate.
// A port newly marked for TLS must close rather than fall back to plaintext when the change does not fit.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	// lbClusterCertRows is how many certificate rows a cluster may leave behind before the ones no Service names
	// go at once, whatever their age.
	lbClusterCertRows = 4 * lbgw.MaxClusterCerts
	// lbClusterCertKeep is how long a row no state names is kept: a pass that started before the row's state was
	// stored must not take it for a leftover.
	lbClusterCertKeep = 5 * time.Minute
	lbClusterNoKeyMsg = "The portal takes no TLS certificate: it has no encryption key to protect one with. Ask your operator"
)

// lbClusterCertOwner is what a cluster's certificate rows carry where a project's carry the project id. No project
// has such an id, so no project's list, listener or teardown reaches them, and the blob is sealed to it.
func lbClusterCertOwner(clusterID string) string { return "lbc:" + clusterID }

// lbClusterCertID is the id of the row of the Secret content hash in cluster clusterID: the same content in two
// clusters is two rows, each sealed to its own.
func lbClusterCertID(clusterID, hash string) string {
	sum := sha256.Sum256([]byte(clusterID + "\x00" + hash))
	return hex.EncodeToString(sum[:])
}

// lbClusterCertRowsOf reads the cluster's certificate rows by the hash of the Secret each came from. Without a store
// there are none.
func (h *Handler) lbClusterCertRowsOf(ctx context.Context, clusterID string) (map[string]*lbCertificate, error) {
	out := map[string]*lbCertificate{}
	if h.lbCerts == nil {
		return out, nil
	}
	var rows []lbCertificate
	if err := h.lbCerts.Find(ctx, pgdoc.M{"projectId": lbClusterCertOwner(clusterID)}, &rows); err != nil {
		return nil, err
	}
	for i := range rows {
		out[rows[i].SecretHash] = &rows[i]
	}
	return out, nil
}

// lbClusterProjectCerts looks up only ids of this cluster's project. No other
// project's row, or even the cluster's own Secret rows, can satisfy an id.
func (h *Handler) lbClusterProjectCerts(ctx context.Context, projectID string, services []lbgw.Service) (map[string]*lbCertificate, error) {
	var ids []string
	for i := range services {
		ids = append(ids, lbgw.CertificateIDs(&services[i])...)
	}
	if len(ids) == 0 || h.lbCerts == nil {
		return nil, nil
	}
	var rows []*lbCertificate
	if err := h.lbCerts.Find(ctx, pgdoc.M{"projectId": projectID, "_id": pgdoc.M{"$in": ids}}, &rows); err != nil {
		return nil, err
	}
	byID := map[string]*lbCertificate{}
	for _, c := range rows {
		if !c.forFunctionDomain() {
			byID[c.ID] = c
		}
	}
	return byID, nil
}

// Admission and apply must agree on a bad certificate. A store error still stops the pass.
func lbClusterCertUnavailable(err error) bool {
	var later certNotNow
	return errors.As(err, &later) || errors.Is(err, textcrypt.ErrBlob) || errors.Is(err, textcrypt.ErrBlobKey)
}

// lbClusterTLS is the certificate part of a controller's request (LBClusterState). It takes the certificates that
// were asked for, and answers: the Services to store, the hashes every row of which must stay (lbgw.State.CertHashes),
// what to answer for the Services whose TLS is not as the request has it (by UID), and the hashes to ask for.
//
// Even a request without TLS can keep a TLS listener when a change does not fit. Record the certificates
// of the Services that lbClusterAdmit kept, not just those the controller sent.
func (h *Handler) lbClusterTLS(ctx context.Context, cred *lbgw.Credential, services []lbgw.Service, uploads []lbgw.CertificateData, lb *loadBalancer, nodes []string) (st *lbgw.State, held map[string]lbgw.ServiceStatus, need []string, err error) {
	st = &lbgw.State{ID: cred.ID, Nodes: nodes}
	var last *lbgw.State // the state as it was accepted last, read when a Service has to stay as it was
	was := func(uid string) (*lbgw.Service, error) {
		if last == nil {
			if last, err = h.lbGW.State(ctx, cred.ID); err != nil {
				return nil, err
			}
			if last == nil {
				last = &lbgw.State{}
			}
		}
		if i := slices.IndexFunc(last.Services, func(s lbgw.Service) bool { return s.UID == uid }); i >= 0 {
			return &last.Services[i], nil
		}
		return nil, nil
	}
	held = map[string]lbgw.ServiceStatus{}
	available := h.lbCerts != nil && h.lbCertKeys != nil
	project, err := h.lbClusterProjectCerts(ctx, cred.ProjectID, services)
	if err != nil {
		return nil, nil, nil, err
	}
	remember := func(s lbgw.Service) {
		for _, id := range lbgw.CertificateIDs(&s) {
			if st.CertificateUsers == nil {
				st.CertificateProject, st.CertificateUsers = cred.ProjectID, map[string][]string{}
			}
			lbAddCertUser(st.CertificateUsers, id, s.Namespace+"/"+s.Name)
		}
	}
	named := map[string]string{} // hash -> the first Secret that holds it, for people
	for _, s := range services {
		for _, c := range s.Certificates {
			if _, ok := named[c.SHA256]; c.SHA256 != "" && !ok {
				named[c.SHA256] = s.Namespace + "/" + c.Secret
			}
		}
	}
	var rows map[string]*lbCertificate
	if len(named) > 0 {
		if rows, err = h.lbClusterCertRowsOf(ctx, cred.ID); err != nil {
			return nil, nil, nil, err
		}
	}
	// Check each project id once, using the same content check as the apply.
	// One bad replacement must not hold up every Service on the pair.
	unusable := map[string]bool{}
	if available {
		for id, c := range project {
			if c.waits() {
				continue
			}
			if _, err := h.certContent(ctx, c); err != nil {
				if !lbClusterCertUnavailable(err) {
					return nil, nil, nil, err
				}
				unusable[id] = true
			}
		}
		if err := h.lbClusterTakeCerts(ctx, cred, rows, named, uploads); err != nil {
			return nil, nil, nil, err
		}
	}
	now := time.Now()
	for _, s := range services {
		if !lbgw.WantsTLS(&s) {
			st.Services = append(st.Services, s)
			continue
		}
		reason, problem, waiting := lbgw.ReasonInvalidCertificate, lbgw.CertProblem(&s), false
		if problem == "" && !available {
			reason, problem = lbgw.ReasonTLSNotAvailable, lbClusterNoKeyMsg
		}
		var events []lbgw.Event
		if problem == "" {
			for _, id := range lbgw.CertificateIDs(&s) {
				c := project[id]
				if c == nil {
					problem = "No such certificate in this project"
					break
				}
				if unusable[id] {
					problem = "The load balancer cannot use this certificate. Check it in the portal"
					break
				}
				waiting = waiting || c.waits()
			}
			if waiting && problem == "" {
				remember(s)
				reason, problem = lbgw.ReasonWaitingForCertificate, "The load balancer is waiting for the certificate"
			}
			for _, c := range s.Certificates {
				row := rows[c.SHA256]
				switch {
				case row == nil && len(rows) >= lbClusterCertRows:
					reason, problem = lbgw.ReasonTooLarge, lbClusterCertLimitMessage()
				case row == nil:
					waiting = true
					if !slices.Contains(need, c.SHA256) {
						need = append(need, c.SHA256)
					}
				case row.Refused != "":
					problem = "Secret " + s.Namespace + "/" + c.Secret + ": " + row.Refused
				case now.After(row.NotAfter):
					events = append(events, lbgw.Event{Type: "Warning", Reason: lbgw.ReasonCertificateExpired,
						Message: "The certificate of Secret " + s.Namespace + "/" + c.Secret + " expired on " + row.NotAfter.Format("2 January 2006") + ": clients will refuse it"})
				}
			}
		}
		if problem == "" && !waiting {
			st.Services = append(st.Services, s)
			if len(events) > 0 {
				held[s.UID] = lbgw.ServiceStatus{Events: events}
			}
			continue
		}
		prev, err := was(s.UID)
		if err != nil {
			return nil, nil, nil, err
		}
		switch {
		case prev != nil:
			kept, warning := lbClusterHoldTLS(*prev, s, reason, problem)
			st.Services = append(st.Services, kept)
			held[s.UID] = warning
		case reason == lbgw.ReasonWaitingForCertificate:
			held[s.UID] = lbgw.ServiceStatus{UID: s.UID, State: lbgw.StateBuilding, Message: problem}
		case problem != "":
			held[s.UID] = lbgw.ServiceStatus{UID: s.UID, State: lbgw.StateRefused, Reason: reason,
				Message: problem + ". The Service gets no address without its TLS certificate"}
		default:
			held[s.UID] = lbgw.ServiceStatus{UID: s.UID, State: lbgw.StateBuilding, Message: "The portal is taking the Service's TLS certificate"}
		}
	}
	if lb != nil && lb.Cluster != nil {
		if err := h.lbClusterAdmit(ctx, cred, lb, st, held, rows, was); err != nil {
			return nil, nil, nil, err
		}
	}
	// Keep the request's upload cache (including refusals) as well as every
	// certificate the admitted Services still use after a fallback.
	for hash := range named {
		st.CertHashes = append(st.CertHashes, hash)
	}
	for _, s := range st.Services {
		remember(s)
		for _, c := range s.Certificates {
			if c.SHA256 != "" && !slices.Contains(st.CertHashes, c.SHA256) {
				st.CertHashes = append(st.CertHashes, c.SHA256)
			}
		}
	}
	slices.Sort(st.CertHashes)
	slices.Sort(need)
	if !available {
		need = nil
	}
	return st, held, need[:min(len(need), lbgw.MaxClusterCerts)], nil // what one request may bring (lbgw.Request); the rest is asked next
}

// lbClusterAdmit gives the Services of a request (st) their room on the cluster's balancer lb, by the rule the
// converge goes by (lbClusterTurns): first every Service that has an address, as the last state has it (was), then
// what such a Service asks now. One that asks for more than is left stays as it was and is told so (held). A Service
// without an address is the converge's to place, with what the others leave; one whose certificates are over the
// cluster's limit is refused here, before the cluster sends them.
func (h *Handler) lbClusterAdmit(ctx context.Context, cred *lbgw.Credential, lb *loadBalancer, st *lbgw.State, held map[string]lbgw.ServiceStatus, secrets map[string]*lbCertificate, was func(uid string) (*lbgw.Service, error)) error {
	want, now, all := map[string]lbgw.Service{}, map[string]lbgw.Service{}, slices.Clone(st.Services)
	for _, s := range st.Services {
		want[s.UID] = s
	}
	svcs := lbClusterJoin(slices.Clone(lb.Cluster.Services), st.Services)
	for _, c := range svcs {
		if _, ok := want[c.UID]; !ok || c.VIP == "" {
			continue
		}
		prev, err := was(c.UID)
		if err != nil {
			return err
		}
		if prev != nil {
			now[c.UID], all = *prev, append(all, *prev)
		}
	}
	project, err := h.lbClusterProjectCerts(ctx, cred.ProjectID, all)
	if err == nil && secrets == nil && slices.ContainsFunc(all, func(s lbgw.Service) bool { return len(s.Certificates) > 0 }) {
		secrets, err = h.lbClusterCertRowsOf(ctx, cred.ID) // only a previous configuration names a Secret
	}
	if err != nil {
		return err
	}
	room := &lbClusterRoom{cluster: cred.ID, nodes: st.Nodes, secrets: secrets, project: project, svcs: svcs, has: map[string]lbgw.Service{}}
	for _, t := range lbClusterTurns(svcs, now, want) {
		uid := t.svc.UID
		why := room.take(t.svc)
		if serving, ok := room.has[uid]; why != "" && ok {
			want[uid], held[uid] = lbClusterHoldTLS(serving, t.svc, lbgw.ReasonTooLarge, why)
			room.has[uid] = want[uid] // what it serves, or less: a port that was to end TLS is closed
		} else if why == lbClusterCertLimitMessage() && svcs[t.at].VIP == "" {
			delete(want, uid)
			held[uid] = lbgw.ServiceStatus{UID: uid, State: lbgw.StateRefused, Reason: lbgw.ReasonTooLarge, Message: why}
		}
	}
	stored := st.Services[:0:0] // a new list: the request's own is answered from
	for _, s := range st.Services {
		if w, ok := want[s.UID]; ok {
			stored = append(stored, w)
		}
	}
	st.Services = stored
	return nil
}

// At a capacity limit either source can mark a port for TLS. Keep the address even if no port remains.
// Outside that fallback, preserve the existing hold for an unavailable Secret. A malformed project id
// still asks for TLS, so use the port selection, not EndsTLS (which needs a valid id).
func lbClusterHoldTLS(old, want lbgw.Service, reason, problem string) (lbgw.Service, lbgw.ServiceStatus) {
	kept := ". The load balancer keeps serving the Service as it did before this change"
	if lbgw.WantsTLS(&old) {
		kept += ", with the certificate it had"
	}
	if lbgw.WantsTLS(&want) && (reason == lbgw.ReasonTooLarge || lbgw.HasProjectCertificates([]lbgw.Service{old, want})) {
		before, _, _ := lbgw.ServiceOptions(&old)
		after, _, _ := lbgw.ServiceOptions(&want)
		old.Ports = slices.DeleteFunc(slices.Clone(old.Ports), func(p lbgw.Port) bool {
			return p.Protocol != "UDP" && !before.EndsTLS(&old, p) && (after.TLSPorts == nil || slices.Contains(after.TLSPorts, p.Port)) &&
				slices.ContainsFunc(want.Ports, func(q lbgw.Port) bool { return q.Protocol != "UDP" && q.Port == p.Port })
		})
		kept = ". The Service keeps its address and existing TLS ports. New TLS ports stay closed"
	}
	if problem == "" { // no warning while a Secret is on the way
		return old, lbgw.ServiceStatus{}
	}
	return old, lbgw.ServiceStatus{Events: []lbgw.Event{{Type: "Warning", Reason: reason, Message: problem + kept}}}
}

func lbClusterCertLimitMessage() string {
	return fmt.Sprintf("A cluster's load balancer holds at most %d certificates: name fewer TLS Secrets or project certificates in the cluster's Services", lbgw.MaxClusterCerts)
}

// lbClusterTakeCerts checks and stores the certificates of a request. One is taken only when a Service of this very
// request names its hash and the cluster has no row for it: the portal computes the hash itself, so a controller
// cannot file a certificate under another's. A certificate the check refuses is remembered by its hash with the
// reason and without its content, so it is not asked for again while the Secret stays as it is.
func (h *Handler) lbClusterTakeCerts(ctx context.Context, cred *lbgw.Credential, rows map[string]*lbCertificate, named map[string]string, uploads []lbgw.CertificateData) error {
	owner := lbClusterCertOwner(cred.ID)
	for _, up := range uploads {
		hash := lbgw.SecretHash([]byte(up.Certificate), []byte(up.PrivateKey))
		secret, asked := named[hash]
		if !asked || rows[hash] != nil {
			continue
		}
		if len(rows) >= lbClusterCertRows {
			// Rows nothing names any more, of Secrets that changed faster than the passes cleared up after them. A
			// row the stored state names stays: a Service that is held as it was served (lbClusterTLS) is not in
			// this request with the certificate it is served with, and without the row its port would leave the
			// balancer at the next pass.
			last, err := h.lbGW.State(ctx, cred.ID)
			if err != nil {
				return err
			}
			for have, row := range rows {
				if _, ok := named[have]; ok || (last != nil && slices.Contains(last.CertHashes, have)) {
					continue
				}
				if _, err := h.lbCerts.DeleteOne(ctx, pgdoc.M{"_id": row.ID, "projectId": owner}); err != nil {
					return err
				}
				delete(rows, have)
			}
			if len(rows) >= lbClusterCertRows {
				continue // every row is named: the Service is told that the cluster names too many (lbClusterTLS)
			}
		}
		now := time.Now().UTC()
		row := &lbCertificate{ID: lbClusterCertID(cred.ID, hash), ProjectID: owner, Name: secret, CreatedAt: &now, SecretHash: hash}
		info, bundle, _, refused := pve.CheckLBCertificate(up.Certificate, up.PrivateKey, now)
		if refused != "" {
			row.Refused = refused
		} else {
			keyID, blob, err := h.lbCertKeys.Seal([]byte(bundle), lbCertAAD(owner, row.ID))
			if err != nil {
				return errors.New("a certificate of the cluster could not be sealed")
			}
			row.LBCertificate, row.KeyID, row.Sealed = info, keyID, base64.StdEncoding.EncodeToString(blob)
		}
		if err := h.lbCerts.Upsert(ctx, row.ID, row); err != nil {
			return err
		}
		rows[hash] = row
		h.lbClusterCertAudit(cred, row)
	}
	return nil
}

// lbClusterCertAudit records a certificate taken from a cluster's Secret, or refused: the Secret's name and what
// the certificate says in public. Nothing of the key, and not the hash of the Secret's content.
func (h *Handler) lbClusterCertAudit(cred *lbgw.Credential, row *lbCertificate) {
	if h.audit == nil {
		return
	}
	ev := audit.SystemEvent()
	ev.RequestInterface, ev.EventContext = audit.InterfaceLBGateway, audit.ContextProject
	ev.Actor = &audit.AuditActor{Type: audit.ActorSystem, ID: lbgw.TokenID(cred.ID), DisplayName: "load balancer controller " + cred.ID}
	ev.Action, ev.Outcome = audit.ActionCreate, audit.OutcomeSuccess
	ev.ResourceType, ev.ResourceID, ev.ProjectID = audit.ResourceLoadBalancer, cred.ID, cred.ProjectID
	ev.ResourceMetadata = map[string]any{"field": "lbCertificate", "clusterId": cred.ID, "secret": row.Name, "certificateId": row.ID,
		"fingerprint": row.Fingerprint, "subject": row.Subject, "notAfter": row.NotAfter}
	if row.Refused != "" {
		ev.Action, ev.Outcome, ev.ErrorMessage = audit.ActionDeny, audit.OutcomeFailure, "certificate refused: "+row.Refused
		ev.ResourceMetadata = map[string]any{"field": "lbCertificate", "clusterId": cred.ID, "secret": row.Name}
	}
	h.audit.LogAsync(ev)
}

// lbClusterCertNames writes the certificates of the TLS listeners of Service w into them: the rows' ids, which the
// apply opens (lbResolveCerts), and their files, which the config names. A hash without a usable row is left out; a
// listener left with none gets no frontend (pve.renderHAProxy), never one without TLS.
func lbClusterCertNames(clusterID string, w lbgw.Service, rows map[string]*lbCertificate) (ids, files []string) {
	if ids = lbgw.CertificateIDs(&w); len(ids) > 0 {
		for _, id := range ids {
			if c := rows[id]; c.serves() {
				files = append(files, c.File)
			}
		}
		return ids, files
	}
	for _, c := range w.Certificates {
		row := rows[c.SHA256]
		if row == nil || row.Refused != "" || row.File == "" || slices.Contains(files, row.File) {
			continue
		}
		ids, files = append(ids, lbClusterCertID(clusterID, c.SHA256)), append(files, row.File)
	}
	return ids, files
}

// Every TLS source has files. Only project certificates have ids and a
// Service name here: these guard deletion and appear on the certificate page.
type lbClusterBinding struct {
	Service string   `json:"service,omitempty"`
	IDs     []string `json:"ids,omitempty"`
	Files   []string `json:"files"`
}

// Successive attempts can each lose their reply. Keep the union, not just the
// last attempt. Confirmed users are already protected by TLSBindings.
func (a *lbAppliance) recordPendingCerts(bindings map[string]lbClusterBinding) bool {
	changed := false
	for key, b := range bindings {
		old := a.TLSBindings[key]
		for _, id := range b.IDs {
			if old.Service == b.Service && slices.Contains(old.IDs, id) {
				continue
			}
			if a.PendingProjectCerts == nil {
				a.PendingProjectCerts = map[string][]string{}
			}
			if lbAddCertUser(a.PendingProjectCerts, id, b.Service) {
				changed = true
			}
		}
	}
	return changed
}

// Each side of a partially updated pair can have different files. Reuse only
// those confirmed on this appliance for this Service and port. Without any,
// leave the TLS listener without a frontend, never a plaintext bind.
func lbClusterBindings(lb *loadBalancer, a *lbAppliance, config string) (string, map[string]lbClusterBinding) {
	if lb.Cluster == nil || !lb.HasTLS() {
		return config, nil
	}
	byVIP := map[string]lbClusterSvc{}
	for _, s := range lb.Cluster.Services {
		byVIP[s.VIP] = s
	}
	bindings := map[string]lbClusterBinding{}
	spec := lb.LBSpec
	changed := false
	for i, l := range lb.Listeners {
		if len(l.Certificates) == 0 {
			continue
		}
		s := byVIP[l.VIP]
		key := fmt.Sprintf("%s:%d", s.UID, l.Port)
		b := lbClusterBinding{Files: l.CertFiles}
		if len(lb.Cluster.ProjectCerts[l.Certificates[0]]) != 0 {
			b.Service, b.IDs = s.Namespace+"/"+s.Name, l.Certificates
		}
		if slices.ContainsFunc(b.IDs, func(id string) bool { return lb.Cluster.heldCerts[id] }) {
			b = a.TLSBindings[key]
			if !slices.Equal(l.CertFiles, b.Files) {
				if !changed {
					spec.Listeners = slices.Clone(lb.Listeners)
					changed = true
				}
				spec.Listeners[i].CertFiles = b.Files
			}
		}
		if len(b.Files) > 0 {
			bindings[key] = b
		}
	}
	if changed {
		config = pve.RenderClusterHAProxy(spec, lb.VIPs)
	}
	return config, bindings
}

// lbClusterPruneCerts deletes the cluster's certificate rows no state names any more, once they are lbClusterCertKeep
// old. It runs after a pass that left the balancer settled, under the cluster's converge lock: no apply reads a row
// then. An error is the next pass's to try again.
func (h *Handler) lbClusterPruneCerts(ctx context.Context, clusterID string) error {
	if h.lbCerts == nil {
		return nil
	}
	rows, err := h.lbClusterCertRowsOf(ctx, clusterID)
	if err != nil || len(rows) == 0 {
		return err
	}
	// The state as it is now, not as the pass read it: a request may have named another certificate since.
	st, err := h.lbGW.State(ctx, clusterID)
	if err != nil {
		return err
	}
	for hash, row := range rows {
		if st != nil && slices.Contains(st.CertHashes, hash) {
			continue
		}
		if row.CreatedAt != nil && time.Since(*row.CreatedAt) < lbClusterCertKeep {
			continue
		}
		if _, err := h.lbCerts.DeleteOne(ctx, pgdoc.M{"_id": row.ID, "projectId": lbClusterCertOwner(clusterID)}); err != nil {
			return err
		}
	}
	return nil
}
