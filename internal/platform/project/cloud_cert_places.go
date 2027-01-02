package project

// cloud_cert_places.go: where a certificate is used, and how each place gets its content of now.
//
// A load balancer needs no record: its listeners name their certificates (cloud_lb_certs.go), and its row says which
// generation each appliance was seen with. Every other place is a row of certificatePlace, bound to an owner such as
// app/<instance>/<role>, with the version it was last seen to run.
//
// One loop delivers, DeliverCertificates: about once a minute it compares, for every place, the version the certificate
// has with the one the place was seen with, and asks the place again until the two are the same. A call that was lost, an
// app that was busy and a server that was off are all just that. No other code compares certificates.
//
// Whoever writes to a place holds its lock and reads the certificate after it has it: the balancer's own lock (lbLock), or
// the one of the row (certPlacePass). A place that is taken away is marked first (deletingAt) and written to by nobody
// from then on; what was put outside the portal goes before the row does. A place that gets another certificate starts
// anew: what was seen there is forgotten, and a writer that began before it does not record what it saw (revision).
//
// The Certificate… methods are for the portal's other parts, in this process. They do not know the user: who calls them
// has checked his rights, and that is project:cloud_resource:api_access, since a key leaves the platform.
// What orders them is cloud_cert_issue.go.

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	// certBalancerEvery is how often the loop tries a balancer that is behind: every fifth pass, whose start may jitter.
	certBalancerEvery = 5*time.Minute - 10*time.Second
	// certPlaceFor bounds one try of a place, and certPlacesAtOnce how many are tried side by side, of load balancers and of
	// other places each: one that hangs does not hold up the others.
	certPlaceFor     = time.Minute
	certPlacesAtOnce = 8
	// certPlaceGiveUp is how long a place that cannot be taken away holds up the deletion of its project.
	certPlaceGiveUp = 24 * time.Hour

	certSourceACME = "acme"
)

// ErrCertificateWaits says that the certificate has no content yet: it is still being issued.
var ErrCertificateWaits = httpx.NewError(http.StatusConflict, http.StatusConflict, "The certificate is still being issued")

// CertificateVersion is one content of one certificate. File is the digest of the whole chain: a new intermediate alone is
// another version.
type CertificateVersion struct {
	CertificateID string `json:"certificateId"`
	Generation    int    `json:"generation"`
	File          string `json:"file"`
}

func (c *lbCertificate) version() CertificateVersion {
	return CertificateVersion{CertificateID: c.ID, Generation: c.generation(), File: c.File}
}

// CertificatePlace is a row of certificatePlace: one owner's use of a certificate.
type CertificatePlace struct {
	ID            string     `json:"id"`
	CertificateID string     `json:"certificateId"`
	ProjectID     string     `json:"projectId"`
	Owner         string     `json:"owner"`     // <kind>/<what the kind names it by>; one certificate per owner
	Kind          string     `json:"kind"`      // whose writer brings it
	Hosts         []string   `json:"hosts"`     // the names it has to be valid for
	CreatedAt     *time.Time `json:"createdAt"` // when it was bound to this certificate
	// Revision counts the certificates the owner was bound to. What a writer saw is recorded only at the one it began with.
	Revision int `json:"revision"`
	// Applied is the version the place was last seen to run, at LastSeenAt.
	Applied    CertificateVersion `json:"applied,omitzero"`
	Since      int                `json:"since,omitempty"` // certWatch.since of then
	LastSeenAt *time.Time         `json:"lastSeenAt,omitempty"`
	TriedAt    *time.Time         `json:"triedAt,omitempty"`
	Error      string             `json:"error,omitempty"` // for the customer: why it does not run the version of now
	DeletingAt *time.Time         `json:"deletingAt,omitempty"`
}

// runs says that the place was seen to run want, and not only before the portal was away (certWatch.since).
func (p *CertificatePlace) runs(want CertificateVersion, since int) bool {
	return p.Applied == want && p.Since >= since
}

// CertificateWriter brings certificates to the places of one kind.
type CertificateWriter struct {
	// Deliver asks the place to take the version want and answers the one it is known to run now, the zero value when that
	// is not known. It is called again about once a minute until the two are the same, so it changes nothing when the place
	// is at it already. After a restore of the portal's database the place may have a higher generation than want: that says
	// nothing of which content is newer, and the portal's is the one to bring. why is for the customer, when the place cannot take it now. It gets the content from
	// CertificateMaterial. ctx ends when the place is no longer the caller's to write. The portal logs of err only what kind
	// it is, since it may quote what the place was given: a writer logs itself what an operator has to know.
	Deliver func(ctx context.Context, p CertificatePlace, want CertificateVersion) (has CertificateVersion, why string, err error)
	// Remove takes away what Deliver put outside the portal, and is called again until it succeeds. nil: it puts nothing there.
	Remove func(ctx context.Context, p CertificatePlace) error
}

