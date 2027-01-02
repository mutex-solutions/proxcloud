package project

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/miekg/dns"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) registerMail() {
	h.appHooks["mail"] = appHook{
		Check: h.mailCheck, BeforeNames: h.mailBeforeNames, Rules: h.mailRules,
		AfterRun: h.mailAfterRun, View: h.mailView, Forget: h.mailForget,
	}
	h.appPasses = append(h.appPasses, func(ctx context.Context) {
		if err := h.settleMailGrants(ctx); err != nil {
			slog.Warn("app: some outgoing mail rules could not be applied")
		}
		if err := h.sweepHeldAddresses(ctx); err != nil {
			slog.Warn("app: some held mail addresses could not be checked")
		}
	})
}

// mailAddressRE is the mail gateway's own rule for an address (the format "email" of PVE::JSONSchema). Its rule for the
// domain differs from the one for a domain alone.
var mailAddressRE = regexp.MustCompile(`^[\w+~-]+(\.[\w+~-]+)*@[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*$`)

// The same constraints apply to a change of relay or trusted senders. The
// fixed names of an installed app, on the other hand, should now receive mail.
func mailFormProblems(values map[string]any) []apps.Problem {
	domain := mailDNSName(strAny(values["domain"]))
	mx, web := mailDNSName(strAny(values["mxHost"])), mailDNSName(strAny(values["webHost"]))
	var problems []apps.Problem
	if mx == web {
		problems = append(problems, apps.Problem{Field: "webHost", Message: "Choose different names for the gateway and webmail."})
	}
	if relay := mailDNSName(strAny(values["relayHost"])); relay != "" && (relay == mx || relay == web || relay == domain) {
		problems = append(problems, apps.Problem{Field: "relayHost", Message: "The relay cannot be this mail server."})
	}
	for _, sender := range strings.Fields(strAny(values["accept"])) {
		// The gateway refuses any other entry, and that would end the run.
		if !mailAddressRE.MatchString(sender) && !pve.ValidVMName(sender) {
			problems = append(problems, apps.Problem{Field: "accept", Message: "\"" + sender + "\" is not a mail address or a domain name. Enter entries such as name@example.com or example.com."})
			break
		}
		name := mailDNSName(sender[strings.LastIndexByte(sender, '@')+1:])
		if name == domain || strings.HasSuffix(name, "."+domain) {
			problems = append(problems, apps.Problem{Field: "accept", Message: "Do not always accept senders from your own domain or its subdomains."})
			break
		}
	}
	return problems
}

func (h *Handler) mailCheck(ctx context.Context, c appHookCheck) (appHookChecked, error) {
	v := c.Values
	problems := mailFormProblems(v)
	names, err := h.mailNameProblems(ctx, c.Project.ID, strAny(v["domain"]), strAny(v["mxHost"]), strAny(v["webHost"]), nil)
	return appHookChecked{Problems: append(problems, names...)}, err
}

type errMailName string

func (e errMailName) Error() string { return string(e) }

func (h *Handler) mailBeforeNames(ctx context.Context, _ *cloud.CloudResource, a *appRow, in *appInstance) error {
	if err := h.noteMailAddresses(ctx, a, in.ProjectID, in.ServiceID); err != nil || a.Installed {
		return err
	}
	ours := map[string]string{}
	for _, role := range a.Roles {
		ours[role.Name] = role.PublicIP
	}
	v := a.Values
	problems, err := h.mailNameProblems(ctx, in.ProjectID, strAny(v["domain"]), strAny(v["mxHost"]), strAny(v["webHost"]), ours)
	if err != nil {
		return err
	}
	if len(problems) != 0 {
		// The form's advice alone would lead nowhere: an app that exists keeps its names.
		return errMailName(problems[0].Message + ". The names of this app cannot be changed: delete it and install it again")
	}
	return nil
}

