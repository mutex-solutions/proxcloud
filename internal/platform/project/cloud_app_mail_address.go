package project

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const mailHoldNIC = "mail-hold"

// OwnedByMailHold is a pool reservation, not a VM address or a billed allocation.
func (p PublicIP) OwnedByMailHold() bool { return p.NIC == mailHoldNIC }

// mailHold is what makes the row of an address a hold for the mail of the app.
func mailHold(appID string) pgdoc.M {
	return pgdoc.M{"nic": mailHoldNIC, "serverId": "mail:" + appID, "projectId": ""}
}

type mailAddress struct {
	ID         string     `json:"id"`
	AddressID  string     `json:"addressId"`
	ProjectID  string     `json:"projectId"`
	ServiceID  string     `json:"serviceId"`
	AppID      string     `json:"appId"`
	NetworkID  string     `json:"networkId"`
	IP         string     `json:"ip"`
	Domain     string     `json:"domain"`
	Names      []string   `json:"names"`
	Resolvers  []string   `json:"resolvers"`
	CreatedAt  time.Time  `json:"createdAt"`
	HeldSince  *time.Time `json:"heldSince,omitempty"`
	ClearSince *time.Time `json:"clearSince,omitempty"`
	CheckedAt  *time.Time `json:"checkedAt,omitempty"`
	Points     string     `json:"points,omitempty"`
}

// HeldAddressView omits the stored resolver configuration and allocation proof.
type HeldAddressView struct {
	ID          string     `json:"id"`
	IP          string     `json:"ip"`
	NetworkID   string     `json:"networkId"`
	ServiceID   string     `json:"serviceId"`
	ServiceName string     `json:"serviceName"`
	ProjectID   string     `json:"projectId"`
	Domain      string     `json:"domain"`
	Points      string     `json:"points"`
	HeldSince   *time.Time `json:"heldSince"`
	ClearSince  *time.Time `json:"clearSince,omitempty"`
}

func mailDNSName(name string) string { return strings.ToLower(strings.TrimSuffix(name, ".")) }

func (h *Handler) mailResolvers(ctx context.Context, projectID string) ([]string, error) {
	if e := h.DNSNames(); e != nil && e.Resolvers != nil {
		return e.Resolvers(ctx, projectID)
	}
	return h.dnsResolvers(ctx, projectID)
}

// noteMailAddresses runs under appLock before any names are published. Use the
// generation recorded by attach, not a later allocation of the same number.
func (h *Handler) noteMailAddresses(ctx context.Context, a *appRow, projectID, serviceID string) error {
	if h.publicIPs == nil || h.mailAddresses == nil {
		return errors.New("mail address storage unavailable")
	}
	resolvers, err := h.mailResolvers(ctx, projectID)
	if err != nil {
		return err
	}
	var notes []mailAddress
	for _, role := range a.Roles {
		if role.PublicIP == "" {
			continue
		}
		id := serviceID + "/" + a.PublicNetworkID + "/" + role.PublicIP
		i := slices.IndexFunc(role.Addresses, func(p appAddress) bool { return p.ID == id })
		if i < 0 {
			return errors.New("mail address allocation changed")
		}
		notes = append(notes, mailAddress{
			ID: a.ID + "-" + role.Name, AddressID: id, ProjectID: projectID, ServiceID: serviceID, AppID: a.ID,
			NetworkID: a.PublicNetworkID, IP: role.PublicIP, CreatedAt: role.Addresses[i].CreatedAt, Resolvers: resolvers,
			Domain: mailDNSName(strAny(a.Values["domain"])),
			Names:  []string{mailDNSName(strAny(a.Values["mxHost"])), mailDNSName(strAny(a.Values["webHost"]))},
		})
	}
	slices.SortFunc(notes, func(a, b mailAddress) int { return strings.Compare(a.AddressID, b.AddressID) })
	return h.mailAddresses.DB().WithTx(ctx, func(tc context.Context) error {
		// Same lock order as release: allocation first, then its mail note.
		for _, note := range notes {
			var row PublicIP
			found, err := h.publicIPs.col.GetForUpdate(tc, note.AddressID, &row)
			if err != nil {
				return err
			}
			if !found || !row.IsPublic() || row.ProjectID != projectID || !note.matches(row) {
				return errors.New("mail address allocation changed")
			}
		}
		for _, note := range notes {
			var old mailAddress
			found, err := h.mailAddresses.GetForUpdate(tc, note.ID, &old)
			if err != nil {
				return err
			}
			if found && (old.AddressID != note.AddressID || !old.CreatedAt.Equal(note.CreatedAt)) {
				old.ID = fmt.Sprintf("%s-%d", old.ID, time.Now().UnixNano())
				if _, err := h.mailAddresses.InsertOne(tc, old); err != nil {
					return err
				}
			}
			if err := h.mailAddresses.Upsert(tc, note.ID, note); err != nil {
				return err
			}
		}
		return nil
	})
}