// SetCertificateWriter registers the writer of a kind of place, before the first request and the first pass.
func (h *Handler) SetCertificateWriter(kind string, w CertificateWriter) {
	if h.certWriters == nil {
		h.certWriters = map[string]CertificateWriter{}
	}
	h.certWriters[kind] = w
}

// SetCertificateOrders wires the engine that orders certificates (nil: no order is known, and nothing is said of one).
func (h *Handler) SetCertificateOrders(e *acme.Engine) { h.certOrders = e }

func (h *Handler) certPlaces() *pgdoc.Store { return h.lbCerts.DB().C("certificatePlace") }

func (h *Handler) certPlacesOf(ctx context.Context, projectID, certID string) ([]CertificatePlace, error) {
	var rows []CertificatePlace
	return rows, h.certPlaces().Find(ctx, pgdoc.M{"projectId": projectID, "certificateId": certID}, &rows)
}

// CertificateAsk is the certificate an owner wants.
type CertificateAsk struct {
	Names []string // what it has to be valid for, always given
	// CertificateID is one of the project to use. "": the portal gets one of the owner's own.
	CertificateID string
	KeyType       string // of one the portal gets: acme.KeyECDSA, the default, or acme.KeyRSA
}

// certAsk checks an ask and puts it into the form of the rows.
func (h *Handler) certAsk(owner string, ask *CertificateAsk) error {
	if h.lbCerts == nil || h.lbCertKeys == nil {
		return errLBCertNoKey
	}
	kind, ref, _ := strings.Cut(owner, "/")
	if h.certWriters[kind].Deliver == nil || ref == "" {
		return fmt.Errorf("certificates: nothing brings one to %q", owner)
	}
	var err error
	if ask.Names, _, err = acme.CleanNames(ask.Names); err != nil {
		return err
	}
	if ask.KeyType == "" {
		ask.KeyType = acme.KeyECDSA
	}
	if ask.KeyType != acme.KeyECDSA && ask.KeyType != acme.KeyRSA {
		return httpx.BadRequest("Keys are " + acme.KeyECDSA + " or " + acme.KeyRSA)
	}
	return nil
}

// projectTakesUsage reads the project now and refuses one that is suspended or on its way out.
func (h *Handler) projectTakesUsage(ctx context.Context, projectID string) error {
	p, err := h.svc.GetProjectByID(ctx, projectID)
	if err != nil {
		return err
	}
	return refuseNewUsage(p)
}

// certFor is what an ask comes to, and all that refuses it, for CertificateCheck and CertificateEnsure alike: the place owner
// has (no ID: none yet) and its certificate (no ID: one is to be made). It writes nothing.
func (h *Handler) certFor(ctx context.Context, projectID, owner string, ask CertificateAsk) (p CertificatePlace, c *lbCertificate, err error) {
	c = &lbCertificate{}
	if err = h.projectTakesUsage(ctx, projectID); err != nil {
		return p, c, err
	}
	if _, err = h.certPlaces().FindOne(ctx, pgdoc.M{"projectId": projectID, "owner": owner}, &p); err != nil {
		return p, c, err
	}
	if p.DeletingAt != nil {
		return p, c, httpx.NewError(http.StatusConflict, http.StatusConflict, "The certificate used here before is still being taken away. Try again in a moment")
	}
	if ask.CertificateID != "" {
		c, err = h.certChosen(ctx, projectID, ask)
		return p, c, err
	}
	own, err := h.lbCerts.FindOne(ctx, pgdoc.M{"_id": p.CertificateID, "projectId": projectID, "madeFor": owner}, c)
	if err != nil {
		return p, c, err
	}
	if !own {
		if h.certOrders != nil && len(h.certAuthorities()) == 0 {
			return p, c, certConflict(certNoAuthority)
		}
		return p, c, h.lbCertRoom(ctx, projectID)
	}
	// Others may use what was made for this owner: it asks for no fewer names than they need.
	places, err := h.certPlacesOf(ctx, projectID, c.ID)
	if err != nil {
		return p, c, err
	}
	for _, o := range places {
		if lost := (pve.LBCertificate{DNSNames: ask.Names}).Lacks(o.Hosts); o.ID != p.ID && o.DeletingAt == nil && len(lost) > 0 {
			name := h.certPlaceName(ctx, projectID, o.Owner)
			return p, c, httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("The certificate is also used by %s, which is served under %s. Keep that name, or give %s another certificate first", name, strings.Join(lost, ", "), name))
		}
	}
	return p, c, nil
}

