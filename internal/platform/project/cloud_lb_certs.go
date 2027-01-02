package project

// cloud_lb_certs.go — the TLS certificates of a project, which its load balancers' tls and https listeners present:
//
//	GET    /api/v1/project/{id}/certificates           list (what each certificate says, and where it is in service)
//	POST   /api/v1/project/{id}/certificates           upload {name, certificate, privateKey}: PEM chain and PEM key; or
//	                                                   {name, acme}: the portal gets it (cloud_cert_issue.go)
//	GET    /api/v1/project/{id}/certificates/{certId}  one certificate
//	PUT    /api/v1/project/{id}/certificates/{certId}  new content {certificate, privateKey, acceptLostNames}, or {acme}
//	DELETE /api/v1/project/{id}/certificates/{certId}  409 while a listener names it or another place uses it
//
// A certificate has an id that never changes and content that does. A listener names the id, so new content needs no
// change of a listener: each balancer that names it gets a new file and a new config line in one checked push
// (pve/lbtls.go), and the certificate's places say where the new content was seen in service (lbCertPlaces). A row may
// also stand for a certificate that is still being issued: it has no content yet, a listener may name it all the same,
// and the first content reaches the balancer as any other.
//
// The chain and the key are stored as one blob sealed with the portal's encryption key (textcrypt.BlobKeys, AES-GCM),
// bound to the project and the certificate's id: a blob copied to another row does not open. Without a key of the
// portal nothing is stored and nothing is served: the upload answers 503. No route returns the key, and no log line
// or audit event holds it; the only place it is written to is the certificate directory of an appliance.

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	// lbMaxProjectCerts is how many certificates a project holds.
	lbMaxProjectCerts = 50

	// The status of a certificate; a row without one is an upload in service. ISSUING and WAITING are of one that has
	// no content yet: it is being issued, or that waits for somebody to do something.
	lbCertActive  = "ACTIVE"
	lbCertIssuing = "ISSUING"
	lbCertWaiting = "WAITING"

	// What a place is to a certificate (lbCertPlace). CURRENT alone says that the content of now was seen in service on
	// every appliance; PARTIAL, that it was on some of them.
	lbPlaceWaiting  = "WAITING"
	lbPlaceUpdating = "UPDATING"
	lbPlaceCurrent  = "CURRENT"
	lbPlacePartial  = "PARTIAL"
	lbPlaceBehind   = "BEHIND"
	// lbPlaceUpdatingFor is how long a push may be under way before the place reads BEHIND: past the platform's own
	// retries (lbRetry).
	lbPlaceUpdatingFor = 5 * time.Minute

	// lbCertTryNow is what brings a certificate to a balancer after the platform's own retries without a wait for the loop
	// (DeliverCertificates), which tries every five minutes unless the operator turned the maintenance jobs off. The console
	// saves a balancer only when something was changed, and a customer who no longer has the key file has that way alone.
	lbCertTryNow = "To try again now, choose Replace again with the same files, or save any change of the load balancer"
	// lbCertTrySave is lbCertTryNow of one the portal gets: nobody has its files, and Replace would end its renewals.
	lbCertTrySave = "To try again now, save any change of the load balancer"

	lbCertNoKeyMsg = "TLS certificates are not available: the portal has no encryption key to protect them with. Ask the operator to set an encryption key of 32 characters or more"
)

// SetLBCertificates wires the lb_certificates collection and the key its blobs are sealed with (keys nil: no
// certificate is taken or served).
func (h *Handler) SetLBCertificates(s *pgdoc.Store, keys *textcrypt.BlobKeys) {
	h.lbCerts, h.lbCertKeys = s, keys
}

// lbCertificate is a row of lb_certificates. Sealed is never part of an answer (lbCertView).
type lbCertificate struct {
	ID        string     `json:"id"`
	ProjectID string     `json:"projectId"`
	Name      string     `json:"name"`
	CreatedAt *time.Time `json:"createdAt"`
	CreatedBy string     `json:"createdBy,omitempty"`
	// Generation counts the contents the certificate has had (0: a row from before it, which had one), and UpdatedAt is
	// when the one of now came.
	Generation int        `json:"generation,omitempty"`
	UpdatedAt  *time.Time `json:"updatedAt,omitempty"`
	Status     string     `json:"status,omitempty"`
	pve.LBCertificate
	KeyID  string `json:"keyId"`  // the portal key the blob is sealed with (public)
	Sealed string `json:"sealed"` // base64 of the sealed chain and key
	// A certificate of a Kubernetes cluster's Service (cloud_lb_cluster_tls.go): ProjectID is the cluster's owner
	// name, not a project. SecretHash is the hash of the Secret it came from; Refused, when the check refused that
	// Secret, is why, and such a row holds no certificate.
	SecretHash string `json:"secretHash,omitempty"`
	Refused    string `json:"refused,omitempty"`
	// ACME is what the portal is to get by itself, absent for an upload, and Issued what the content of now was ordered as:
	// where the two differ an order is due (cloud_cert_issue.go). Source is acme for a certificate that began that way or has
	// content the portal got; an upload the portal takes over is one until then. MadeFor is the owner it was made for
	// (CertificateEnsure): it goes with its last use, and no customer changes what it is for.
	Source  string      `json:"source,omitempty"`
	ACME    *lbCertACME `json:"acme,omitempty"`
	Issued  *lbCertACME `json:"issued,omitempty"`
	MadeFor string      `json:"madeFor,omitempty"`
	// Window is when the authority wants the content of now renewed. CheckedAt is when the portal last knew that it may be
	// brought anywhere (certWatch), and RenewAsked when customers asked for a renewal in the last 7 days.
	Window     *certWindow `json:"window,omitempty"`
	CheckedAt  *time.Time  `json:"checkedAt,omitempty"`
	RenewAsked []time.Time `json:"renewAsked,omitempty"`
	// RevokeUpTo is the last generation whose certificate somebody asked to have revoked, and Revoked the last one that is
	// (cloud_cert_revoke.go). The content of now is one of them until the next one is there.
	RevokeUpTo int `json:"revokeUpTo,omitempty"`
	Revoked    int `json:"revoked,omitempty"`

	since int // certWatch.since, where certMark was asked for it
}