func (a mailAddress) matches(row PublicIP) bool {
	return a.AddressID == row.ID && a.ServiceID == row.ServiceID && a.NetworkID == row.NetworkID && a.IP == row.IP &&
		row.CreatedAt != nil && a.CreatedAt.Equal(*row.CreatedAt)
}

// holdMailAddress notes that mail holds the address that is being released, and makes its row a hold unless that is one
// for the old reverse name already (named).
func (h *Handler) holdMailAddress(tc context.Context, row PublicIP, named bool) (bool, error) {
	if h.mailAddresses == nil || !row.IsPublic() || row.CreatedAt == nil {
		return false, nil
	}
	var note mailAddress
	_, found, err := h.mailAddresses.FindOneForUpdate(tc, pgdoc.M{
		"addressId": row.ID, "createdAt": row.CreatedAt.Format(time.RFC3339Nano), "projectId": row.ProjectID, "heldSince": nil,
	}, &note)
	if err != nil || !found {
		return false, err
	}
	if !note.matches(row) {
		return false, errors.New("mail address allocation does not match its note")
	}
	if !named {
		if ok, err := h.publicIPs.col.SetByID(tc, row.ID, mailHold(note.AppID), nil); err != nil {
			return false, err
		} else if !ok {
			return false, errors.New("mail address could not be held")
		}
	}
	ok, err := h.mailAddresses.SetByID(tc, note.ID, pgdoc.M{"heldSince": time.Now().UTC()}, nil)
	if err == nil && !ok {
		err = errors.New("mail address note could not be held")
	}
	return ok, err
}

// mailHoldOf is PublicIPRepo.mailHolds. The note stays locked until the end of the transaction.
func (h *Handler) mailHoldOf(tc context.Context, row PublicIP) (string, error) {
	if h.mailAddresses == nil || row.CreatedAt == nil {
		return "", nil
	}
	var note mailAddress
	_, _, err := h.mailAddresses.FindOneForUpdate(tc, pgdoc.M{
		"addressId": row.ID, "createdAt": row.CreatedAt.Format(time.RFC3339Nano), "heldSince": pgdoc.M{"$ne": nil},
	}, &note)
	return note.AppID, err
}

func heldMailOfProject(serviceID, projectID string) pgdoc.M {
	return pgdoc.M{"serviceId": serviceID, "projectId": projectID, "heldSince": pgdoc.M{"$ne": nil}}
}

func (h *Handler) HeldAddresses(ctx context.Context) ([]HeldAddressView, error) {
	out := []HeldAddressView{}
	if h.mailAddresses == nil {
		return out, nil
	}
	var rows []mailAddress
	if err := h.mailAddresses.Find(ctx, pgdoc.M{"heldSince": pgdoc.M{"$ne": nil}}, &rows, pgdoc.Sort(pgdoc.AscK("heldSince", pgdoc.KTime))); err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, a := range rows {
		if _, seen := names[a.ServiceID]; !seen && h.esSvc != nil {
			// An old hold can outlive its provider; the ID still identifies it.
			names[a.ServiceID] = ""
			if es, err := h.esSvc.Get(ctx, a.ServiceID); err == nil {
				names[a.ServiceID] = es.Name
			}
		}
		out = append(out, HeldAddressView{ID: a.ID, IP: a.IP, NetworkID: a.NetworkID, ServiceID: a.ServiceID, ServiceName: names[a.ServiceID],
			ProjectID: a.ProjectID, Domain: a.Domain, Points: a.Points, HeldSince: a.HeldSince, ClearSince: a.ClearSince})
	}
	return out, nil
}

func (h *Handler) FreeHeldAddress(ctx context.Context, id string) error {
	var a mailAddress
	if h.mailAddresses != nil {
		found, err := h.mailAddresses.Get(ctx, id, &a)
		if err != nil {
			return err
		}
		if found && a.HeldSince != nil {
			freed, err := h.freeMailAddress(ctx, a, nil)
			if err != nil || freed {
				return err
			}
		}
	}
	return httpx.NotFound("Held address not found")
}

