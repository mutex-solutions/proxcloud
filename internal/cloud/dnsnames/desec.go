package dnsnames

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
)

const desecAPI = "https://desec.io/api/v1"

// deSEC stores all values of a name and type in one RRset. setDriver
// serializes our writers, but not edits made directly at deSEC.
type desec struct{ endpoint, token string }

type desecDomain struct {
	Name       string    `json:"name"`
	MinimumTTL *int      `json:"minimum_ttl"`
	Published  time.Time `json:"published"`
	Status     struct {
		Delegation string `json:"nameserver_status"`
	} `json:"status"`
}

type desecRRset struct {
	Subname string   `json:"subname"`
	Type    string   `json:"type"`
	TTL     int      `json:"ttl"`
	Records []string `json:"records"`
}

func (d desec) do(ctx context.Context, method, path string, in, out any) (providerReply, error) {
	reply, err := providerRequest(ctx, method, d.endpoint+path, map[string]string{"Authorization": "Token " + d.token}, in)
	var no *refusal
	if errors.As(err, &no) {
		no.provider = "deSEC"
		no.recordDenied = method != http.MethodGet && no.status == http.StatusForbidden
	} else if err == nil && out != nil && json.Unmarshal(reply.body, out) != nil {
		err = ErrUnavailable
	}
	return reply, err
}

var desecNext = regexp.MustCompile(`<([^>]*)>;\s*rel="next"`)

func (d desec) Zones(ctx context.Context) ([]Zone, error) {
	var zones []Zone
	cursor := ""
	for range 40 {
		var list []desecDomain
		reply, err := d.do(ctx, http.MethodGet, "/domains/?cursor="+url.QueryEscape(cursor), nil, &list)
		if err != nil {
			return nil, err
		}
		if list == nil {
			return nil, ErrUnavailable
		}
		for _, dom := range list {
			if dom.Name == "" {
				return nil, ErrUnavailable
			}
			delegation := dom.Status.Delegation
			zones = append(zones, Zone{
				Name: dom.Name, ZoneID: dom.Name,
				Active: !dom.Published.IsZero() && delegation != "other_provider" && delegation != "not_delegated",
				// status.nameservers describes the parent, not deSEC. Compare public
				// delegation against deSEC's standard and alternate names instead.
				NameServers: []string{"ns1.desec.io", "ns2.desec.org", "ns.desec.ch", "ns.desec.cz", "ns.desec.li"},
			})
		}
		next := desecNext.FindStringSubmatch(reply.link)
		if next == nil {
			return zones, nil
		}
		// Reuse only the opaque cursor, never the URL or host from the header.
		u, err := url.Parse(next[1])
		if err != nil {
			return nil, ErrUnavailable
		}
		nextCursor := u.Query().Get("cursor")
		if nextCursor == "" || nextCursor == cursor {
			return nil, ErrUnavailable
		}
		cursor = nextCursor
	}
	return nil, errTooMany
}

func (d desec) AddTXT(ctx context.Context, zoneID, name, value string) (string, error) {
	_, err := d.changeTXT(ctx, zoneID, name, value, true)
	return "", err
}

func (d desec) RemoveTXT(ctx context.Context, zoneID, name, value, _ string) (bool, error) {
	return d.changeTXT(ctx, zoneID, name, value, false)
}

func (d desec) hasTXT(ctx context.Context, zoneID, name, value string) (bool, error) {
	p, err := desecPath(zoneID, name)
	if err != nil {
		return false, err
	}
	set, err := d.rrset(ctx, p)
	return slices.Contains(set.Records, powerdns.Content("TXT", value)), err
}

func (d desec) changeTXT(ctx context.Context, zoneID, name, value string, add bool) (bool, error) {
	p, err := desecPath(zoneID, name)
	if err != nil {
		return false, err
	}
	set, err := d.rrset(ctx, p)
	if err != nil {
		return false, err
	}
	// Keep foreign entries in their original presentation format. In
	// particular, two TXT chunks are not the single chunk we write.
	record := powerdns.Content("TXT", value)
	i := slices.Index(set.Records, record)
	if (i >= 0) == add {
		return i >= 0, nil
	}
	if set.Records == nil {
		// POST will refuse rather than replace a set created since the read.
		set.Subname, set.Type, set.Records = p.subname, "TXT", []string{record}
		_, err = d.do(ctx, http.MethodPost, p.domain+"rrsets/", set, nil)
	} else {
		if add {
			set.Records = append(set.Records, record)
		} else {
			set.Records = slices.Delete(set.Records, i, i+1)
		}
		// PATCH changes only the records, leaving TTL untouched. An empty
		// records array deletes the set.
		_, err = d.do(ctx, http.MethodPatch, p.rrset(), map[string][]string{"records": set.Records}, nil)
	}
	return err == nil, err
}

type desecRRPath struct{ domain, subname string }

func (p desecRRPath) rrset() string {
	sub := p.subname
	if sub == "" {
		sub = "@"
	}
	return p.domain + "rrsets/" + url.PathEscape(sub) + "/TXT/"
}

func desecPath(zoneID, name string) (desecRRPath, error) {
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	p := desecRRPath{domain: "/domains/" + url.PathEscape(zoneID) + "/"}
	if name == zoneID {
		return p, nil
	}
	if sub, ok := strings.CutSuffix(name, "."+zoneID); ok {
		p.subname = sub
		return p, nil
	}
	return desecRRPath{}, ErrUnavailable
}

func (d desec) rrset(ctx context.Context, p desecRRPath) (desecRRset, error) {
	var set desecRRset
	_, err := d.do(ctx, http.MethodGet, p.rrset(), nil, &set)
	var no *refusal
	if errors.As(err, &no) && no.status == http.StatusNotFound {
		// An inaccessible domain also yields 404. Only treat the set as
		// absent if the credential can still see the domain.
		var dom desecDomain
		_, err = d.do(ctx, http.MethodGet, p.domain, nil, &dom)
		if err != nil {
			return desecRRset{}, err
		}
		if dom.MinimumTTL == nil || *dom.MinimumTTL < 0 || *dom.MinimumTTL > 86400 {
			return desecRRset{}, ErrUnavailable
		}
		return desecRRset{TTL: *dom.MinimumTTL}, nil
	}
	if err == nil && (set.Subname != p.subname || set.Type != "TXT" || len(set.Records) == 0) {
		err = ErrUnavailable
	}
	return set, err
}