// lbCertACME is what the portal asks an authority for.
type lbCertACME struct {
	Names     []string `json:"names"`
	Authority string   `json:"authority"`
	KeyType   string   `json:"keyType"`
}

// waits: the certificate is still being issued and never had content.
func (c *lbCertificate) waits() bool {
	return c.Sealed == "" && (c.Status == lbCertIssuing || c.Status == lbCertWaiting)
}

// serves: there is a certificate, and a listener that names it presents it.
func (c *lbCertificate) serves() bool { return c != nil && !c.waits() }

// generation is what the API says of it: 1 for a certificate from before generations, 0 for one without content.
func (c *lbCertificate) generation() int {
	if c.waits() {
		return 0
	}
	return max(c.Generation, 1)
}

// lbCertView is a certificate as the API answers it: everything but the blob.
type lbCertView struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  *time.Time `json:"createdAt"`
	UpdatedAt  *time.Time `json:"updatedAt,omitempty"`
	Generation int        `json:"generation"`
	Status     string     `json:"status"`
	pve.LBCertificate
	// What the portal gets by itself (certFill): what was asked for, why it is not there yet, and what somebody has to do.
	Source    string          `json:"source"` // upload, acme
	Names     []string        `json:"names"`  // that were asked for, else DNSNames
	ACME      *lbCertACME     `json:"acme,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	NextTryAt *time.Time      `json:"nextTryAt,omitempty"`
	RenewAt   *time.Time      `json:"renewAt,omitempty"`
	Items     []dnsnames.Item `json:"items,omitempty"`
	Alarms    []certAlarmView `json:"alarms,omitempty"`
	// Public is of the content of now, when the portal got it: every client trusts it. ACME may ask for another authority already.
	Public *bool `json:"public,omitempty"`
	// Revoked says that the content of now is, whatever Revocation speaks of: that is the one of what the portal got so far that
	// is still to be done. MayServe is what beside Places may still serve any of it (cloud_cert_revoke.go).
	Revoked    bool                `json:"revoked,omitempty"`
	Revocation *certRevocationView `json:"revocation,omitempty"`
	MayServe   []lbCertPlace       `json:"mayServe,omitempty"`
	// UsedBy are the load balancers with a listener that names the certificate, and Places what was seen of it there.
	UsedBy   []string      `json:"usedBy"`
	Places   []lbCertPlace `json:"places"`
	Warnings []string      `json:"warnings,omitempty"`
}

// lbCertPlace is one place a certificate is used in: a load balancer, or a row of certificatePlace (certPlaceView).
type lbCertPlace struct {
	Kind   string `json:"kind"` // load-balancer, app
	Ref    string `json:"ref"`  // of a load balancer the id of its cloud resource
	Name   string `json:"name"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

func lbCertAAD(projectID, id string) []byte {
	return []byte("lb-certificate\x00" + projectID + "\x00" + id)
}

// lbCertOpen is the certificate's file for an appliance. It fails closed: without the key, or for a blob that is not
// this project's and this id's, there is no file.
func (h *Handler) lbCertOpen(c *lbCertificate) (pve.LBCertFile, error) {
	blob, err := base64.StdEncoding.DecodeString(c.Sealed)
	if err != nil {
		return pve.LBCertFile{}, textcrypt.ErrBlob
	}
	plain, err := h.lbCertKeys.Open(c.KeyID, blob, lbCertAAD(c.ProjectID, c.ID))
	if err != nil {
		return pve.LBCertFile{}, err
	}
	return pve.LBCertFile{Name: c.File, PEM: string(plain)}, nil
}

func lbClusterCertUser(clusterID string, names []string) string {
	return "cluster " + clusterID + ", Service " + strings.Join(names, ", Service ")
}

func lbAddCertUser(users map[string][]string, id, name string) bool {
	if slices.Contains(users[id], name) {
		return false
	}
	users[id] = append(users[id], name)
	return true
}

// Keep one place per cluster even when only one appliance has detached a Service.
func lbClusterCertUsers(lb *loadBalancer) map[string][]string {
	users := map[string][]string{}
	for id, names := range lb.Cluster.ProjectCerts {
		users[id] = slices.Clone(names)
	}
	for _, a := range lb.Appliances {
		if a.State == lbAppGone {
			continue
		}
		for _, listener := range a.TLSBindings {
			for _, id := range listener.IDs {
				lbAddCertUser(users, id, listener.Service)
			}
		}
		for id, names := range a.PendingProjectCerts {
			for _, name := range names {
				lbAddCertUser(users, id, name)
			}
		}
	}
	return users
}

// lbCertsUsed includes accepted Services, desired listeners and what each surviving appliance still serves.
func (h *Handler) lbCertsUsed(ctx context.Context, projectID string) (map[string][]string, error) {
	rows, err := h.cloud.FindByProjectAndType(ctx, projectID, cloud.TypeLoadBalancer)
	if err != nil {
		return nil, err
	}
	used := map[string][]string{}
	cluster := func(clusterID string, users map[string][]string) {
		for id, names := range users {
			lbAddCertUser(used, id, lbClusterCertUser(clusterID, names))
		}
	}
	for _, lb := range lbsOfRows(rows) {
		if lb.Cluster != nil {
			cluster(lb.Cluster.ID, lbClusterCertUsers(&lb))
			continue
		}
		for _, l := range lb.Listeners {
			for _, id := range l.Certificates {
				lbAddCertUser(used, id, lb.Name)
			}
		}
	}
	// Include the gap between the controller's PUT and the listener save,
	// and certificates still being issued, which have no listener yet.
	var states []lbgw.State
	if err := h.lbCerts.DB().C("lbGatewayState").Find(ctx, pgdoc.M{"certificateProject": projectID}, &states); err != nil {
		return nil, err
	}
	for _, st := range states {
		cluster(st.ID, st.CertificateUsers)
	}
	return used, nil
}