// freeMailAddress deletes only the exact held generation. A sweep additionally
// requires the same clear interval and DNS check that justified releasing it.
// The row stays while it is a hold for the old reverse name: Lift ends that.
func (h *Handler) freeMailAddress(ctx context.Context, a mailAddress, checkedAt *time.Time) (bool, error) {
	freed := false
	err := h.mailAddresses.DB().WithTx(ctx, func(tc context.Context) error {
		var ip PublicIP
		allocated, err := h.publicIPs.col.GetForUpdate(tc, a.AddressID, &ip)
		if err != nil {
			return err
		}
		var fresh mailAddress
		found, err := h.mailAddresses.GetForUpdate(tc, a.ID, &fresh)
		if err != nil || !found || fresh.HeldSince == nil || !fresh.HeldSince.Equal(*a.HeldSince) ||
			fresh.AddressID != a.AddressID || !fresh.CreatedAt.Equal(a.CreatedAt) {
			return err
		}
		if checkedAt != nil && (fresh.CheckedAt == nil || !fresh.CheckedAt.Equal(*checkedAt) ||
			fresh.ClearSince == nil || !fresh.ClearSince.Equal(*a.ClearSince)) {
			return nil
		}
		named := ip.NIC == HoldNIC
		if !allocated || !fresh.matches(ip) || ip.ProjectID != "" || !named && (!ip.OwnedByMailHold() || ip.ServerID != "mail:"+fresh.AppID) {
			return errors.New("mail hold allocation no longer matches")
		}
		if !named {
			if ok, err := h.publicIPs.col.DeleteByID(tc, ip.ID); err != nil {
				return err
			} else if !ok {
				return errors.New("mail hold allocation could not be freed")
			}
		}
		freed, err = h.mailAddresses.DeleteByID(tc, a.ID)
		if err == nil && !freed {
			err = errors.New("mail hold note could not be removed")
		}
		return err
	})
	return freed && err == nil, err
}

func (h *Handler) sweepHeldAddresses(ctx context.Context) error {
	if h.mailAddresses == nil || h.publicIPs == nil {
		return nil
	}
	due := pgdoc.M{"heldSince": pgdoc.M{"$ne": nil}, "$or": []pgdoc.M{
		{"checkedAt": nil}, {"checkedAt": pgdoc.M{"$lt": time.Now().UTC().Add(-time.Hour)}},
	}}
	var rows []mailAddress
	if err := h.mailAddresses.Find(ctx, due, &rows, pgdoc.Sort(pgdoc.SortKey{Field: "checkedAt", Kind: pgdoc.KTime, NullsFirst: true}), pgdoc.Limit(5)); err != nil {
		return err
	}
	var errs []error
	for _, a := range rows {
		if err := h.checkHeldAddress(ctx, a, due); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, h.pruneMailAddresses(ctx))...)
}

func (h *Handler) checkHeldAddress(ctx context.Context, a mailAddress, due pgdoc.M) error {
	checked := time.Now().UTC()
	generation := pgdoc.M{"_id": a.ID, "addressId": a.AddressID, "createdAt": a.CreatedAt.Format(time.RFC3339Nano)}
	// An interrupted check must not count as clear. Restore the prior interval
	// only after DNS answers, and only if this claim still owns the result.
	won, err := h.mailAddresses.SetFieldsOne(ctx, pgdoc.M{"$and": []pgdoc.M{generation, due}}, pgdoc.M{"checkedAt": checked}, []string{"clearSince"})
	if err != nil || !won {
		return err
	}
	points := a.whereMailPoints(ctx)
	now := time.Now().UTC()
	if points != "" {
		a.ClearSince = nil
	} else if a.ClearSince == nil {
		a.ClearSince = &now
	}
	generation["checkedAt"] = checked.Format(time.RFC3339Nano)
	won, err = h.mailAddresses.SetFieldsOne(ctx, generation, pgdoc.M{"clearSince": a.ClearSince, "points": points}, nil)
	if err == nil && won && a.ClearSince != nil && now.Sub(*a.ClearSince) >= 24*time.Hour {
		_, err = h.freeMailAddress(ctx, a, &checked)
	}
	return err
}

// pruneMailAddresses forgets a note only when its app and exact allocation have
// both gone. It never touches a hold, even after project teardown.
func (h *Handler) pruneMailAddresses(ctx context.Context) error {
	if err := h.publicIPs.col.Ensure(ctx); err != nil {
		return err
	}
	return h.mailAddresses.DB().WithTx(ctx, func(tc context.Context) error {
		tx, err := h.mailAddresses.DB().Tx(tc)
		if err != nil {
			return err
		}
		_, err = tx.Exec(tc, `DELETE FROM app_mail_address m WHERE m.doc->>'heldSince' IS NULL
			AND NOT EXISTS (SELECT 1 FROM app_instance a WHERE a.id = m.doc->>'appId')
			AND NOT EXISTS (SELECT 1 FROM "pvePublicIp" p WHERE p.id = m.doc->>'addressId' AND p.doc->>'createdAt' = m.doc->>'createdAt')`)
		return err
	})
}