// certChosen is the certificate of the project an ask names. One that is not valid for every name is refused; one the
// portal gets counts by the names it asks for, since those are what its next content has.
func (h *Handler) certChosen(ctx context.Context, projectID string, ask CertificateAsk) (*lbCertificate, error) {
	c := &lbCertificate{}
	found, err := h.lbCerts.FindOne(ctx, pgdoc.M{"_id": ask.CertificateID, "projectId": projectID}, c)
	if err != nil {
		return c, err
	}
	if !found || c.forFunctionDomain() {
		return c, httpx.BadRequest("The certificate is not a certificate of this project")
	}
	valid := c.LBCertificate
	if c.ACME != nil {
		valid.DNSNames = c.ACME.Names
	}
	if lacks := valid.Lacks(ask.Names); len(lacks) > 0 {
		return c, httpx.BadRequest("Certificate " + c.Name + " is not valid for " + strings.Join(lacks, ", "))
	}
	return c, nil
}

// CertificateCheck says what CertificateEnsure would refuse, and as items what the user would have to do or wait for. It
// writes nothing.
func (h *Handler) CertificateCheck(ctx context.Context, projectID, owner string, ask CertificateAsk) ([]dnsnames.Item, error) {
	if err := h.certAsk(owner, &ask); err != nil {
		return nil, err
	}
	_, c, err := h.certFor(ctx, projectID, owner, ask)
	if err != nil {
		return nil, err
	}
	return h.certItems(ctx, projectID, c, ask)
}

