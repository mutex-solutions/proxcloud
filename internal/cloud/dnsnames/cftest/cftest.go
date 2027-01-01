// Package cftest is as much of Cloudflare's API as the portal uses, for tests: zones, DNS records, and changes of several records that
// are done whole or not at all. Paths, fields, the order of a batch and its limits are those of Cloudflare's documentation
// (developers.cloudflare.com/api, "DNS records" and "Batch record changes"). It never talks to Cloudflare.
package cftest

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"golang.org/x/net/idna"
)

// Record is a DNS record as the API answers it.
type Record struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Name     string         `json:"name"`
	Content  string         `json:"content"`
	TTL      int            `json:"ttl"`
	Proxied  bool           `json:"proxied"`
	Priority *int           `json:"priority,omitempty"`
	Data     map[string]any `json:"data,omitempty"`
	Comment  string         `json:"comment,omitempty"`
}

// Zone is a domain in the account. Name is in Punycode here, as requests have it. Answers have names in Unicode.
type Zone struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	NameServers []string `json:"name_servers"`
}

// Server is the fake API. Change its fields with Set.
type Server struct {
	*httptest.Server
	mu      sync.Mutex
	Zones   []Zone
	Records map[string][]Record // by zone id
	Tokens  map[string]Token
	Down    bool          // every request is answered 503
	Fault   *Fault        // every request is refused with it; without a code in no words of the API
	Lose    bool          // a write is done and its answer never comes
	Short   bool          // a list leaves the last item out, and its total does not
	OnBatch func(*Server) // runs before a batch is done
	OnList  func(*Server) // runs before records are listed
	// OnRecord runs before a single record is added.
	OnRecord func()
	Calls    []string // method and path
	next     int
}

// Token is what a token may do.
type Token struct {
	Zones    []string // zone ids
	ReadOnly bool
}

// New starts the server with zone z1, example.org.
func New(t testing.TB) *Server {
	s := &Server{Zones: []Zone{{"z1", "example.org", "active", []string{"ada.ns.example.com", "bob.ns.example.com"}}},
		Records: map[string][]Record{}, Tokens: map[string]Token{}}
	r := chi.NewRouter()
	r.Get("/zones", s.handle(func(tok Token, r *http.Request) (any, *info, *Fault) {
		var seen []Zone
		for _, z := range s.Zones {
			if slices.Contains(tok.Zones, z.ID) {
				z.Name = unicode(z.Name)
				seen = append(seen, z)
			}
		}
		out, in := page(r, seen, 50)
		if s.Short && in.Page == in.TotalPages && len(out) > 0 {
			out = out[:len(out)-1]
		}
		return out, in, nil
	}))
	r.Route("/zones/{zone}/dns_records", func(r chi.Router) {
		r.Get("/", s.records(false, func(zone string, r *http.Request) (any, *info, *Fault) {
			if s.OnList != nil {
				s.OnList(s)
			}
			q := r.URL.Query()
			recs := []Record{}
			for _, rec := range s.Records[zone] {
				if (q.Get("name") == "" || rec.Name == q.Get("name")) && (q.Get("type") == "" || rec.Type == q.Get("type")) {
					recs = append(recs, rec)
				}
			}
			out, in := page(r, recs, 5000000)
			for i := range out {
				out[i].Name = unicode(out[i].Name)
			}
			if s.Short && len(out) > 0 {
				out = out[:len(out)-1]
			}
			return out, in, nil
		}))
		r.Post("/", s.records(true, func(zone string, r *http.Request) (any, *info, *Fault) {
			if s.OnRecord != nil {
				s.OnRecord()
			}
			var rec Record
			if json.NewDecoder(r.Body).Decode(&rec) != nil {
				return nil, nil, &Fault{400, 9207}
			}
			added, f := s.add(zone, rec)
			added.Name = unicode(added.Name)
			if s.Lose && f == nil {
				panic(http.ErrAbortHandler)
			}
			return added, nil, f
		}))
		r.Delete("/{id}", s.records(true, func(zone string, r *http.Request) (any, *info, *Fault) {
			id := chi.URLParam(r, "id")
			return map[string]string{"id": id}, nil, s.remove(zone, id)
		}))
		r.Post("/batch", s.records(true, s.batch))
	})
	s.Server = httptest.NewServer(r)
	t.Cleanup(s.Close)
	return s
}

func unicode(name string) string {
	if u, err := idna.ToUnicode(name); err == nil {
		return u
	}
	return name
}