// A decision belongs to one gateway, not to its reusable VM number. Only a
// completed write of that revision and UUID can acknowledge the decision.
type mailGrant struct {
	ID        string     `json:"id"`
	ProjectID string     `json:"projectId"`
	ServiceID string     `json:"serviceId"`
	RowID     string     `json:"rowId"`
	AppName   string     `json:"appName"`
	Domain    string     `json:"domain"`
	HostName  string     `json:"hostName"`
	ServerID  string     `json:"serverId"`
	UUID      string     `json:"uuid"`
	PublicIP  string     `json:"publicIp"`
	MailboxIP string     `json:"mailboxIp"`
	Wanted    bool       `json:"wanted"`
	State     string     `json:"state"`
	Note      string     `json:"note"`
	By        string     `json:"by"`
	AskedAt   time.Time  `json:"askedAt"`
	DecidedAt *time.Time `json:"decidedAt,omitempty"`
	Rev       int64      `json:"rev"`
	DoneRev   int64      `json:"doneRev"`
	DoneUUID  string     `json:"doneUuid"`
	Open      bool       `json:"open"`
	PTR       []string   `json:"ptr"` // nil with ptrAt: no resolver answered; []: no PTR
	PTRAt     *time.Time `json:"ptrAt,omitempty"`
}

func (g *mailGrant) pending() bool { return g.DoneRev != g.Rev || g.DoneUUID != g.UUID }

func (g *mailGrant) belongsTo(in *appInstance) bool {
	return g.ProjectID == in.ProjectID && g.ServiceID == in.ServiceID && g.RowID == in.RowID
}

func (g *mailGrant) gateway(a *appRow) bool {
	return g.UUID != "" && slices.ContainsFunc(a.Roles, func(r appRole) bool {
		return r.Name == "gateway" && r.UUID == g.UUID && r.ServerID == g.ServerID
	})
}

func (g *mailGrant) allows(a *appRow) bool {
	return g.Wanted && g.State == "ALLOWED" && a.Values["outgoing"] == "direct" && g.gateway(a)
}

// Do not let pgdoc recreate a missing table and mistake a storage failure for
// a first install with no grant yet.
func (h *Handler) readMailGrant(ctx context.Context, id string) (*mailGrant, error) {
	var g mailGrant
	err := h.mailGrants.DB().Pool.QueryRow(ctx, `SELECT doc FROM app_mail_grant WHERE id=$1`, id).Scan(&g)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	g.ID = id
	return &g, err
}

func (h *Handler) mailRules(ctx context.Context, a *appRow, in *appInstance, role string) ([]pve.FirewallRule, error) {
	if role != "gateway" {
		return nil, nil
	}
	g, err := h.readMailGrant(ctx, a.ID)
	if err != nil || g == nil {
		return nil, err
	}
	if !g.belongsTo(in) {
		return nil, cloud.ErrRowGone
	}
	if g.allows(a) {
		return []pve.FirewallRule{pve.AppRule("out", "tcp", "25", pve.AppInternet)}, nil
	}
	return nil, nil
}

func (h *Handler) mailAfterRun(ctx context.Context, _ *cloud.CloudResource, a *appRow, in *appInstance) error {
	var gateway, mailbox appRole
	for _, role := range a.Roles {
		switch role.Name {
		case "gateway":
			gateway = role
		case "mailbox":
			mailbox = role
		}
	}
	if gateway.UUID == "" || gateway.ServerID == "" || gateway.PublicIP == "" || mailbox.PublicIP == "" {
		return cloud.ErrRowGone
	}
	// Decisions do not wait for appLock. Lock the row while merging the run's
	// fields so an operator's concurrent decision cannot be lost.
	return h.mailGrants.DB().WithTx(ctx, func(tc context.Context) error {
		var g mailGrant
		found, err := h.mailGrants.GetForUpdate(tc, a.ID, &g)
		if err != nil {
			return err
		}
		if found && !g.belongsTo(in) {
			return cloud.ErrRowGone
		}
		wanted := a.Values["outgoing"] == "direct"
		set := pgdoc.M{"appName": a.Name, "domain": a.Values["domain"], "hostName": a.Values["mxHost"],
			"serverId": gateway.ServerID, "publicIp": gateway.PublicIP, "mailboxIp": mailbox.PublicIP}
		if g.UUID != gateway.UUID || g.Wanted != wanted {
			set["wanted"], set["rev"] = wanted, g.Rev+1
		}
		var unset []string
		if g.UUID != gateway.UUID {
			set["uuid"], set["state"], set["askedAt"] = gateway.UUID, "ASKED", time.Now().UTC()
			unset = append(unset, "by", "note", "decidedAt")
		}
		if !found {
			set["_id"], set["projectId"], set["serviceId"], set["rowId"] = a.ID, in.ProjectID, in.ServiceID, in.RowID
			_, err = h.mailGrants.InsertOne(tc, set)
			return err
		}
		if g.PublicIP != gateway.PublicIP || g.UUID != gateway.UUID {
			unset = append(unset, "ptr", "ptrAt")
		}
		_, err = h.mailGrants.SetByID(tc, a.ID, set, unset)
		return err
	})
}