// CertificateEnsure binds owner to a certificate and answers its id: the one the ask names, or one of the owner's own. The
// same owner and ask give the same certificate, and other names of an owner's own one are asked for under its id: the
// content of before serves until the new one is there. What the user has to do comes back as items and is no error.
func (h *Handler) CertificateEnsure(ctx context.Context, projectID, owner string, ask CertificateAsk) (certID string, items []dnsnames.Item, err error) {
	if err := h.certAsk(owner, &ask); err != nil {
		return "", nil, err
	}
	var c *lbCertificate
	before := "" // the certificate the owner had, when this is another
	err = h.lbCertsLocked(ctx, projectID, func(ctx context.Context) error {
		// Under the lock: a teardown takes it after the project's state is stored, and finds what was bound before.
		p, has, err := h.certFor(ctx, projectID, owner, ask)
		if err != nil {
			return err
		}
		if c = has; ask.CertificateID == "" {
			if err := h.certOwn(ctx, projectID, owner, c, ask); err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		switch p.CertificateID {
		case c.ID:
			_, err = h.certPlaces().SetByID(ctx, p.ID, pgdoc.M{"hosts": ask.Names}, nil)
			return err
		case "":
			kind, _, _ := strings.Cut(owner, "/")
			_, err = h.certPlaces().InsertOne(ctx, &CertificatePlace{ID: pgdoc.NewID(), CertificateID: c.ID, ProjectID: projectID, Owner: owner, Kind: kind, Hosts: ask.Names, CreatedAt: &now})
			return err
		}
		// What was seen there was of the other certificate, and nobody knows what comes of a call that is at work.
		before = p.CertificateID
		_, err = h.certPlaces().SetByID(ctx, p.ID, pgdoc.M{"certificateId": c.ID, "hosts": ask.Names, "createdAt": now, "revision": p.Revision + 1},
			[]string{"applied", "since", "lastSeenAt", "triedAt", "error"})
		return err
	})
	if err != nil {
		return "", nil, err
	}
	if before != "" {
		if err := h.certDrop(ctx, projectID, before); err != nil {
			slog.Warn("certificates: one that its owner needs no more is deleted by the next pass", "project", projectID, "certificate", before, "err", err)
		}
	}
	h.certOrderSoon(ctx, c.ID)
	items, err = h.certItems(ctx, projectID, c, ask)
	return c.ID, items, err
}

// certOwn makes c the certificate the portal gets for owner alone, as ask wants it: the one there is, or, when c has no ID, a
// new one without content.
func (h *Handler) certOwn(ctx context.Context, projectID, owner string, c *lbCertificate, ask CertificateAsk) error {
	want := &lbCertACME{Names: ask.Names, Authority: h.certDefaultAuthority(), KeyType: ask.KeyType}
	if c.ID != "" {
		if c.ACME != nil {
			want.Authority = c.ACME.Authority
		}
		if c.ACME.same(want) {
			return nil
		}
		c.ACME = want
		_, err := h.lbCerts.SetByID(ctx, c.ID, pgdoc.M{"acme": want}, nil)
		return err
	}
	made, err := newACMECertificate(projectID, "", want)
	if err != nil {
		return err
	}
	*c, c.MadeFor = *made, owner
	_, err = h.lbCerts.InsertOne(ctx, c)
	return err
}

// newACMECertificate is a certificate without content that the portal is to get. Without a name it gets one from its names.
func newACMECertificate(projectID, name string, ask *lbCertACME) (*lbCertificate, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	id := hex.EncodeToString(raw)
	return &lbCertificate{ID: id, ProjectID: projectID, Name: cmp.Or(name, certNameFor(ask.Names[0], id)), CreatedAt: &now, Status: lbCertIssuing,
		Source: certSourceACME, ACME: ask}, nil
}

// certNameFor names a certificate the portal makes: the host name as far as a certificate's name may hold it (pve.LBNameOK),
// and the start of its id, since a project has each name once.
func certNameFor(host, id string) string {
	host = strings.ReplaceAll(strings.TrimPrefix(host, "*."), ".", "-")
	return strings.TrimRight(host[:min(len(host), 23)], "-") + "-" + id[:8]
}

// certItems is what stands between c and its next content: what its open order waits for, or, for one that is not valid for the
// names yet and has no order, what the authority's limits say now and what has to be done to prove the names.
func (h *Handler) certItems(ctx context.Context, projectID string, c *lbCertificate, ask CertificateAsk) ([]dnsnames.Item, error) {
	if h.certOrders == nil {
		return nil, nil
	}
	look := acme.Ask{CertificateID: c.ID, Owner: projectID, Authority: h.certDefaultAuthority(), KeyType: ask.KeyType}
	if len(c.Lacks(ask.Names)) > 0 {
		look.Names = ask.Names
	}
	o, err := h.certOrders.Look(ctx, look)
	if err != nil {
		return nil, err
	}
	var items []dnsnames.Item
	if len(look.Names) > 0 || o.Reason == acme.ReasonDoor || o.Reason == acme.ReasonWrite {
		if items, err = h.certDoors(ctx, projectID, ask.Names, false); err != nil {
			return nil, err
		}
	}
	if item, waits := certOrderItem(o, ask.Names); waits {
		items = append(items, item)
	}
	return items, nil
}

// CertificateMaterial is the content of a certificate, for a place that ends TLS outside a load balancer.
type CertificateMaterial struct {
	CertificateVersion
	Chain string `json:"-"`
	Key   string `json:"-"`
}

// CertificateMaterial answers the content of now of the certificate owner is bound to. A binding that was released, a
// project that is not enabled and a certificate that has no content valid for the owner's names yet (ErrCertificateWaits)
// get none.
func (h *Handler) CertificateMaterial(ctx context.Context, projectID, owner string) (m CertificateMaterial, err error) {
	if h.lbCerts == nil || h.lbCertKeys == nil {
		return m, errLBCertNoKey
	}
	if err := h.projectTakesUsage(ctx, projectID); err != nil {
		return m, err
	}
	var p CertificatePlace
	found, err := h.certPlaces().FindOne(ctx, pgdoc.M{"projectId": projectID, "owner": owner, "deletingAt": pgdoc.M{"$exists": false}}, &p)
	if err != nil {
		return m, err
	}
	var c lbCertificate
	if found {
		if found, err = h.lbCerts.FindOne(ctx, pgdoc.M{"_id": p.CertificateID, "projectId": projectID}, &c); err != nil {
			return m, err
		}
	}
	switch {
	case !found:
		return m, httpx.NotFound("Certificate not found")
	case c.waits() || len(c.Lacks(p.Hosts)) > 0:
		return m, ErrCertificateWaits
	}
	f, err := h.certContent(ctx, &c)
	var later certNotNow
	if errors.As(err, &later) {
		return m, certConflict(string(later))
	}
	if err != nil {
		return m, err
	}
	m.CertificateVersion = c.version()
	for rest := []byte(f.PEM); ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if b.Type == "CERTIFICATE" {
			m.Chain += string(pem.EncodeToMemory(b))
		} else {
			m.Key += string(pem.EncodeToMemory(b))
		}
	}
	return m, nil
}