func resolveMail(ctx context.Context, resolvers []string, name, typ string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return dnsnames.Resolve(ctx, resolvers, name, typ)
}

func mxTargets(mx []string) []string {
	var names []string
	for _, record := range mx {
		_, host, _ := strings.Cut(record, " ")
		if name := mailDNSName(host); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

func (a mailAddress) whereMailPoints(ctx context.Context) string {
	mx, err := resolveMail(ctx, a.Resolvers, a.Domain, "MX")
	if err != nil {
		return "no answer"
	}
	seen := map[string]bool{}
	for _, name := range slices.Concat(a.Names, mxTargets(mx)) {
		if seen[name] {
			continue
		}
		seen[name] = true
		ips, err := resolveMail(ctx, a.Resolvers, name, "A")
		if slices.Contains(ips, a.IP) {
			return name + " leads here"
		}
		if err != nil {
			return "no answer"
		}
	}
	return ""
}

// The gateway note registered before the name check identifies the app. A note
// for an earlier allocation of this IP cannot prove who owns a DNS record now.
func (h *Handler) mailDNSOwner(ctx context.Context, projectID, domain, ip string) (string, error) {
	if ip == "" || h.mailAddresses == nil || h.publicIPs == nil {
		return "", nil
	}
	var notes []mailAddress
	if err := h.mailAddresses.Find(ctx, pgdoc.M{"projectId": projectID, "domain": domain, "ip": ip, "heldSince": nil}, &notes); err != nil {
		return "", err
	}
	owner := ""
	for _, a := range notes {
		if a.ID != a.AppID+"-gateway" {
			continue
		}
		var row PublicIP
		found, err := h.publicIPs.col.Get(ctx, a.AddressID, &row)
		if err != nil {
			return "", err
		}
		if found && row.IsPublic() && row.ProjectID == projectID && a.matches(row) {
			if owner != "" {
				return "", nil
			}
			owner = "app/" + a.AppID
		}
	}
	return owner, nil
}

func (h *Handler) mailNameProblems(ctx context.Context, projectID, domain, mxHost, webHost string, ours map[string]string) ([]apps.Problem, error) {
	domain, mxHost, webHost = mailDNSName(domain), mailDNSName(mxHost), mailDNSName(webHost)
	unavailable := func() error {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Mail DNS records could not be checked. Try again.")
	}
	resolvers, err := h.mailResolvers(ctx, projectID)
	if err != nil {
		return nil, unavailable()
	}
	mx, err := resolveMail(ctx, resolvers, domain, "MX")
	if err != nil {
		return nil, unavailable()
	}
	targets := mxTargets(mx)
	var problems []apps.Problem
	for _, field := range []struct{ key, host, role string }{{"mxHost", mxHost, "gateway"}, {"webHost", webHost, "mailbox"}} {
		if !slices.Contains(targets, field.host) {
			continue
		}
		ips, err := resolveMail(ctx, resolvers, field.host, "A")
		if err != nil {
			return nil, unavailable()
		}
		if slices.ContainsFunc(ips, func(ip string) bool { return ip != ours[field.role] }) {
			label := "gateway"
			if field.key == "webHost" {
				label = "webmail"
			}
			problems = append(problems, apps.Problem{Field: field.key, Message: fmt.Sprintf(
				"Mail for %s goes to %s today. Choose another name for the %s under Advanced", domain, field.host, label)})
		}
	}
	if slices.ContainsFunc(problems, func(p apps.Problem) bool { return p.Field == "mxHost" }) {
		return problems, nil
	}
	owner, err := h.mailDNSOwner(ctx, projectID, domain, ours["gateway"])
	if err != nil {
		return nil, unavailable()
	}
	foreign, err := h.DNSNames().ForeignRecordsAt(ctx, projectID, owner, mxHost)
	if err != nil {
		return nil, unavailable()
	}
	if foreign {
		problems = append(problems, apps.Problem{Field: "mxHost", Message: fmt.Sprintf("A DNS record already exists at %s. Choose another name for the gateway under Advanced", mxHost)})
	}
	return problems, nil
}
