package project

// cloud_cert_alarms.go: what goes wrong with a certificate for long enough that somebody has to look: it is about to end, its
// renewal does not come through, or a place does not take it. The console shows an alarm as long as it is true, and the owners of
// the project get one mail about it. What became of that mail is on the row, and is shown too: a site without a mail server
// would else have told nobody.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	certAlarmTemplate = "certificate_alarm"
	// certFailingFor is how long a renewal may fail, or wait for somebody, before it is an alarm, and certBehindFor how long a
	// place may be behind.
	certFailingFor = 3 * 24 * time.Hour
	certBehindFor  = 24 * time.Hour
	// certMailAgain is when a mail that did not go out is tried again, also after a mail server was set up.
	certMailAgain = time.Hour

	certMailSent    = "sent"
	certMailFailed  = "failed"
	certMailSkipped = "skipped" // no mail server, or the operator switched the template off
	certMailSending = "sending" // a pass that stopped there leaves it: tried again
)

// certEndDays are the days before its end on which there is an alarm: of a certificate the portal renews, and of an upload.
var certEndDays = map[bool][]int{true: {1, 3, 7}, false: {1, 7, 14, 30}}

// certMailer sends a mail from a template and says whether it went out (mail.Service).
type certMailer interface {
	TrySendTemplate(ctx context.Context, key string, to []string, vars map[string]any) (sent bool, err error)
}

// SetCertificateMail wires the mails about alarms.
func (h *Handler) SetCertificateMail(m certMailer) { h.certMail = m }

// certAlarm is a row of certificateAlarm. Its id says what it is about: the certificate, its generation, the kind, and the days or
// the place.
type certAlarm struct {
	ID            string    `json:"id"`
	CertificateID string    `json:"certificateId"`
	ProjectID     string    `json:"projectId"`
	Generation    int       `json:"generation"`
	Since         time.Time `json:"since"`
	// RaisedAt is when it became an alarm; before that it is only watched.
	RaisedAt *time.Time      `json:"raisedAt,omitempty"`
	Message  string          `json:"message"`
	Mails    []certAlarmMail `json:"mails,omitempty"`
	after    time.Duration   // how long it is watched first
	failed   bool            // a renewal that failed: for the audit trail
}

// certAlarmMail is the receipt of one address. Without a state nothing was tried yet.
type certAlarmMail struct {
	To    string    `json:"to"`
	State string    `json:"state,omitempty"`
	At    time.Time `json:"at,omitzero"`
}

// certAlarmView is an alarm as the API answers it. It names no address.
type certAlarmView struct {
	Message string `json:"message"`
	Mail    string `json:"mail,omitempty"` // sent (to every owner), failed, skipped; none while one is still to be mailed
}

func (h *Handler) certAlarms() *pgdoc.Store {
	if h.lbCerts == nil {
		return nil
	}
	return h.lbCerts.DB().C("certificateAlarm")
}

func certAlarmKey(certID string, generation int) string {
	return certID + "/" + strconv.Itoa(generation)
}

// certAlarmsOf is what is wrong with the content c has now. o is its open order, if it has one, and places where it is used;
// none of a project that is not enabled, which gets no new certificate.
func certAlarmsOf(c *lbCertificate, o *acme.Order, places []lbCertPlace, now time.Time) (out []certAlarm) {
	if !c.serves() {
		return nil
	}
	add := func(what string, a certAlarm) {
		a.ID, a.CertificateID, a.ProjectID, a.Generation = certAlarmKey(c.ID, c.generation())+"/"+what, c.ID, c.ProjectID, c.generation()
		out = append(out, a)
	}
	const day = 24 * time.Hour
	at := func(t time.Time) string { return t.UTC().Format("2 January 2006, 15:04") + " UTC" }
	why := ""
	if o != nil && o.Message != "" {
		why = ". " + o.Message
	}
	ended := now.After(c.NotAfter)
	for _, n := range certEndDays[c.ACME != nil] {
		// Before its renewal is due, at one third of the lifetime, an alarm means nothing. Nothing renews an upload, so for that
		// one every day counts, however short it lives; and one that has ended is no news: the page says it, and a site that has
		// its first authority now holds such ones of years.
		if left := time.Duration(n) * day; c.NotAfter.Sub(now) > left || c.ACME != nil && left > c.NotAfter.Sub(c.NotBefore)/3 || c.ACME == nil && ended {
			continue
		}
		called := c.called()
		msg := strings.ToUpper(called[:1]) + called[1:] + map[bool]string{false: " ends on ", true: " ended on "}[ended] + at(c.NotAfter)
		if c.ACME != nil {
			msg += ", and the portal has not renewed it yet" + why
		} else {
			msg += ". Nothing renews it: replace it, or let the portal renew it"
		}
		add("ends/"+strconv.Itoa(n), certAlarm{Message: msg})
		break // the smallest number of days alone
	}
	if o != nil && c.ACME != nil && o.Since != nil && now.Sub(*o.Since) >= certFailingFor {
		add("renewal", certAlarm{failed: true, Message: "The portal has been trying to renew " + c.called() + " since " + at(*o.Since) + why + ". The one in use ends on " + at(c.NotAfter)})
	}
	for _, p := range places {
		// The function edge publishes snapshots without acknowledging certificate versions.
		if c.forFunctionDomain() || p.State == lbPlaceCurrent || p.State == lbPlaceWaiting {
			continue
		}
		msg := p.Name + " was not seen with the current content of certificate " + c.Name + " for a day"
		if p.Reason != "" {
			msg += ". " + p.Reason
		}
		add("place/"+p.Kind+"/"+p.Ref, certAlarm{after: certBehindFor, Message: msg})
	}
	return out
}