// CertificateRelease ends the binding of owner: nobody writes to the place from now on, what was put outside the portal is
// taken away, and a certificate that CertificateEnsure made goes with its last use. No binding is no error. After an error
// the binding is over all the same and the loop finishes the rest; calling it again says whether that is done.
//
// It is refused inside a transaction: a rollback would take the mark back after the place was cleared.
func (h *Handler) CertificateRelease(ctx context.Context, projectID, owner string) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	if h.lbCerts == nil {
		return nil
	}
	var p CertificatePlace
	found := false
	if err := h.lbCertsLocked(ctx, projectID, func(ctx context.Context) (err error) {
		if found, err = h.certPlaces().FindOne(ctx, pgdoc.M{"projectId": projectID, "owner": owner}, &p); err != nil || !found || p.DeletingAt != nil {
			return err
		}
		_, err = h.certPlaces().SetByID(ctx, p.ID, pgdoc.M{"deletingAt": time.Now().UTC()}, nil)
		return err
	}); err != nil || !found {
		return err
	}
	return h.certPlacePass(ctx, p.ID, lbLockWait)
}

// certPlacePass is one try of a place under its lock, which it waits for up to wait: a place that is taken away is cleared,
// any other gets the version its certificate has now. An error of a delivery is on the row and is logged here; the one
// answered is of the database, the lock or a removal.
func (h *Handler) certPlacePass(ctx context.Context, id string, wait time.Duration) error {
	if h.sdnLock == nil {
		return errors.New("certificates: no lock is wired")
	}
	work, release, ok, err := h.sdnLock.HoldWork(ctx, "cert-place-"+id, lbLease, wait)
	if err != nil {
		return err
	}
	if !ok {
		if wait == 0 {
			return nil // somebody is at it; the next pass looks again
		}
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "The certificate is just being brought to this place. Try again in a moment")
	}
	defer release()
	call, cancel := context.WithTimeout(work, certPlaceFor) // what the row is told afterwards has no part of it
	defer cancel()

	var p CertificatePlace
	found, err := h.certPlaces().Get(work, id, &p)
	if err != nil || !found {
		return err
	}
	w := h.certWriters[p.Kind]
	if w.Deliver == nil {
		return fmt.Errorf("certificates: nothing writes to places of the kind %q", p.Kind)
	}
	if _, err := h.certPlaces().SetByID(work, id, pgdoc.M{"triedAt": time.Now().UTC()}, nil); err != nil { // before the call: one that hangs comes last next time
		return err
	}
	if p.DeletingAt != nil {
		if w.Remove != nil {
			if err := w.Remove(call, p); err != nil {
				return fmt.Errorf("certificate place %s: it could not be taken away: %s", p.Owner, certFault(err))
			}
		}
		return h.certPlaceDrop(work, &p)
	}

	if proj, err := h.lbEnabledProject(work, &Project{ID: p.ProjectID}); err != nil || proj == nil {
		return err // delivered after the resume
	}
	var c lbCertificate
	if found, err := h.lbCerts.FindOne(work, pgdoc.M{"_id": p.CertificateID, "projectId": p.ProjectID}, &c); err != nil || !found || c.waits() || len(c.Lacks(p.Hosts)) > 0 {
		return err // without content for its names there is nothing to bring
	}
	want := c.version()
	if _, err := h.certMark(work, &c); err != nil {
		return err
	}
	if p.runs(want, c.since) {
		return nil
	}
	var later certNotNow
	if _, err := h.certContent(work, &c); errors.As(err, &later) {
		_, err = h.certPlaces().SetFieldsOne(work, pgdoc.M{"_id": id, "revision": p.Revision}, pgdoc.M{"error": string(later)}, nil)
		return err
	} else if err != nil {
		return err
	}
	has, why, err := w.Deliver(call, p, want)
	if err != nil {
		slog.Warn("certificate place: delivery", "project", p.ProjectID, "owner", p.Owner, "certificate", c.ID, "generation", want.Generation, "reason", certFault(err))
		why = "The platform could not bring the certificate there. It tries again every minute"
	}
	set := pgdoc.M{"error": why}
	if has != (CertificateVersion{}) {
		set["applied"], set["since"], set["lastSeenAt"] = has, c.since, time.Now().UTC()
	}
	// Only for the certificate this began with: after a change to another one, and back, the place may run either.
	_, err = h.certPlaces().SetFieldsOne(work, pgdoc.M{"_id": id, "revision": p.Revision}, set, nil)
	return err
}

