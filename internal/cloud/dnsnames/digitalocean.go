package dnsnames

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	digitalOceanAPI = "https://api.digitalocean.com"
	digitalOceanTTL = 60
)

type digitalOcean struct{ endpoint, token string }

type oceanRecord struct {
	ID               int64
	Name, Type, Data string
}

type oceanRecordReply struct {
	Record oceanRecord `json:"domain_record"`
}

func (d digitalOcean) request(ctx context.Context, method, path string, in any) (providerReply, error) {
	return providerRequest(ctx, method, d.endpoint+"/v2/domains"+path, map[string]string{"Authorization": "Bearer " + d.token}, in)
}

// Domain and record lists share the same pagination. Use next only as a flag:
// never send a token to an address supplied in a response.
func (d digitalOcean) list(ctx context.Context, path, fqdn string) ([]oceanRecord, error) {
	q := url.Values{"per_page": {"50"}}
	if fqdn != "" {
		q.Set("type", "TXT")
		q.Set("name", fqdn)
	}
	var all []oceanRecord
	var total int
	for page := 1; page <= 40; page++ {
		q.Set("page", strconv.Itoa(page))
		reply, err := d.request(ctx, http.MethodGet, path+"?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		var res struct {
			Domains []oceanRecord // only name is needed
			Records []oceanRecord `json:"domain_records"`
			Meta    struct{ Total *int }
			Links   struct{ Pages struct{ Next string } }
		}
		if reply.status != http.StatusOK || json.Unmarshal(reply.body, &res) != nil || res.Meta.Total == nil {
			return nil, ErrUnavailable
		}
		items := res.Domains
		if fqdn != "" {
			items = res.Records
		}
		if items == nil || page > 1 && total != *res.Meta.Total {
			return nil, ErrUnavailable
		}
		total = *res.Meta.Total
		all = append(all, items...)
		if res.Links.Pages.Next == "" {
			if len(all) != total {
				return nil, ErrUnavailable
			}
			return all, nil
		}
		if len(items) == 0 || len(all) >= total {
			return nil, ErrUnavailable
		}
	}
	return nil, errTooMany
}

func (d digitalOcean) Zones(ctx context.Context) ([]Zone, error) {
	domains, err := d.list(ctx, "", "")
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(domains))
	zones := make([]Zone, len(domains))
	for i, domain := range domains {
		name, err := cleanName(domain.Name)
		if err != nil || strings.HasPrefix(name, "*.") || seen[name] {
			return nil, ErrUnavailable
		}
		seen[name] = true
		// DigitalOcean uses the same delegation for every domain. The order
		// checks it against public DNS before selecting this token.
		zones[i] = Zone{Name: name, ZoneID: name, Active: true,
			NameServers: []string{"ns1.digitalocean.com", "ns2.digitalocean.com", "ns3.digitalocean.com"}}
	}
	return zones, nil
}

func (r oceanRecord) matches(relative, value string) bool {
	return r.Type == "TXT" && strings.EqualFold(r.Name, relative) && r.Data == value
}

// DigitalOcean filters by fully qualified name but stores a relative name.
// Recheck the name, type and exact data even for an immediate undo: a user
// can change a record without changing its id.
func (d digitalOcean) txt(ctx context.Context, zone, name, value string) (relative string, ids []string, err error) {
	fqdn, err := cleanName(name)
	if err != nil || !strings.HasPrefix(fqdn, challenge) || !recordName.MatchString(zone) {
		return "", nil, &refusal{status: http.StatusBadRequest}
	}
	relative, ok := strings.CutSuffix(fqdn, "."+zone)
	if fqdn == zone {
		relative = "@"
	} else if !ok {
		return "", nil, &refusal{status: http.StatusBadRequest}
	}
	records, err := d.list(ctx, "/"+zone+"/records", fqdn)
	if err != nil {
		return "", nil, err
	}
	seen := make(map[int64]bool, len(records))
	for _, r := range records {
		if r.ID <= 0 || seen[r.ID] || r.Name == "" || r.Type == "" {
			return "", nil, ErrUnavailable
		}
		seen[r.ID] = true
		if r.matches(relative, value) {
			ids = append(ids, strconv.FormatInt(r.ID, 10))
		}
	}
	return relative, ids, nil
}

func (d digitalOcean) AddTXT(ctx context.Context, zone, name, value string) (string, error) {
	relative, ids, err := d.txt(ctx, zone, name, value)
	if err != nil {
		return "", err
	}
	if len(ids) > 0 {
		return ids[0], nil
	}
	reply, err := d.request(ctx, http.MethodPost, "/"+zone+"/records", map[string]any{
		"name": relative, "type": "TXT", "data": value, "ttl": digitalOceanTTL,
		// The TXT schema requires these CAA fields but permits null for both.
		"flags": nil, "tag": nil,
	})
	if err != nil {
		return "", err
	}
	var res oceanRecordReply
	if reply.status != http.StatusCreated || json.Unmarshal(reply.body, &res) != nil || res.Record.ID <= 0 || !res.Record.matches(relative, value) {
		return "", ErrUnavailable
	}
	return strconv.FormatInt(res.Record.ID, 10), nil
}

func (d digitalOcean) RemoveTXT(ctx context.Context, zone, name, value, id string) (bool, error) {
	relative, ids, err := d.txt(ctx, zone, name, value)
	if err != nil {
		return false, err
	}
	found := false
	for _, match := range ids {
		if id != "" && match != id {
			continue
		}
		// Records can change in place. Check each id just before DELETE;
		// DigitalOcean cannot guard against edits between these two calls.
		path := "/" + zone + "/records/" + match
		reply, err := d.request(ctx, http.MethodGet, path, nil)
		if reply.status == http.StatusNotFound {
			continue
		}
		if err != nil {
			return found, err
		}
		var res oceanRecordReply
		if reply.status != http.StatusOK || json.Unmarshal(reply.body, &res) != nil || strconv.FormatInt(res.Record.ID, 10) != match {
			return found, ErrUnavailable
		}
		if !res.Record.matches(relative, value) {
			continue
		}
		reply, err = d.request(ctx, http.MethodDelete, path, nil)
		if reply.status == http.StatusNotFound {
			continue
		}
		if err != nil {
			return true, err
		}
		if reply.status != http.StatusNoContent {
			return true, ErrUnavailable
		}
		found = true
	}
	if id != "" && !found {
		// An immediate probe undo must prove deletion. Keep it for the sweep.
		return false, ErrUnavailable
	}
	return found, nil
}