// lbCertPlaces is every place that uses a certificate, by certificate id, with what its row says of the certificate's
// content of now: first the load balancers of the project's own, then the others. A balancer's row holds what each
// appliance was seen to serve, by the hash of its config, and the config names a certificate by the digest of its whole chain. So the config is rendered with the files
// of now and compared, and the generations it was seen with as well: nothing is concluded from a push that was sent, nor
// from a read of before the content of now came.
func (h *Handler) lbCertPlaces(ctx context.Context, proj *Project, certs []lbCertificate) (map[string][]lbCertPlace, error) {
	rows, err := h.cloud.FindByProjectAndType(ctx, proj.ID, cloud.TypeLoadBalancer)
	if err != nil {
		return nil, err
	}
	byID := map[string]*lbCertificate{}
	for i := range certs {
		byID[certs[i].ID] = &certs[i]
	}
	watch, err := h.certMark(ctx, slices.Collect(maps.Values(byID))...)
	if err != nil {
		return nil, err
	}
	held := func(c *lbCertificate, p lbCertPlace) lbCertPlace {
		if p.State != lbPlaceWaiting && watch.holds(c) {
			p.State, p.Reason = lbPlaceWaiting, watch.heldMsg(c, time.Now())
		}
		return p
	}
	out := map[string][]lbCertPlace{}
	for i := range rows {
		lb, err := lbOfRow(&rows[i])
		if err != nil {
			continue
		}
		var users map[string][]string
		if lb.Cluster != nil {
			users = lbClusterCertUsers(lb)
			if len(users) == 0 {
				continue
			}
		}
		named := lbNowFiles(lb, byID)
		for id := range users {
			if !slices.Contains(named, id) {
				named = append(named, id)
			}
		}
		gens := lbCertGens(lb, byID)
		for _, id := range named {
			c := byID[id]
			if c == nil {
				continue
			}
			p := lbCertPlace{Kind: "load-balancer", Ref: rows[i].ID, Name: lb.Name}
			if lb.Cluster != nil {
				p.Name = lbClusterCertUser(lb.Cluster.ID, users[id])
				if len(users[id]) > len(lb.Cluster.ProjectCerts[id]) {
					p.State, p.Reason = lbPlaceBehind, "An appliance may still serve this certificate while the Service detaches"
					out[id] = append(out[id], p)
					continue
				}
			}
			if p.State, p.Reason = lbPlaceWaiting, ""; !c.waits() {
				since, gens := lbLatest(c.CreatedAt, c.UpdatedAt, rows[i].UpdatedAt), gens
				if c.since == 0 { // an upload beside one that the portal got: that the portal was away is no matter of it
					gens = maps.Clone(gens)
					delete(gens, certSinceKey)
				}
				tryNow := lbCertTryNow
				if c.ACME != nil {
					tryNow = lbCertTrySave
				}
				p.State, p.Reason = lbCertStateOn(lb, gens, proj.Status == StatusEnabled, time.Since(since) < lbPlaceUpdatingFor, tryNow)
			}
			out[id] = append(out[id], held(c, p))
		}
	}
	var places []CertificatePlace
	if err := h.certPlaces().Find(ctx, pgdoc.M{"projectId": proj.ID}, &places); err != nil {
		return nil, err
	}
	for i := range places {
		if c := byID[places[i].CertificateID]; c != nil {
			out[c.ID] = append(out[c.ID], held(c, h.certPlaceView(ctx, &places[i], c, proj.Status == StatusEnabled)))
		}
	}
	return out, nil
}

// lbNowFiles puts the files that the certificates of lb's listeners have now into it, and answers the ids they name.
func lbNowFiles(lb *loadBalancer, byID map[string]*lbCertificate) (named []string) {
	for j := range lb.Listeners {
		l := &lb.Listeners[j]
		// A Service names either project ids or Secrets. Secret files are
		// immutable by id and are not in the project's certificate list.
		if lb.Cluster != nil && len(l.Certificates) > 0 && len(lb.Cluster.ProjectCerts[l.Certificates[0]]) == 0 {
			continue
		}
		l.CertFiles = nil
		for _, id := range l.Certificates {
			if c := byID[id]; c.serves() {
				l.CertFiles = append(l.CertFiles, c.File)
			}
			if !slices.Contains(named, id) {
				named = append(named, id)
			}
		}
	}
	return named
}

func lbLatest(times ...*time.Time) (last time.Time) {
	for _, t := range times {
		if t != nil && t.After(last) {
			last = *t
		}
	}
	return last
}

// certSinceKey stands among the generations an appliance was seen with (CertGenerations) for certWatch.since: no id is like it.
// So what was seen before the portal was away counts as older content does: the appliance is read again, and one that serves the
// config of now gets no push.
const certSinceKey = "since"

// lbCertGens is the generation of each certificate lb serves, and certSinceKey when the portal got one of them (certMark). One
// from before generations is left out: its content is the only one it had, so the hash of the config says enough, and its
// balancer needs no push.
func lbCertGens(lb *loadBalancer, certs map[string]*lbCertificate) map[string]int {
	gens := map[string]int{}
	for _, l := range lb.Listeners {
		for _, id := range l.Certificates {
			if c := certs[id]; c.serves() && c.Generation > 0 {
				if gens[id] = c.Generation; c.since > 0 {
					gens[certSinceKey] = c.since
				}
			}
		}
	}
	return gens
}

// lbGensSeen says that seen, what an appliance was found to serve, is of the contents gens or later ones.
func lbGensSeen(seen, gens map[string]int) bool {
	for id, g := range gens {
		if seen[id] < g {
			return false
		}
	}
	return true
}

// lbCertsSeen counts the appliances of lb: all, the ones that are in order now (up, waiting for no change, and seen with
// the config lb renders to since its certificates have the generations gens, as this release or the one before writes that
// config), and the ones whose VM is gone. holderBehind:
// the one that holds the address is not in order. What the page says and when a delivery ends both go by it, so a
// delivery does not end while the page still asks for another try.
func lbCertsSeen(lb *loadBalancer, gens map[string]int) (total, current, gone int, holderBehind bool) {
	config := lbRender(lb)
	want := []string{lbHash(config)}
	for _, before := range pve.LBConfigsBefore(config) {
		want = append(want, lbHash(before))
	}
	if !lb.HA {
		if lb.Status == lbStatusActive && slices.Contains(want, lb.AppliedHash) && lbGensSeen(lb.CertGenerations, gens) {
			current = 1
		}
		return 1, current, 0, false
	}
	for _, a := range lb.Appliances {
		if a.State == lbAppUp && !lbAppWaits(a) && len(a.PendingProjectCerts) == 0 && slices.Contains(want, a.HAProxyHash) && lbGensSeen(a.CertGenerations, gens) {
			current++
			continue
		}
		if a.State == lbAppGone {
			gone++
		}
		holderBehind = holderBehind || a.HoldsVIP
	}
	return len(lb.Appliances), current, gone, holderBehind
}