// Set changes the server between requests.
func (s *Server) Set(f func(*Server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// Dump is every record of a zone in a line: id, name, type, TTL, content, "proxied", comment.
func (s *Server) Dump(zone string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.Records[zone] {
		line := fmt.Sprintf("%s %s %s %d %s", r.ID, r.Name, r.Type, r.TTL, r.Content)
		if r.Proxied {
			line += " proxied"
		}
		if r.Comment != "" {
			line += " #" + r.Comment
		}
		out = append(out, line)
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// Fault is a refusal.
type Fault struct{ Status, Code int }

type info struct {
	Count      int `json:"count"`
	Page       int `json:"page"`
	PerPage    int `json:"per_page"`
	TotalCount int `json:"total_count"`
	TotalPages int `json:"total_pages"`
}

func page[T any](r *http.Request, all []T, most int) ([]T, *info) {
	n := func(key string, def int) int {
		v, _ := strconv.Atoi(r.URL.Query().Get(key))
		return cmp.Or(v, def)
	}
	at, per := n("page", 1), min(n("per_page", 20), most)
	from, to := min((at-1)*per, len(all)), min(at*per, len(all))
	out := append([]T{}, all[from:to]...)
	return out, &info{Count: len(out), Page: at, PerPage: per, TotalCount: len(all), TotalPages: (len(all) + per - 1) / per}
}

func (s *Server) handle(f func(Token, *http.Request) (any, *info, *Fault)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.Calls = append(s.Calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if s.Down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if s.Fault != nil && s.Fault.Code == 0 {
			w.WriteHeader(s.Fault.Status)
			_, _ = w.Write([]byte("<html>"))
			return
		}
		tok, ok := s.Tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		var result any
		var in *info
		no := &Fault{403, 9109}
		if s.Fault != nil {
			no = s.Fault
		} else if ok {
			result, in, no = f(tok, r)
		}
		answer := map[string]any{"success": no == nil, "errors": []any{}, "messages": []any{}, "result": result}
		if no != nil {
			w.WriteHeader(no.Status)
			answer["result"], answer["errors"] = nil, []any{map[string]any{"code": no.Code, "message": "raw text of the provider"}}
		} else if in != nil {
			answer["result_info"] = in
		}
		_ = json.NewEncoder(w).Encode(answer)
	}
}

func (s *Server) records(write bool, f func(zone string, r *http.Request) (any, *info, *Fault)) http.HandlerFunc {
	return s.handle(func(tok Token, r *http.Request) (any, *info, *Fault) {
		zone := chi.URLParam(r, "zone")
		if !slices.Contains(tok.Zones, zone) || write && tok.ReadOnly {
			return nil, nil, &Fault{403, 10000}
		}
		return f(zone, r)
	})
}

// batch does deletes, patches and posts in this order, all or none.
func (s *Server) batch(zone string, r *http.Request) (any, *info, *Fault) {
	if s.OnBatch != nil {
		s.OnBatch(s)
	}
	var in struct {
		Deletes []struct{ ID string }
		Patches []struct {
			ID  string
			TTL *int
		}
		Puts  []any
		Posts []Record
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Puts) > 0 || len(in.Deletes) > 200 || len(in.Posts) > 200 {
		return nil, nil, &Fault{400, 9207}
	}
	before := slices.Clone(s.Records[zone])
	undo := func(f *Fault) (any, *info, *Fault) { s.Records[zone] = before; return nil, nil, f }
	for _, d := range in.Deletes {
		if f := s.remove(zone, d.ID); f != nil {
			return undo(f)
		}
	}
	for _, p := range in.Patches {
		i := slices.IndexFunc(s.Records[zone], func(r Record) bool { return r.ID == p.ID })
		if i < 0 {
			return undo(&Fault{404, 81044})
		}
		s.Records[zone] = slices.Clone(s.Records[zone])
		if s.Records[zone][i].TTL = *p.TTL; !ttl(s.Records[zone][i]) {
			return undo(&Fault{400, 9021})
		}
	}
	added := []Record{}
	for _, p := range in.Posts {
		rec, f := s.add(zone, p)
		if f != nil {
			return undo(f)
		}
		rec.Name = unicode(rec.Name)
		added = append(added, rec)
	}
	if s.Lose {
		panic(http.ErrAbortHandler)
	}
	return map[string]any{"deletes": in.Deletes, "patches": in.Patches, "posts": added}, nil, nil
}

func ttl(r Record) bool { return r.TTL == 1 || !r.Proxied && r.TTL >= 60 && r.TTL <= 86400 }

func (s *Server) remove(zone, id string) *Fault {
	was := len(s.Records[zone])
	s.Records[zone] = slices.DeleteFunc(slices.Clone(s.Records[zone]), func(r Record) bool { return r.ID == id })
	if len(s.Records[zone]) == was {
		return &Fault{404, 81044}
	}
	return nil
}

func (s *Server) add(zone string, r Record) (Record, *Fault) {
	domain := s.Zones[slices.IndexFunc(s.Zones, func(z Zone) bool { return z.ID == zone })].Name
	r.TTL = cmp.Or(r.TTL, 1)
	switch {
	case r.Name != domain && !strings.HasSuffix(r.Name, "."+domain):
		return r, &Fault{400, 9000}
	case !ttl(r):
		return r, &Fault{400, 9021}
	case r.Proxied && !slices.Contains([]string{"A", "AAAA", "CNAME"}, r.Type):
		return r, &Fault{400, 9004}
	case r.Type == "MX" && r.Priority == nil:
		return r, &Fault{400, 9100}
	case r.Type == "SRV":
		if r.Data["target"] == nil {
			return r, &Fault{400, 9101}
		}
		r.Content = fmt.Sprintf("%v %v %v %v", r.Data["priority"], r.Data["weight"], r.Data["port"], r.Data["target"])
	case r.Type == "CAA":
		if r.Data["tag"] == nil {
			return r, &Fault{400, 9101}
		}
		r.Content = fmt.Sprintf(`%v %v "%v"`, r.Data["flags"], r.Data["tag"], r.Data["value"])
	case r.Type == "TXT" && !strings.HasPrefix(r.Content, `"`):
		return r, &Fault{400, 9005}
	case r.Type == "MX" && r.Content == "." && *r.Priority == 0:
		// A null MX keeps its root target on Cloudflare's wire.
	case r.Content == "" || strings.HasSuffix(r.Content, "."):
		return r, &Fault{400, 9005}
	}
	for _, o := range s.Records[zone] {
		if o.Name == r.Name && (o.Type == "CNAME") != (r.Type == "CNAME") {
			return r, &Fault{400, 81054}
		}
		if o.Name == r.Name && o.Type == r.Type && o.Content == r.Content && (o.Priority == nil || *o.Priority == *r.Priority) {
			return r, &Fault{400, 81058}
		}
	}
	s.next++
	r.ID = fmt.Sprintf("new%d", s.next)
	s.Records[zone] = append(slices.Clone(s.Records[zone]), r)
	return r, nil
}