// certAlarmPass brings the rows in line with what is wrong now, and mails what was not mailed yet. certs are all certificates.
//
// ponytail: it renders the configuration of every load balancer with a certificate once a minute, to know whether it is behind;
// do that every ten minutes when a site has thousands of them.
func (h *Handler) certAlarmPass(ctx context.Context, certs []lbCertificate, open map[string]acme.Order, w certWatch, now time.Time) error {
	if err := h.certAlarms().Ensure(ctx); err != nil {
		return err
	}
	var rows []certAlarm
	if err := h.certAlarms().Find(ctx, pgdoc.M{}, &rows); err != nil {
		return err
	}
	have := map[string]*certAlarm{}
	for i := range rows {
		have[rows[i].ID] = &rows[i]
	}
	byProject := map[string][]lbCertificate{}
	for _, c := range certs {
		byProject[c.ProjectID] = append(byProject[c.ProjectID], c)
	}
	var errs []error
	for id, list := range byProject {
		keep := func(match func(*certAlarm) bool) { // what is not known now stays as it is
			for i := range rows {
				if match(&rows[i]) {
					delete(have, rows[i].ID)
				}
			}
		}
		p, err := h.svc.GetProjectByID(ctx, id)
		var he *httpx.HTTPError
		if errors.As(err, &he) && he.Status == http.StatusNotFound || err == nil && p.Deleting() {
			continue
		}
		owners := sync.OnceValues(func() ([]string, error) { return h.certOwners(ctx, p) })
		places := map[string][]lbCertPlace{}
		if err == nil && p.IsEnabled() {
			places, err = h.lbCertPlaces(ctx, p, list)
		}
		if err != nil {
			errs = append(errs, err)
			keep(func(a *certAlarm) bool { return a.ProjectID == id })
			continue
		}
		for i := range list {
			c := &list[i]
			if w.holds(c) && now.Sub(w.HeldSince) < certAway { // it may be near its end only because the database is old, and is renewed right now
				keep(func(a *certAlarm) bool { return a.CertificateID == c.ID })
				continue
			}
			var o *acme.Order
			if row, ok := open[c.ID]; ok {
				o = &row
			}
			for _, a := range certAlarmsOf(c, o, places[c.ID], now) {
				if was := have[a.ID]; was != nil {
					a.Since, a.RaisedAt, a.Mails = was.Since, was.RaisedAt, was.Mails
					if was.RaisedAt != nil {
						a.Message = was.Message // what was mailed
					}
					delete(have, a.ID)
				} else {
					a.Since = now
				}
				if err := h.certAlarmKeep(ctx, p, c, &a, now, owners); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	for id := range have {
		if _, err := h.certAlarms().DeleteByID(ctx, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// certOwners are the addresses of the owners of a project now.
func (h *Handler) certOwners(ctx context.Context, p *Project) (to []string, err error) {
	members, err := h.svc.Members(ctx, p)
	for _, m := range members {
		if m.Role == RoleOwner && m.Email != "" {
			to = append(to, m.Email)
		}
	}
	return to, err
}

// certAlarmMails brings the receipts of an alarm in line with whom it goes to now: everybody of to has one, and one of somebody
// else stays only where his mail went out, so that he gets no second one when he is an owner again.
func certAlarmMails(have []certAlarmMail, to []string) []certAlarmMail {
	out := slices.DeleteFunc(slices.Clone(have), func(m certAlarmMail) bool {
		return m.State != certMailSent && !slices.ContainsFunc(to, func(addr string) bool { return strings.EqualFold(m.To, addr) })
	})
	for _, addr := range to {
		if !slices.ContainsFunc(out, func(m certAlarmMail) bool { return strings.EqualFold(m.To, addr) }) {
			out = append(out, certAlarmMail{To: addr})
		}
	}
	return out
}

// certAlarmKeep stores one alarm and mails it once it is one: to every owner of now, each until his own mail went out. Whom it goes
// to is on the row before the first mail, so that a pass that stops between two of them leaves the rest to the next one.
func (h *Handler) certAlarmKeep(ctx context.Context, p *Project, c *lbCertificate, a *certAlarm, now time.Time, owners func() ([]string, error)) error {
	raise := a.RaisedAt == nil && now.Sub(a.Since) >= a.after
	if raise {
		a.RaisedAt = &now
	}
	if a.Since.Equal(now) {
		if _, err := h.certAlarms().InsertOne(ctx, a); pgdoc.IsDup(err) {
			return nil // another pass is at it
		} else if err != nil {
			return err
		}
	} else if raise {
		if ok, err := h.certAlarms().SetFieldsOne(ctx, pgdoc.M{"_id": a.ID, "raisedAt": pgdoc.M{"$exists": false}}, pgdoc.M{"raisedAt": now, "message": a.Message}, nil); err != nil || !ok {
			return err
		}
	}
	if raise && a.failed {
		h.certAudit(ctx, c, "RENEW", audit.OutcomeFailure)
	}
	if a.RaisedAt == nil {
		return nil
	}
	to, err := owners()
	if err != nil {
		return err
	}
	if !slices.Equal(a.Mails, certAlarmMails(a.Mails, to)) {
		if err := h.certAlarms().DB().WithTx(ctx, func(tc context.Context) error {
			var row certAlarm
			found, err := h.certAlarms().GetForUpdate(tc, a.ID, &row)
			if err != nil || !found {
				return err
			}
			a.Mails = certAlarmMails(row.Mails, to)
			_, err = h.certAlarms().SetByID(tc, a.ID, pgdoc.M{"mails": a.Mails}, nil)
			return err
		}); err != nil {
			return err
		}
	}
	var errs []error
	for i := range a.Mails {
		if m := &a.Mails[i]; m.due(now) && ctx.Err() == nil {
			errs = append(errs, h.certAlarmSend(ctx, p, c, a, m, now))
		}
	}
	return errors.Join(errs...)
}

func (m certAlarmMail) due(now time.Time) bool {
	return m.State != certMailSent && now.Sub(m.At) >= certMailAgain
}

// certAlarmSend is one try of one mail. The row says so before it, and another pass that finds it under way leaves it alone.
func (h *Handler) certAlarmSend(ctx context.Context, p *Project, c *lbCertificate, a *certAlarm, m *certAlarmMail, now time.Time) error {
	// put stores what m says, unless the row is no longer as this pass left it.
	put := func(ctx context.Context, was certAlarmMail) (ok bool, err error) {
		err = h.certAlarms().DB().WithTx(ctx, func(tc context.Context) error {
			var row certAlarm
			found, err := h.certAlarms().GetForUpdate(tc, a.ID, &row)
			if err != nil || !found {
				return err
			}
			i := slices.IndexFunc(row.Mails, func(have certAlarmMail) bool { return have.To == m.To })
			if i < 0 || row.Mails[i].State != was.State || !row.Mails[i].At.Equal(was.At) {
				return nil
			}
			row.Mails[i] = *m
			ok, err = h.certAlarms().Replace(tc, a.ID, &row)
			return err
		})
		return ok && err == nil, err
	}
	was := *m
	m.State, m.At = certMailSending, now
	if ok, err := put(ctx, was); err != nil || !ok {
		return err
	}
	sent, err := false, error(nil)
	if h.certMail != nil {
		link := ""
		if h.consoleURL != "" {
			link = h.consoleURL + "/p/" + p.ID + "/certificates"
		}
		sent, err = h.certMail.TrySendTemplate(ctx, certAlarmTemplate, []string{m.To}, map[string]any{
			"certificateName": c.Name, "names": strings.Join(c.DNSNames, ", "), "projectName": p.Name, "message": a.Message, "certificatesUrl": link})
	}
	was = *m
	switch {
	case err != nil: // mail.Service has logged why
		m.State = certMailFailed
	case sent:
		m.State = certMailSent
	default:
		m.State = certMailSkipped
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, err = put(ctx, was)
	return err
}

// certAlarmViews are the alarms of a project's certificates, by certAlarmKey. Of several mails the worst counts, and nothing is
// said while one is still to go out.
func (h *Handler) certAlarmViews(ctx context.Context, projectID string) (map[string][]certAlarmView, error) {
	var rows []certAlarm
	if err := h.certAlarms().Find(ctx, pgdoc.M{"projectId": projectID, "raisedAt": pgdoc.M{"$exists": true}}, &rows, pgdoc.Sort(pgdoc.AscK("raisedAt", pgdoc.KTime))); err != nil {
		return nil, err
	}
	out := map[string][]certAlarmView{}
	for _, a := range rows {
		v := certAlarmView{Message: a.Message}
		has := func(states ...string) bool {
			return slices.ContainsFunc(a.Mails, func(m certAlarmMail) bool { return slices.Contains(states, m.State) })
		}
		switch {
		case has(certMailFailed):
			v.Mail = certMailFailed
		case has(certMailSkipped):
			v.Mail = certMailSkipped
		case has(certMailSent) && !has("", certMailSending):
			v.Mail = certMailSent
		}
		k := certAlarmKey(a.CertificateID, a.Generation)
		out[k] = append(out[k], v)
	}
	return out, nil
}