// lbCertStateOn is whether the appliances of lb were seen with the config lb renders to, since its certificates have the
// generations gens. enabled: the project is; what was seen before a suspension says nothing of appliances that are paused
// since. fresh: a change of a moment ago may still be on its way. tryNow is what the customer can do about one that is behind.
func lbCertStateOn(lb *loadBalancer, gens map[string]int, enabled, fresh bool, tryNow string) (state, reason string) {
	if !enabled {
		return lbPlaceBehind, "The project is not active: its load balancers get no change until it is, and their VMs may be paused"
	}
	total, current, gone, holderBehind := lbCertsSeen(lb, gens)
	message := strings.TrimSuffix(lb.StatusMessage, ".")
	tryNow = ". " + tryNow
	if gone > 0 { // another push brings no VM back: the balancer's message says what does
		tryNow = ""
	}
	switch {
	case total > 0 && current == total:
		return lbPlaceCurrent, ""
	case current > 0:
		reason = fmt.Sprintf("Seen on %d of %d appliances", current, total)
		if holderBehind {
			reason += "; the one that holds the address does not serve the current configuration yet"
		}
		if message != "" {
			reason += ". " + message
		}
		return lbPlacePartial, reason + tryNow
	case message != "":
		return lbPlaceBehind, message + tryNow
	case fresh:
		return lbPlaceUpdating, ""
	}
	return lbPlaceBehind, "The load balancer was not seen with it yet" + tryNow
}

// lbCertsLocked runs fn in a transaction that holds the one lock over an owner's certificates and who names them: a save
// of a listener, a binding of another place and a delete of a certificate each read the other's side and commit under it.
// fn makes no call to the outside.
func (h *Handler) lbCertsLocked(ctx context.Context, owner string, fn func(ctx context.Context) error) error {
	db := h.lbCerts.DB()
	for _, s := range []*pgdoc.Store{h.lbCerts, h.certPlaces(), db.C("cloudResource"), db.C("lbGatewayState")} { // a read of a missing table would end the transaction
		if err := s.Ensure(ctx); err != nil {
			return err
		}
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.LockXact(ctx, "lb-certificates:"+owner); err != nil {
			return err
		}
		return fn(ctx)
	})
}

// Apply and its follow-up check both log resolution failures. Keep store diagnostics out of
// those logs, but preserve the cause for certNotNow and context checks.
type lbCertReadError struct {
	id    string
	cause error
}

func (e lbCertReadError) Unwrap() error { return e.cause }

func (e lbCertReadError) Error() string {
	if errors.Is(e.cause, textcrypt.ErrBlob) || errors.Is(e.cause, textcrypt.ErrBlobKey) {
		return "certificate-open: " + e.id
	}
	if e.id == "" { // the shared certificate watch
		return "certificate-store-read"
	}
	return "certificate-store-read: " + e.id
}

// lbResolveCerts writes each tls and https listener's certificate files into the spec, from the project's
// certificates or a cluster's Secrets, and answers them. open false leaves the files' content out (a check of a request needs the names
// alone). certs are the certificates by id. One that is still being issued has no file: it is left out, and a listener
// that names nothing else gets no frontend (pve.renderHAProxy) while the others are served. why is a text for the
// customer when a listener names a certificate the project does not hold.
func (h *Handler) lbResolveCerts(ctx context.Context, projectID string, cluster *lbCluster, spec *pve.LBSpec, open bool) (files []pve.LBCertFile, certs map[string]*lbCertificate, why string, err error) {
	if !spec.HasTLS() {
		return nil, nil, "", nil
	}
	if h.lbCerts == nil || h.lbCertKeys == nil {
		return nil, nil, lbCertNoKeyMsg, nil
	}
	// The spec changes only when every certificate was found: a pass that fails leaves the row as it was.
	seen := map[string]*lbCertificate{}
	names := make([][]string, len(spec.Listeners))
	for i, l := range spec.Listeners {
		for _, id := range l.Certificates {
			c := seen[id]
			if c == nil {
				c = &lbCertificate{}
				owner := projectID
				if cluster != nil && len(cluster.ProjectCerts[id]) == 0 {
					owner = lbClusterCertOwner(cluster.ID)
				}
				found, err := h.lbCerts.FindOne(ctx, pgdoc.M{"_id": id, "projectId": owner}, c)
				if err != nil {
					return nil, nil, "", lbCertReadError{id, err}
				}
				if !found || c.forFunctionDomain() {
					return nil, nil, fmt.Sprintf("Listener on port %d names a certificate that is not a certificate of this project", l.Port), nil
				}
				seen[id] = c
				if open && !c.waits() {
					f, err := h.certContent(ctx, c)
					switch {
					case err != nil && cluster != nil && owner == projectID && lbClusterCertUnavailable(err):
						// It may have expired since admission. Send no bytes. Each
						// appliance keeps its own last confirmed TLS files instead.
						if cluster.heldCerts == nil {
							cluster.heldCerts = map[string]bool{}
						}
						cluster.heldCerts[id] = true
					case err != nil:
						return nil, nil, "", lbCertReadError{id, err}
					case !slices.ContainsFunc(files, func(have pve.LBCertFile) bool { return have.Name == f.Name }):
						files = append(files, f)
					}
				}
			}
			if !c.waits() {
				names[i] = append(names[i], c.File)
			}
		}
	}
	if _, err := h.certMark(ctx, slices.Collect(maps.Values(seen))...); err != nil {
		return nil, nil, "", lbCertReadError{cause: err}
	}
	for i := range spec.Listeners {
		spec.Listeners[i].CertFiles = names[i]
	}
	return files, seen, "", nil
}