func (h *Handler) mailForget(ctx context.Context, projectID, appID string) error {
	filter := pgdoc.M{"projectId": projectID}
	if appID != "" {
		filter["_id"] = appID
	}
	_, err := h.mailGrants.DeleteMany(ctx, filter)
	return err
}

func (h *Handler) mailView(ctx context.Context, _ *cloud.CloudResource, a *appRow, in *appInstance) (appHookView, error) {
	if !a.Installed || a.Values["outgoing"] != "direct" {
		return appHookView{}, nil
	}
	g, err := h.readMailGrant(ctx, a.ID)
	if err != nil {
		return appHookView{}, err
	}
	if g == nil || !g.belongsTo(in) || !g.gateway(a) {
		return appHookView{}, cloud.ErrRowGone
	}
	out := dnsnames.Item{ID: "outbound-mail", Kind: "outbound-mail", Title: "Outgoing mail", State: dnsnames.Waiting, Values: []dnsnames.LabelValue{}, CheckedAt: g.DecidedAt}
	switch g.State {
	case "ASKED":
		out.Message = "Your operator has to allow this server to send mail. Asked on " + g.AskedAt.Format(time.DateOnly) + ". Until then mail waits on the gateway, and after 5 days it is returned."
	case "ALLOWED":
		out.Message = "Your operator allowed direct sending. The gateway is waiting for its firewall rule."
		if !g.pending() && g.Open {
			out.State, out.Message = dnsnames.Ready, "Your operator allowed direct sending."
		}
	case "REFUSED":
		out.State, out.Message = dnsnames.Failed, "Your operator refused direct sending. Choose a relay in Settings."
	}
	if g.Note != "" {
		out.Values = append(out.Values, dnsnames.LabelValue{Label: "Operator's note", Value: g.Note})
	}
	if g.PTRAt == nil || time.Since(*g.PTRAt) >= time.Minute {
		g.PTR = h.mailPTR(ctx, g)
		now := time.Now().UTC()
		g.PTRAt = &now
		_, err := h.mailGrants.SetFieldsOne(ctx, pgdoc.M{"_id": g.ID, "uuid": g.UUID, "publicIp": g.PublicIP}, pgdoc.M{"ptr": g.PTR, "ptrAt": now}, nil)
		if err != nil {
			return appHookView{}, err
		}
	}
	ptr := dnsnames.Item{ID: "ptr", Kind: "ptr", Title: "Reverse name", State: dnsnames.Waiting, CheckedAt: g.PTRAt,
		Values:  []dnsnames.LabelValue{{Label: "Address", Value: g.PublicIP}, {Label: "Reverse name", Value: g.HostName}},
		Message: "Ask your operator to set the reverse name."}
	if g.PTR == nil {
		ptr.Message = "No DNS resolver answered. " + ptr.Message
	} else if len(g.PTR) == 1 && mailDNSName(g.PTR[0]) == mailDNSName(g.HostName) {
		ptr.State, ptr.Message = dnsnames.Ready, "The reverse name matches."
	}
	return appHookView{Todo: []dnsnames.Item{out, ptr}}, nil
}

func (h *Handler) mailPTR(ctx context.Context, g *mailGrant) []string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	name, err := dns.ReverseAddr(g.PublicIP)
	if err != nil {
		return nil
	}
	resolvers, err := h.mailResolvers(ctx, g.ProjectID)
	if err != nil {
		return nil
	}
	answer, err := dnsnames.Lookup(ctx, resolvers, name)
	if err != nil {
		return nil
	}
	return append([]string{}, answer.Pointer...)
}