// certFault is what the log says of a writer's error. Its own words may quote what the place was given, and a key is part of
// that.
func certFault(err error) string {
	switch {
	case errors.Is(err, ErrCertificateWaits):
		return "no content yet"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	return "the writer failed"
}

// certPlaceDrop deletes the row of a place that was cleared, and a certificate that was made for an owner and has no other use.
func (h *Handler) certPlaceDrop(ctx context.Context, p *CertificatePlace) error {
	return h.certLocked(ctx, p.ProjectID, p.CertificateID, func(ctx context.Context) error {
		if _, err := h.certPlaces().DeleteByID(ctx, p.ID); err != nil {
			return err
		}
		return h.certDropUnused(ctx, p.ProjectID, p.CertificateID)
	})
}

// certDrop is certDropUnused in a transaction of its own.
func (h *Handler) certDrop(ctx context.Context, projectID, id string) error {
	return h.certLocked(ctx, projectID, id, func(ctx context.Context) error { return h.certDropUnused(ctx, projectID, id) })
}

// certDropUnused deletes a certificate that CertificateEnsure made once nothing uses it. It runs under certLocked.
func (h *Handler) certDropUnused(ctx context.Context, projectID, id string) error {
	used, err := h.lbCertsUsed(ctx, projectID)
	if err != nil || len(used[id]) > 0 {
		return err
	}
	if places, err := h.certPlacesOf(ctx, projectID, id); err != nil || len(places) > 0 {
		return err
	}
	if gone, err := h.lbCerts.DeleteOne(ctx, pgdoc.M{"_id": id, "projectId": projectID, "madeFor": pgdoc.M{"$exists": true}}); err != nil || !gone {
		return err
	}
	return h.certEnd(ctx, id)
}

// certSweep deletes the certificates that were made for an owner and outlived their last use elsewhere: a listener named them
// after the owner had gone, and does not any more.
func (h *Handler) certSweep(ctx context.Context) error {
	if err := h.certPlaces().Ensure(ctx); err != nil {
		return err
	}
	rows, err := h.lbCerts.DB().Pool.Query(ctx, `SELECT c.id, c.doc->>'projectId' FROM "`+h.lbCerts.Name()+`" c WHERE c.doc ? 'madeFor'
	 AND NOT EXISTS (SELECT 1 FROM "`+h.certPlaces().Name()+`" p WHERE p.doc->>'certificateId' = c.id)`)
	if err != nil {
		return err
	}
	left, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ ID, ProjectID string }])
	if err != nil {
		return err
	}
	for _, c := range left {
		if err := h.certDrop(ctx, c.ProjectID, c.ID); err != nil {
			return err
		}
	}
	return nil
}

// certPlaceName is what a person calls the place of owner: the role of an app by the app's name, else its kind and reference.
func (h *Handler) certPlaceName(ctx context.Context, projectID, owner string) string {
	if ref, ok := strings.CutPrefix(owner, "app/"); ok {
		id, role, _ := strings.Cut(ref, "/")
		rows, err := h.cloud.FindByProjectAndType(ctx, projectID, cloud.TypeApp)
		if err != nil {
			slog.Warn("certificate place: the name of its app", "project", projectID, "owner", owner, "err", err)
		}
		for i := range rows {
			if a, err := appOfRow(&rows[i]); err == nil && a.ID == id {
				return "app " + a.Name + " (" + role + ")"
			}
		}
	}
	return strings.Replace(owner, "/", " ", 1)
}

// certPlaceView is what the API says of a place that is not a load balancer. c is marked (certMark).
func (h *Handler) certPlaceView(ctx context.Context, p *CertificatePlace, c *lbCertificate, enabled bool) lbCertPlace {
	_, ref, _ := strings.Cut(p.Owner, "/")
	v := lbCertPlace{Kind: p.Kind, Ref: ref, Name: h.certPlaceName(ctx, p.ProjectID, p.Owner), State: lbPlaceBehind}
	lacks := c.Lacks(p.Hosts)
	switch {
	case p.DeletingAt != nil:
		v.Reason = "The certificate is being taken away from here"
	case c.waits():
		v.State = lbPlaceWaiting
	case len(lacks) > 0:
		v.State, v.Reason = lbPlaceWaiting, "The certificate is not valid for "+strings.Join(lacks, ", ")+" yet. What was in place before stays until it is"
	case !enabled:
		v.Reason = "The project is not active: it gets no new certificate until it is"
	case p.runs(c.version(), c.since):
		v.State = lbPlaceCurrent
	case p.Error != "":
		v.Reason = p.Error
	case time.Since(lbLatest(c.CreatedAt, c.UpdatedAt, p.CreatedAt)) < lbPlaceUpdatingFor:
		v.State = lbPlaceUpdating
	default:
		v.Reason = "It was not seen with the certificate of now yet. The platform tries again every minute"
	}
	return v
}

// certNow is the version of a certificate with content; counted says that the portal counted its generation, which it did
// not before 0.18: such a content is the only one there was.
type certNow struct {
	CertificateVersion
	projectID string
	counted   bool
	since     int // certWatch.since
}