// lbWaitingRefusal protects what runs: why a save may not put a certificate that is still being issued where clients are
// served now, "" when it may. That is a listener that would lose a certificate with content for it, one whose default (the
// first certificate, for a client that names no other) it would become without another save, or one that is served plain
// and would end TLS. certs are the certificates next names.
func (h *Handler) lbWaitingRefusal(ctx context.Context, projectID string, old, next pve.LBSpec, certs map[string]*lbCertificate) (string, error) {
	waits := func(id string) bool { return certs[id] != nil && certs[id].waits() }
	for _, l := range next.Listeners {
		if !slices.ContainsFunc(l.Certificates, waits) {
			continue
		}
		i := slices.IndexFunc(old.Listeners, func(o pve.LBListener) bool { return o.Port == l.Port && o.Protocol != "udp" })
		if i < 0 {
			continue
		}
		was := old.Listeners[i].Certificates
		if len(was) == 0 {
			return fmt.Sprintf("The listener on port %d is served without TLS, and a certificate it would present is still being issued. Change its protocol when that certificate is active", l.Port), nil
		}
		first := -1 // the default the listener serves
		name := ""
		for j, id := range was {
			c := certs[id]
			if c == nil {
				c = &lbCertificate{}
				if found, err := h.lbCerts.FindOne(ctx, pgdoc.M{"_id": id, "projectId": projectID}, c); err != nil {
					return "", err
				} else if !found {
					continue
				}
			}
			if !c.serves() {
				continue
			}
			if !slices.Contains(l.Certificates, id) {
				return fmt.Sprintf("The listener on port %d is served with certificate %s, and a certificate that is still being issued cannot take its place. Add the new one after %s, and take %s off when the new one is active", l.Port, c.Name, c.Name, c.Name), nil
			}
			if first < 0 {
				first, name = j, c.Name
			}
		}
		if first < 0 {
			continue // nothing is served on it yet
		}
		for _, id := range l.Certificates {
			if !waits(id) {
				break
			}
			if !slices.Contains(was[:first], id) { // one that was before it already is no change
				return fmt.Sprintf("Certificate %s is still being issued and cannot come first on the listener on port %d: clients that name no other certificate would get it in place of %s as soon as it is active. Put it after %s, and move it when it is active",
					certs[id].Name, l.Port, name, name), nil
			}
		}
	}
	return "", nil
}

// lbSpecOnceIssued is spec as it will be when every certificate it waits for has content, for the size check: each
// gets a file name of full length.
func lbSpecOnceIssued(spec pve.LBSpec, certs map[string]*lbCertificate) pve.LBSpec {
	spec.Listeners = slices.Clone(spec.Listeners)
	for i := range spec.Listeners {
		l := &spec.Listeners[i]
		l.CertFiles = slices.Clone(l.CertFiles)
		for _, id := range l.Certificates {
			if c := certs[id]; c != nil && c.waits() {
				l.CertFiles = append(l.CertFiles, strings.Repeat("0", 64))
			}
		}
	}
	return spec
}

// lbKeepsConfig is in the message of every apply that had to do without the certificates (lbApplyCerts).
const lbKeepsConfig = ". The load balancer keeps the configuration it serves until "

// lbCertsOut says that the last apply did without the certificates, whatever was wrong with them: the row's message is
// about that until an apply has them all. CertsHeld is of those alone that the platform waits for.
func lbCertsOut(lb *loadBalancer) bool { return strings.Contains(lb.StatusMessage, lbKeepsConfig) }

// lbApplyCerts is lbResolveCerts for an apply. ok false: a certificate is missing or cannot be opened, the row says
// so, and the appliances keep the config they serve.
func (h *Handler) lbApplyCerts(ctx context.Context, proj *Project, lb *loadBalancer) (files []pve.LBCertFile, ok bool) {
	if lb.Cluster != nil {
		lb.Cluster.heldCerts, lb.Cluster.heldApplied = nil, false
	}
	files, certs, why, err := h.lbResolveCerts(ctx, proj.ID, lb.Cluster, &lb.LBSpec, true)
	var later certNotNow
	lb.CertsHeld = errors.As(err, &later)
	switch {
	case lb.CertsHeld:
		lb.StatusMessage = string(later) + lbKeepsConfig + "then"
		return nil, false
	case err != nil:
		slog.Warn("load balancer: certificates", "project", proj.ID, "lb", lb.ID, "err", err)
		why = "A certificate of this load balancer cannot be read"
	case why == "":
		lb.certGens = lbCertGens(lb, certs)
		lb.CertsHeld = lb.Cluster != nil && len(lb.Cluster.heldCerts) != 0
		return files, true
	}
	lb.StatusMessage = why + lbKeepsConfig + "its listeners name certificates of the project"
	if lb.AppliedHash == "" {
		lb.Status = lbStatusError
	}
	return nil, false
}

func (h *Handler) lbCertProject(w http.ResponseWriter, r *http.Request, perm string) (*Project, *user.User, bool) {
	u, ok := h.principal(w, r)
	if !ok {
		return nil, nil, false
	}
	p, ok := h.project(w, r, u, perm)
	if !ok {
		return nil, nil, false
	}
	if h.lbCerts == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, lbCertNoKeyMsg)
		return nil, nil, false
	}
	return p, u, true
}

// lbCertAudit records a certificate's upload, new content or removal by name and fingerprint, which are public.
func (h *Handler) lbCertAudit(u *user.User, p *Project, action string, c *lbCertificate) {
	ev := projectEvent(u)
	ev.EventContext = audit.ContextProject
	ev.Action = action
	ev.ResourceType = audit.ResourceProject
	ev.ResourceID = p.ID
	ev.ResourceDisplayName = p.Name
	ev.OrganizationID = p.OrganizationID
	ev.ProjectID = p.ID
	ev.ResourceMetadata = map[string]any{"field": "lbCertificate", "certificateId": c.ID, "name": c.Name, "fingerprint": c.Fingerprint}
	if c.ACME != nil {
		ev.ResourceMetadata["names"], ev.ResourceMetadata["authority"] = c.ACME.Names, c.ACME.Authority
	}
	ev.Outcome = audit.OutcomeSuccess
	h.audit.LogAsync(ev)
}