// MailGrantView shows the requested state separately from the last completed
// firewall write. In particular a refusal may still have Open set.
type MailGrantView struct {
	ID          string     `json:"id"`
	State       string     `json:"state"`
	Wanted      bool       `json:"wanted"`
	Applied     bool       `json:"applied"`
	Open        bool       `json:"open"`
	ProjectID   string     `json:"projectId"`
	ProjectName string     `json:"projectName"`
	ServiceID   string     `json:"serviceId"`
	ServiceName string     `json:"serviceName"`
	AppName     string     `json:"appName"`
	Domain      string     `json:"domain"`
	ServerID    string     `json:"serverId"`
	UUID        string     `json:"uuid"`
	PublicIP    string     `json:"publicIp"`
	MailboxIP   string     `json:"mailboxIp"`
	HostName    string     `json:"hostName"`
	Pointer     []string   `json:"pointer"`
	Note        string     `json:"note"`
	By          string     `json:"by"`
	AskedAt     time.Time  `json:"askedAt"`
	DecidedAt   *time.Time `json:"decidedAt"`
}

func (h *Handler) MailGrants(ctx context.Context) ([]MailGrantView, error) {
	return h.mailGrantViews(ctx, "")
}

func (h *Handler) mailGrantViews(ctx context.Context, id string) ([]MailGrantView, error) {
	out := []MailGrantView{}
	if h.mailGrants == nil {
		return out, nil
	}
	// On a new installation the service and project collections may not exist yet.
	if any, err := h.mailGrants.Exists(ctx, pgdoc.M{}); err != nil || !any {
		return out, err
	}
	rows, err := h.mailGrants.DB().Pool.Query(ctx, `SELECT g.id, g.doc, COALESCE(p.doc->>'name',''), COALESCE(s.doc->>'name','')
		FROM app_mail_grant g LEFT JOIN project p ON p.id=g.doc->>'projectId'
		LEFT JOIN "externalService" s ON s.id=g.doc->>'serviceId'
		WHERE $1='' OR g.id=$1
		ORDER BY (g.doc->>'state'='ASKED' AND (g.doc->>'wanted')::boolean) DESC, (g.doc->>'askedAt')::timestamptz, g.id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var g mailGrant
		var appID, project, service string
		if err := rows.Scan(&appID, &g, &project, &service); err != nil {
			return nil, err
		}
		out = append(out, MailGrantView{ID: appID, State: g.State, Wanted: g.Wanted, Applied: !g.pending(), Open: g.Open,
			ProjectID: g.ProjectID, ProjectName: project, ServiceID: g.ServiceID, ServiceName: service, AppName: g.AppName,
			Domain: g.Domain, ServerID: g.ServerID, UUID: g.UUID, PublicIP: g.PublicIP, MailboxIP: g.MailboxIP, HostName: g.HostName,
			Pointer: append([]string{}, g.PTR...), Note: g.Note, By: g.By, AskedAt: g.AskedAt, DecidedAt: g.DecidedAt})
	}
	return out, rows.Err()
}

// DecideMailGrant stores the decision of ev's actor and ev itself in one transaction: what follows can fail, and the minute
// pass applies a stored decision all the same.
func (h *Handler) DecideMailGrant(ctx context.Context, appID, uuid, state, note string, ev audit.AuditEvent) (*MailGrantView, error) {
	if state != "ALLOWED" && state != "REFUSED" {
		return nil, httpx.BadRequest("Choose ALLOWED or REFUSED.")
	}
	if !utf8.ValidString(note) || utf8.RuneCountInString(note) > 300 || strings.IndexFunc(note, unicode.IsControl) >= 0 {
		return nil, httpx.BadRequest("Use at most 300 characters and no control characters for the note.")
	}
	if appID == "" || h.mailGrants == nil {
		return nil, errNoApp
	}
	// Store first, even if a run owns the app lock or the provider is offline.
	db, stored := h.mailGrants.DB(), false
	if h.audit != nil {
		if err := db.C("auditEvent").Ensure(ctx); err != nil { // in a transaction a missing table is an error
			return nil, err
		}
	}
	err := db.WithTx(ctx, func(tc context.Context) error {
		tx, err := db.Tx(tc)
		if err != nil {
			return err
		}
		var appName, publicIP string
		err = tx.QueryRow(tc, `UPDATE app_mail_grant SET doc=doc || jsonb_build_object(
			'state', $3::text, 'note', $4::text, 'by', $5::text, 'decidedAt', clock_timestamp(),
			'rev', (doc->>'rev')::bigint + CASE WHEN doc->>'state'=$3 THEN 0 ELSE 1 END)
			WHERE id=$1 AND doc->>'uuid'=$2 RETURNING COALESCE(doc->>'appName',''), COALESCE(doc->>'publicIp','')`,
			appID, uuid, state, strings.TrimSpace(note), ev.Actor.ID).Scan(&appName, &publicIP)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		stored = true
		if h.audit == nil {
			return nil
		}
		ev.Action, ev.ResourceType, ev.ResourceID, ev.Outcome = audit.ActionUpdate, "APP_OUTBOUND_MAIL", appID, audit.OutcomeSuccess
		ev.Changes = audit.DiffSnapshots(map[string]any{}, map[string]any{"state": state, "appName": appName, "publicIp": publicIP})
		return h.audit.Log(tc, ev)
	})
	if err != nil {
		return nil, err
	}
	if stored {
		_ = h.applyMailGrant(ctx, appID, 10*time.Second) // the minute pass retries pending writes
	}
	views, err := h.mailGrantViews(ctx, appID)
	if err != nil {
		return nil, err
	}
	if len(views) == 0 {
		return nil, errNoApp
	}
	if !stored || views[0].UUID != uuid {
		return nil, appConflict("The mail gateway has changed. Reload the request.")
	}
	return &views[0], nil
}

func (h *Handler) applyMailGrant(ctx context.Context, appID string, wait time.Duration) error {
	if h.sdnLock == nil {
		return errLocationOff
	}
	ctx, release, held, err := h.appLock(ctx, appID, wait)
	if err != nil || !held {
		return err
	}
	defer release()
	g, err := h.readMailGrant(ctx, appID)
	if err != nil || g == nil || !g.pending() {
		return err
	}
	_, a, in, err := h.appRead(ctx, g.ProjectID, g.RowID)
	if err != nil {
		return err
	}
	if a.ID != appID || in.ServiceID != g.ServiceID || a.Status == "DELETING" || !slices.Contains(apps.Granted(a.App), "mail") {
		return cloud.ErrRowGone
	}
	open := g.allows(a)
	if !g.gateway(a) {
		err = pve.ErrOtherVM
	} else {
		err = h.appWriteRules(ctx, a, in, in.Opened)
		if partial, ok := errors.AsType[*appRuleWriteError](err); ok && slices.Contains(partial.written, "gateway") {
			err = nil // A failed mailbox write does not undo the gateway's decision.
		}
	}
	if err != nil {
		// A missing row or an unreachable node does not prove the gateway gone.
		// Ask about the recorded gateway itself.
		w := appWork{Handler: h, in: *in}
		if e := w.provider(ctx); e != nil {
			return e
		}
		there, e := w.ps.AppVMThere(ctx, pve.AppGuest{ProjectID: g.ProjectID, ServerID: g.ServerID, UUID: g.UUID})
		if e != nil || there {
			return err
		}
		open = false
	}
	// A newer decision may have landed while the firewall was being written.
	_, err = h.mailGrants.SetFieldsOne(ctx, pgdoc.M{"_id": appID, "rev": g.Rev, "uuid": g.UUID},
		pgdoc.M{"doneRev": g.Rev, "doneUuid": g.UUID, "open": open}, nil)
	return err
}

func (h *Handler) settleMailGrants(ctx context.Context) error {
	_, cleanup := h.mailGrants.DB().Pool.Exec(ctx, `DELETE FROM app_mail_grant g WHERE NOT EXISTS (SELECT FROM app_instance i WHERE i.id=g.id)`)
	var all []mailGrant
	if err := h.mailGrants.Find(ctx, pgdoc.M{}, &all); err != nil {
		return errors.Join(cleanup, err)
	}
	errs := []error{cleanup}
	for _, g := range all {
		if g.pending() {
			errs = append(errs, h.applyMailGrant(ctx, g.ID, 0))
		}
	}
	return errors.Join(errs...)
}