// certsNow reads the versions of all projects' certificates with content, and leaves the content out: it runs every minute.
func (h *Handler) certsNow(ctx context.Context) (map[string]certNow, error) {
	if err := h.lbCerts.Ensure(ctx); err != nil {
		return nil, err
	}
	rows, err := h.lbCerts.DB().Pool.Query(ctx, `SELECT id, coalesce(doc->>'projectId',''), coalesce((doc->>'generation')::int, 0), coalesce(doc->>'file',''), doc ? 'issued'
	 FROM "`+h.lbCerts.Name()+`" WHERE coalesce(doc->>'sealed','')<>'' AND NOT doc ? 'secretHash'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]certNow{}
	var got []string // by the portal
	for rows.Next() {
		var c certNow
		issued := false
		if err := rows.Scan(&c.CertificateID, &c.projectID, &c.Generation, &c.File, &issued); err != nil {
			return nil, err
		}
		if issued {
			got = append(got, c.CertificateID)
		}
		c.counted, c.Generation = c.Generation > 0, max(c.Generation, 1)
		out[c.CertificateID] = c
	}
	if err := rows.Err(); err != nil || len(got) == 0 {
		return out, err
	}
	marked := lbCertificate{Issued: &lbCertACME{}}
	if _, err := h.certMark(ctx, &marked); err != nil {
		return nil, err
	}
	for _, id := range got {
		c := out[id]
		c.since = marked.since
		out[id] = c
	}
	return out, nil
}

// DeliverCertificates is one pass of the loop, a maintenance job: every place that was not seen with the version its
// certificate has now is asked again. It returns when all it began has ended, so that a stop of the portal waits for that; only
// the retries after the start of a balancer's VM go on by themselves, as every lbRetry does.
func (h *Handler) DeliverCertificates(ctx context.Context) {
	if h.lbCerts == nil || h.sdnLock == nil {
		return
	}
	certs, err := h.certsNow(ctx)
	if err != nil {
		slog.Error("certificates: read", "err", err)
		return
	}
	var balancers sync.WaitGroup
	defer balancers.Wait()
	balancers.Go(func() {
		defer lbRecover("certificates", "", nil)
		if err := h.certDeliverBalancers(ctx, certs); err != nil {
			slog.Error("certificates: load balancers", "err", err)
		}
	})
	if err := h.certSweep(ctx); err != nil {
		slog.Error("certificates: those without a use", "err", err)
	}
	var places []CertificatePlace
	if err := h.certPlaces().Find(ctx, pgdoc.M{}, &places); err != nil {
		slog.Error("certificates: places", "err", err)
		return
	}
	places = slices.DeleteFunc(places, func(p CertificatePlace) bool {
		c, serves := certs[p.CertificateID]
		return p.DeletingAt == nil && (!serves || p.runs(c.CertificateVersion, c.since))
	})
	// Those that were not tried for longest come first: when time is short, what hangs waits.
	slices.SortStableFunc(places, func(a, b CertificatePlace) int { return lbLatest(a.TriedAt).Compare(lbLatest(b.TriedAt)) })
	certTries(ctx, len(places), func(i int) {
		p := &places[i]
		defer lbRecover("certificate place", p.ID, nil)
		if err := h.certPlacePass(ctx, p.ID, 0); err != nil && ctx.Err() == nil {
			slog.Warn("certificate place: tried again in a minute", "project", p.ProjectID, "owner", p.Owner, "err", err)
		}
	})
}

// certTries calls try for each of n, certPlacesAtOnce side by side, begins none after the end of ctx, and returns when all
// it began have ended.
func certTries(ctx context.Context, n int, try func(i int)) {
	slots := make(chan struct{}, certPlacesAtOnce)
	var tries sync.WaitGroup
	defer tries.Wait()
	for i := range n {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		tries.Go(func() {
			defer func() { <-slots }()
			try(i)
		})
	}
}

// certBehind says that an appliance of lb, of project projectID, was not seen with the content of now of a certificate its
// listeners name. Only the certificates are looked at: an appliance that is down, or has another change to take, is no
// matter of this loop, and a content from before generations was the only one, so its balancer is left alone. Secret certificates of a
// Kubernetes cluster are not in certs. One whose apply was held up by a certificate is asked again: a change
// of another kind may wait with it.
func certBehind(lb *loadBalancer, projectID string, certs map[string]certNow) bool {
	if lb.CertsHeld {
		return true
	}
	gens := map[string]int{}
	for _, l := range lb.Listeners {
		for _, id := range l.Certificates {
			if c := certs[id]; c.counted && c.projectID == projectID {
				if gens[id] = c.Generation; c.since > 0 {
					gens[certSinceKey] = c.since
				}
			}
		}
	}
	if !lb.HA {
		return !lbGensSeen(lb.CertGenerations, gens)
	}
	return slices.ContainsFunc(lb.Appliances, func(a lbAppliance) bool { return a.State != lbAppGone && !lbGensSeen(a.CertGenerations, gens) })
}

// certDeliverBalancers does one apply of every load balancer that is behind. New content is brought at once by whoever stores
// it (lbCertDeliver) and tried for two minutes; this is what comes after that, and after a stop of the portal in between. An
// apply starts a stopped appliance and does nothing in a project that is not enabled.
func (h *Handler) certDeliverBalancers(ctx context.Context, certs map[string]certNow) error {
	counted := false
	for _, c := range certs {
		counted = counted || c.counted
	}
	if !counted {
		return nil
	}
	rows, err := h.cloud.FindByType(ctx, cloud.TypeLoadBalancer)
	if err != nil {
		return err
	}
	h.certTriedMu.Lock()
	tried := map[string]time.Time{}
	rows = slices.DeleteFunc(rows, func(row cloud.CloudResource) bool {
		lb, err := lbOfRow(&row)
		if err != nil || !certBehind(lb, row.ProjectID, certs) {
			return true
		}
		tried[row.ExternalID] = h.certTried[row.ExternalID]
		return time.Since(tried[row.ExternalID]) < certBalancerEvery
	})
	h.certTried = tried
	h.certTriedMu.Unlock()
	certTries(ctx, len(rows), func(i int) {
		row := &rows[i]
		defer lbRecover("certificate", row.ExternalID, nil)
		h.certTriedMu.Lock()
		h.certTried[row.ExternalID] = time.Now()
		h.certTriedMu.Unlock()
		if err := h.certDeliverBalancer(ctx, row); err != nil {
			slog.Warn("load balancer: apply of a changed certificate", "project", row.ProjectID, "lb", row.ExternalID, "err", err)
		}
	})
	return nil
}

// certDeliverBalancer is one apply of a balancer that is still behind once its lock is held: whoever held it before may have
// brought the certificates, and a balancer that has them gets no call. A push that is held waits for the next one of these
// (certBalancerEvery). A VM that it started is looked at again soon: the row reads DEGRADED until then, and with every
// certificate in place by now no other pass of this loop comes. So is a standby whose keepalived update waits, a pair
// whose roles were not clear, or an appliance that gave no answer after the pushes (loadBalancer.recheck).
func (h *Handler) certDeliverBalancer(ctx context.Context, row *cloud.CloudResource) error {
	ctx, cancel := context.WithTimeout(ctx, lbLockMaxFor)
	defer cancel()
	es, err := h.esSvc.Get(ctx, row.ServiceID)
	if err != nil {
		return err
	}
	proj := &Project{ID: row.ProjectID}
	var applied *loadBalancer
	_, _, err = h.lbApplyWhen(ctx, es, proj, row.ExternalID, func(lb *loadBalancer) (bool, error) {
		applied = lb
		certs, err := h.certsNow(ctx)
		return err == nil && certBehind(lb, row.ProjectID, certs), err
	})
	if applied != nil && (applied.started || applied.recheck) {
		h.lbApplyAgain(es, proj, row.ExternalID)
	}
	return err
}

// teardownCertPlaces clears every place of a project that is being deleted. An error asks for another pass; a place that
// could not be cleared for a day no longer holds up the deletion, and the log names it.
func (h *Handler) teardownCertPlaces(ctx context.Context, projectID string) error {
	if h.lbCerts == nil {
		return nil
	}
	now := time.Now().UTC()
	var rows []CertificatePlace
	// The lock waits for a CertificateEnsure that was allowed before the deletion began; a later one is refused.
	if err := h.lbCertsLocked(ctx, projectID, func(ctx context.Context) error {
		if err := h.certPlaces().Find(ctx, pgdoc.M{"projectId": projectID}, &rows); err != nil || len(rows) == 0 {
			return err
		}
		_, err := h.certPlaces().SetFields(ctx, pgdoc.M{"projectId": projectID, "deletingAt": pgdoc.M{"$exists": false}}, pgdoc.M{"deletingAt": now}, nil)
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for i := range rows {
		p := &rows[i]
		err := h.certPlacePass(ctx, p.ID, lbLockWait)
		if err != nil && p.DeletingAt != nil && now.Sub(*p.DeletingAt) > certPlaceGiveUp {
			slog.Warn("teardown: a certificate could not be taken away for a day; what is left of it there stays", "project", projectID, "owner", p.Owner, "certificate", p.CertificateID, "err", err)
			err = h.certPlaceDrop(ctx, p)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