func (h *Handler) lbCertList(w http.ResponseWriter, r *http.Request) {
	p, _, ok := h.lbCertProject(w, r, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	var certs []lbCertificate
	if err := h.lbCerts.Find(r.Context(), pgdoc.M{"projectId": p.ID}, &certs, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime))); err != nil {
		h.fail(w, err)
		return
	}
	certs = slices.DeleteFunc(certs, lbCertificate.forFunctionDomain)
	places, err := h.lbCertPlaces(r.Context(), p, certs)
	if err != nil {
		h.fail(w, err)
		return
	}
	out := make([]lbCertView, len(certs))
	for i, c := range certs {
		out[i] = lbCertViewOf(&c, places[c.ID])
	}
	if err := h.certFill(r.Context(), p, certs, out); err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, out)
}

func lbCertViewOf(c *lbCertificate, places []lbCertPlace) lbCertView {
	v := lbCertView{ID: c.ID, Name: c.Name, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, Generation: c.generation(),
		Status: cmp.Or(c.Status, lbCertActive), LBCertificate: c.LBCertificate, UsedBy: []string{}, Places: []lbCertPlace{}}
	if v.DNSNames == nil { // no content yet
		v.DNSNames = []string{}
	}
	for _, p := range places {
		v.UsedBy, v.Places = append(v.UsedBy, p.Name), append(v.Places, p)
	}
	return v
}

// lbCertAnswer is one certificate with its places. They are read from its project's certificates: a balancer that
// names it may name others too.
func (h *Handler) lbCertAnswer(ctx context.Context, p *Project, id string) (*lbCertView, error) {
	var certs []lbCertificate
	if err := h.lbCerts.Find(ctx, pgdoc.M{"projectId": p.ID}, &certs); err != nil {
		return nil, err
	}
	certs = slices.DeleteFunc(certs, lbCertificate.forFunctionDomain)
	i := slices.IndexFunc(certs, func(c lbCertificate) bool { return c.ID == id })
	if i < 0 {
		return nil, httpx.NotFound("Certificate not found")
	}
	places, err := h.lbCertPlaces(ctx, p, certs)
	if err != nil {
		return nil, err
	}
	v := []lbCertView{lbCertViewOf(&certs[i], places[id])}
	return &v[0], h.certFill(ctx, p, certs[i:i+1], v)
}

func (h *Handler) lbCertGet(w http.ResponseWriter, r *http.Request) {
	p, _, ok := h.lbCertProject(w, r, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	view, err := h.lbCertAnswer(r.Context(), p, chi.URLParam(r, "certId"))
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, view)
}

// lbCertRequest is the body of an upload (Name) and of new content (AcceptLostNames, for the certificate as it was at
// Generation).
type lbCertRequest struct {
	Name            string `json:"name"`
	Certificate     string `json:"certificate"`
	PrivateKey      string `json:"privateKey"`
	AcceptLostNames bool   `json:"acceptLostNames"`
	Generation      int    `json:"generation"`
	// ACME asks the portal to get the certificate, in place of a chain and a key.
	ACME *lbCertACME `json:"acme"`
}

func (r *lbCertRequest) check() error {
	if r.ACME != nil && (r.Certificate != "" || r.PrivateKey != "") {
		return httpx.BadRequest("Send either acme, for a certificate the portal gets, or a certificate with its private key")
	}
	return nil
}

func (h *Handler) lbCertCreate(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.lbCertProject(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	if err := refuseNewUsage(p); err != nil {
		h.fail(w, err)
		return
	}
	var req lbCertRequest
	// A body that is not JSON may hold a key: its decode error is not passed on.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*pve.LBMaxCertBundle)).Decode(&req); err != nil {
		h.fail(w, httpx.BadRequest("Send a name, the certificate chain and the private key as JSON text fields"))
		return
	}
	if err := req.check(); err != nil {
		h.fail(w, err)
		return
	}
	if req.ACME != nil {
		c, err := h.certCreate(r.Context(), p.ID, u.Sub, req.Name, req.ACME)
		if err != nil {
			h.fail(w, err)
			return
		}
		h.lbCertAudit(u, p, audit.ActionCreate, c)
		h.certOrderSoon(r.Context(), c.ID)
		h.certAnswer(w, r, p, c.ID)
		return
	}
	c, warnings, err := h.lbCertStore(r.Context(), p.ID, u.Sub, req.Name, req.Certificate, req.PrivateKey)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.lbCertAudit(u, p, audit.ActionCreate, c)
	view := []lbCertView{lbCertViewOf(c, nil)}
	view[0].Warnings = warnings
	if err := h.certFill(r.Context(), p, []lbCertificate{*c}, view); err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, view[0])
}

var errLBCertNoKey = httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, lbCertNoKeyMsg)

// lbCertSeal puts bundle, the chain and the key, into the row, sealed to its project and id.
func (h *Handler) lbCertSeal(c *lbCertificate, bundle string) error {
	keyID, blob, err := h.lbCertKeys.Seal([]byte(bundle), lbCertAAD(c.ProjectID, c.ID))
	if errors.Is(err, textcrypt.ErrBlobKey) {
		return errLBCertNoKey
	} else if err != nil {
		return errors.New("the certificate could not be sealed")
	}
	c.KeyID, c.Sealed = keyID, base64.StdEncoding.EncodeToString(blob)
	return nil
}

func (h *Handler) lbCertReplace(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.lbCertProject(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	// The balancers of a suspended project take nothing: new content is refused, as a change of a listener is.
	if err := refuseNewUsage(p); err != nil {
		h.fail(w, err)
		return
	}
	var req lbCertRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*pve.LBMaxCertBundle)).Decode(&req); err != nil {
		h.fail(w, httpx.BadRequest("Send the certificate chain and the private key as JSON text fields"))
		return
	}
	accepted := 0
	if req.AcceptLostNames {
		accepted = req.Generation
	}
	id := chi.URLParam(r, "certId")
	if err := req.check(); err != nil {
		h.fail(w, err)
		return
	}
	if req.ACME != nil {
		c, err := h.certManage(r.Context(), p.ID, id, req.ACME, accepted)
		if err != nil {
			h.fail(w, err)
			return
		}
		h.lbCertAudit(u, p, audit.ActionUpdate, c)
		h.certOrderSoon(r.Context(), id)
		h.certAnswer(w, r, p, id)
		return
	}
	c, changed, warnings, err := h.lbCertNewContent(r.Context(), p.ID, id, req.Certificate, req.PrivateKey, accepted)
	if err != nil {
		h.fail(w, err)
		return
	}
	if changed {
		h.lbCertAudit(u, p, audit.ActionUpdate, c)
	}
	// Also for the same content again: a balancer that did not take it in time is asked once more. One that serves it is
	// read and gets no push.
	h.lbCertDeliver(context.WithoutCancel(r.Context()), p, id)
	view, err := h.lbCertAnswer(r.Context(), p, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	view.Warnings = warnings
	httpx.OK(w, view)
}

// lbCertNewContent puts new content under an existing id. It is checked more strictly than an upload, since clients are
// served with it a moment later: it must be valid now and be a server's certificate, and a name the content of before had
// is lost only when the caller says so. lossAcceptedOf is the generation whose names the caller was shown, 0 for none: content
// that came since may have names nobody was asked about. The same content again changes nothing, unless the portal gets the
// certificate: files of a customer's make it an upload again.
func (h *Handler) lbCertNewContent(ctx context.Context, projectID, id, chainPEM, keyPEM string, lossAcceptedOf int) (c *lbCertificate, changed bool, warnings []string, err error) {
	if h.lbCertKeys == nil {
		return nil, false, nil, errLBCertNoKey
	}
	now := time.Now().UTC()
	info, bundle, warnings, refused := pve.CheckLBCertificate(chainPEM, keyPEM, now)
	if refused == "" {
		refused = info.Unfit(now)
	}
	if refused != "" {
		return nil, false, nil, httpx.BadRequest(refused)
	}
	c = &lbCertificate{}
	err = h.certLocked(ctx, projectID, id, func(ctx context.Context) error {
		found, err := h.lbCerts.FindOne(ctx, pgdoc.M{"_id": id, "projectId": projectID}, c)
		switch {
		case err != nil:
			return err
		case !found:
			return httpx.NotFound("Certificate not found")
		case c.File == info.File && c.ACME == nil: // the digest of the whole chain, whose first certificate holds the key's public half
			return nil
		}
		if err := h.certNotOwned(ctx, c); err != nil {
			return err
		}
		if err := h.certLoses(ctx, c, info, lossAcceptedOf); err != nil {
			return err
		}
		// Files of the customer's end what the portal does with it: the way back, for a domain it can prove no more.
		if c.ACME != nil {
			if err := h.certEnd(ctx, id); err != nil {
				return err
			}
		}
		c.Source, c.ACME, c.Issued, c.Window, c.CheckedAt = "", nil, nil, nil, nil
		c.LBCertificate, c.Generation, c.UpdatedAt, c.Status = info, c.generation()+1, &now, ""
		if err := h.lbCertSeal(c, bundle); err != nil {
			return err
		}
		changed, err = h.lbCerts.Replace(ctx, id, c)
		return err
	})
	if err != nil {
		return nil, false, nil, err
	}
	return c, changed, warnings, nil
}

// certLoses refuses new content that is not valid for a name c is used under, before it takes the place of c's.
func (h *Handler) certLoses(ctx context.Context, c *lbCertificate, next pve.LBCertificate, lossAcceptedOf int) error {
	// A listener does not know the names its clients ask for, so the certificate is where a lost one can be seen.
	if lost := next.Lacks(c.DNSNames); len(lost) > 0 && lossAcceptedOf != c.generation() {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("The new certificate is not valid for %s, which the one in use is. "+
			"Clients that ask for a name it does not have refuse the connection. Send acceptLostNames: true and generation: %d to replace it all the same", strings.Join(lost, ", "), c.generation())).
			WithDetails(map[string]any{"lostNames": lost, "generation": c.generation()})
	}
	// A place that is not a load balancer knows the names it serves: there is no way around those.
	places, err := h.certPlacesOf(ctx, c.ProjectID, c.ID)
	if err != nil {
		return err
	}
	for _, p := range places {
		if lost := next.Lacks(p.Hosts); p.DeletingAt == nil && len(lost) > 0 {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("The new certificate is not valid for %s, which %s is served under", strings.Join(lost, ", "), h.certPlaceName(ctx, c.ProjectID, p.Owner)))
		}
	}
	return nil
}

// lbCertDeliver brings every load balancer that names certificate id to its content of now, in the background: the
// caller is answered at once, and the certificate's places say how far it is.
func (h *Handler) lbCertDeliver(ctx context.Context, proj *Project, id string) {
	rows, err := h.cloud.FindByProjectAndType(ctx, proj.ID, cloud.TypeLoadBalancer)
	if err != nil {
		slog.Warn("load balancer: balancers of a changed certificate; the next pass over the certificates brings it", "project", proj.ID, "certificate", id, "err", err)
		return
	}
	for _, row := range rows {
		lb, err := lbOfRow(&row)
		if err != nil || (lb.Cluster != nil && len(lb.Cluster.ProjectCerts[id]) == 0) || !slices.ContainsFunc(lb.Listeners, func(l pve.LBListener) bool { return slices.Contains(l.Certificates, id) }) {
			continue
		}
		h.lbCertDeliverSoon(ctx, proj, row.ServiceID, row.ExternalID)
	}
}

// lbCertDeliverSoon starts the delivery to one balancer in the background.
func (h *Handler) lbCertDeliverSoon(ctx context.Context, proj *Project, serviceID, externalID string) {
	turn := new(int)
	h.lbRetries.Store("certs-"+externalID, turn) // here, not in the goroutine: the last one asked for takes over
	go h.lbCertDeliverTo(ctx, proj, serviceID, externalID, turn)
}

// lbCertDeliverTo applies one balancer until every appliance is in order with its certificates of now, at the pace and for as
// long as a change that waits is tried (lbRetryEvery, lbRetryTries). An apply can end well and leave an appliance without
// them: it started a stopped one, or the appliance refused the push. After the last try DeliverCertificates goes on, every
// five minutes; the same content sent again or a saved change does not wait for it. A later delivery to the same
// balancer takes over, with all its tries: it looks at every certificate of the balancer. A project that is suspended, a balancer that is gone and one that serves no
// certificate any more end it.
func (h *Handler) lbCertDeliverTo(ctx context.Context, proj *Project, serviceID, externalID string, turn *int) {
	defer lbRecover("certificate", externalID, nil)
	key := "certs-" + externalID
	defer h.lbRetries.CompareAndDelete(key, turn)
	for try := 0; ; try++ {
		if !h.lbCertPass(ctx, proj, serviceID, externalID) {
			return
		}
		if try == lbRetryTries {
			slog.Warn("load balancer: a replaced certificate is not on every appliance after the platform's own retries", "project", proj.ID, "lb", externalID, "tries", lbRetryTries)
			return
		}
		time.Sleep(lbRetryEvery)
		if last, _ := h.lbRetries.Load(key); last != any(turn) {
			return
		}
	}
}

// lbCertPass is one apply of a delivery. again: an appliance that may still take the certificates is not in order.
func (h *Handler) lbCertPass(ctx context.Context, proj *Project, serviceID, externalID string) (again bool) {
	ctx, cancel := context.WithTimeout(ctx, lbLockMaxFor)
	defer cancel()
	es, err := h.esSvc.Get(ctx, serviceID)
	status, waiting := "", false
	if err == nil {
		status, waiting, err = h.lbApplyOnce(ctx, es, proj, externalID)
	}
	if err == nil && (waiting || status == "") {
		return waiting
	}
	if err == nil {
		again, err = h.lbCertsDue(ctx, proj.ID, serviceID, externalID)
	}
	if err != nil {
		slog.Warn("load balancer: apply of a changed certificate", "project", proj.ID, "lb", externalID, "err", err)
		return true
	}
	return again
}

// lbCertsDue: the balancer serves a certificate, and an appliance that is not gone is not in order with those of now. One
// that was seen with them and is down since is due as well: it may have been started a moment ago, and nobody has looked
// whether HAProxy came up on it.
func (h *Handler) lbCertsDue(ctx context.Context, projectID, serviceID, externalID string) (bool, error) {
	row, err := h.cloud.FindByServiceIDAndExternalID(ctx, serviceID, externalID)
	if err != nil || row == nil {
		return false, err
	}
	lb, err := lbOfRow(row)
	if err != nil {
		return false, err
	}
	_, certs, _, err := h.lbResolveCerts(ctx, projectID, lb.Cluster, &lb.LBSpec, false)
	if err != nil {
		return false, err
	}
	total, current, gone, _ := lbCertsSeen(lb, lbCertGens(lb, certs))
	for _, c := range certs {
		if c.serves() {
			return current+gone < total, nil
		}
	}
	return false, nil
}

var errLBCertQuota = httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("A project holds at most %d certificates, and the one of each custom domain of a function counts too. Delete one that nothing uses", lbMaxProjectCerts))

// lbCertRoom refuses one more certificate in a project that holds all it may.
func (h *Handler) lbCertRoom(ctx context.Context, projectID string) error {
	n, err := h.lbCerts.Count(ctx, pgdoc.M{"projectId": projectID})
	if err == nil && n >= lbMaxProjectCerts {
		err = errLBCertQuota
	}
	return err
}

// lbCertStore checks an upload and stores it sealed. Its errors are for the customer and hold nothing of the key.
func (h *Handler) lbCertStore(ctx context.Context, projectID, sub, name, chainPEM, keyPEM string) (*lbCertificate, []string, error) {
	if h.lbCerts == nil || h.lbCertKeys == nil {
		return nil, nil, errLBCertNoKey
	}
	if name = strings.TrimSpace(name); !pve.LBNameOK(name) {
		return nil, nil, httpx.BadRequest("Certificate names " + pve.LBNameRule)
	}
	info, bundle, warnings, refused := pve.CheckLBCertificate(chainPEM, keyPEM, time.Now())
	if refused != "" {
		return nil, nil, httpx.BadRequest(refused)
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, nil, err
	}
	now := time.Now().UTC()
	c := &lbCertificate{ID: hex.EncodeToString(raw), ProjectID: projectID, Name: name, CreatedAt: &now, CreatedBy: sub, Generation: 1, LBCertificate: info}
	if err := h.lbCertSeal(c, bundle); err != nil {
		return nil, nil, err
	}
	// Under the lock CertificateEnsure makes one with: two at once do not get past the limit, nor to one name.
	if err := h.lbCertsLocked(ctx, projectID, func(ctx context.Context) error {
		if err := h.lbCertRoom(ctx, projectID); err != nil {
			return err
		}
		if taken, err := h.lbCerts.Exists(ctx, pgdoc.M{"projectId": projectID, "name": name}); err != nil {
			return err
		} else if taken {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "This project already has a certificate named "+name)
		}
		_, err := h.lbCerts.InsertOne(ctx, c)
		return err
	}); err != nil {
		return nil, nil, err
	}
	return c, warnings, nil
}

func (h *Handler) lbCertDelete(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.lbCertProject(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	c, err := h.lbCertRemove(r.Context(), p.ID, chi.URLParam(r, "certId"))
	if err != nil {
		h.fail(w, err)
		return
	}
	h.lbCertAudit(u, p, audit.ActionDelete, c)
	httpx.OK(w, map[string]any{})
}

// lbCertRemove deletes a certificate no listener names and no other place uses, under the lock that beginning to use one takes,
// and ends its open order with it.
func (h *Handler) lbCertRemove(ctx context.Context, projectID, id string) (*lbCertificate, error) {
	c := &lbCertificate{}
	return c, h.certLocked(ctx, projectID, id, func(ctx context.Context) error {
		found, err := h.lbCerts.FindOne(ctx, pgdoc.M{"_id": id, "projectId": projectID}, c)
		if err != nil {
			return err
		}
		if !found || c.forFunctionDomain() {
			return httpx.NotFound("Certificate not found")
		}
		used, err := h.lbCertsUsed(ctx, projectID)
		if err != nil {
			return err
		}
		if lbs := used[id]; len(lbs) > 0 {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "This certificate is used by a listener of load balancer "+strings.Join(lbs, ", ")+". Take it off the listener first")
		}
		if places, err := h.certPlacesOf(ctx, projectID, id); err != nil {
			return err
		} else if len(places) > 0 {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "This certificate is used by "+h.certPlaceName(ctx, projectID, places[0].Owner)+". Take it off there first")
		}
		if _, err = h.lbCerts.DeleteOne(ctx, pgdoc.M{"_id": id, "projectId": projectID}); err != nil {
			return err
		}
		return h.certEnd(ctx, id)
	})
}
