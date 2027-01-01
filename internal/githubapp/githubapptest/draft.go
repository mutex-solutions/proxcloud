// Package githubapptest serves the GitHub endpoints used to publish a draft.
// A local bare Git repository supplies the objects and their real IDs.
package githubapptest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	Installation = 17
	Repository   = 77
	FullName     = "org/example"
	Linker       = 55
)

type File struct{ Mode, Content string }

type Server struct {
	t   testing.TB
	mu  sync.Mutex
	Dir string

	Base    string
	Refs    map[string]string
	Commits map[string]bool
	Pulls   []map[string]any
	Calls   []string
	Writes  int                                           // write tokens requested, including rejected ones
	Cut     int                                           // lose the answer to the nth request, after serving it
	Before  func(http.ResponseWriter, *http.Request) bool // true if handled
}

func New(t testing.TB, files map[string]File) *Server {
	s := &Server{t: t, Dir: t.TempDir(), Commits: map[string]bool{}}
	s.git("", "init", "-q", "--bare", "--object-format=sha1")
	for path, file := range files {
		id := s.git(file.Content, "hash-object", "-w", "--stdin")
		s.git("", "update-index", "--add", "--cacheinfo", file.Mode, id, path)
	}
	tree := s.git("", "write-tree")
	s.Base = s.git("tree "+tree+"\nauthor Test <test@example.org> 1700000000 +0000\ncommitter Test <test@example.org> 1700000000 +0000\n\nbase\n", "hash-object", "-t", "commit", "-w", "--stdin")
	s.Refs = map[string]string{"main": s.Base}
	return s
}

func (s *Server) git(input string, args ...string) string {
	s.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = s.Dir
	cmd.Env = []string{"HOME=" + s.Dir, "GIT_CONFIG_NOSYSTEM=1"}
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		s.t.Fatalf("git %s: %v", args[0], err)
	}
	if args[0] == "cat-file" || args[0] == "ls-tree" {
		return string(out)
	}
	return strings.TrimSpace(string(out))
}

func (s *Server) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Calls = append(s.Calls, r.Method+" "+r.URL.Path)
	w := httptest.NewRecorder()
	if s.Before == nil || !s.Before(w, r) {
		s.serve(w, r)
	}
	if len(s.Calls) == s.Cut {
		return nil, io.ErrUnexpectedEOF
	}
	return w.Result(), nil
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	decode := func(v any) {
		if err := json.Unmarshal(body, v); err != nil {
			s.t.Fatalf("%s: %v", r.URL.Path, err)
		}
	}
	reply := func(v any) {
		if r.Method == "POST" {
			w.WriteHeader(201)
		}
		json.NewEncoder(w).Encode(v)
	}
	if r.URL.Host != "api.github.com" {
		s.t.Fatal("request outside the GitHub API")
	}
	if r.URL.Path == "/app/installations/17/access_tokens" && r.Method == "POST" {
		token := "read-token"
		switch string(body) {
		case `{"permissions":{"contents":"read"},"repository_ids":[77]}`:
		case `{"permissions":{"contents":"write","pull_requests":"write"},"repository_ids":[77]}`:
			s.Writes++
			token = "write-token"
		default:
			s.t.Fatal("unexpected installation token scope")
		}
		var grant map[string]any
		decode(&grant)
		grant["token"], grant["expires_at"] = token, time.Now().Add(time.Hour)
		grant["repositories"] = []map[string]any{{"id": Repository, "full_name": FullName}}
		reply(grant)
		return
	}
	const repo = "/repos/" + FullName
	path := strings.TrimPrefix(r.URL.Path, repo)
	token := "read-token"
	if r.Method == "POST" || path == "/pulls" {
		token = "write-token"
	}
	if r.Header.Get("Authorization") != "Bearer "+token {
		s.t.Fatalf("wrong grant for %s", path)
	}
	ref := func(branch, sha string) {
		reply(map[string]any{"ref": "refs/heads/" + branch, "object": map[string]string{"type": "commit", "sha": sha}})
	}
	switch {
	case r.Method == "GET" && path == "/user/55":
		reply(map[string]any{"id": Linker, "login": "member"})
	case !strings.HasPrefix(r.URL.Path, repo+"/"):
		s.t.Fatal("wrong repository")
	case r.Method == "GET" && path == "/collaborators/member/permission":
		reply(map[string]any{"permission": "write", "user": map[string]int{"id": Linker}})
	case r.Method == "GET" && strings.HasPrefix(path, "/git/ref/heads/"):
		branch := strings.TrimPrefix(path, "/git/ref/heads/")
		if sha := s.Refs[branch]; sha != "" {
			ref(branch, sha)
		} else {
			w.WriteHeader(404)
		}
	case r.Method == "GET" && path == "/git/commits/"+s.Base:
		reply(map[string]any{"sha": s.Base, "tree": map[string]string{"sha": s.git("", "rev-parse", s.Base+"^{tree}")}})
	case r.Method == "GET" && strings.HasPrefix(path, "/git/trees/"):
		if r.URL.RawQuery != "" {
			s.t.Fatal("expected a non-recursive tree")
		}
		sha := strings.TrimPrefix(path, "/git/trees/")
		tree := []map[string]string{}
		for row := range strings.SplitSeq(s.git("", "ls-tree", "-z", sha), "\x00") {
			if metadata, name, ok := strings.Cut(row, "\t"); ok {
				fields := strings.Fields(metadata)
				tree = append(tree, map[string]string{"path": name, "mode": fields[0], "type": fields[1], "sha": fields[2]})
			}
		}
		reply(map[string]any{"sha": sha, "truncated": false, "tree": tree})
	case r.Method == "GET" && strings.HasPrefix(path, "/git/blobs/"):
		if r.Header.Get("Accept") != "application/vnd.github.raw+json" {
			s.t.Fatal("expected raw blob request")
		}
		io.WriteString(w, s.git("", "cat-file", "blob", strings.TrimPrefix(path, "/git/blobs/")))
	case r.Method == "POST" && path == "/git/blobs":
		var b struct{ Encoding, Content string }
		decode(&b)
		data, err := base64.StdEncoding.DecodeString(b.Content)
		if err != nil || b.Encoding != "base64" {
			s.t.Fatal("bad blob encoding")
		}
		reply(map[string]string{"sha": s.git(string(data), "hash-object", "-w", "--stdin")})
	case r.Method == "POST" && path == "/git/trees":
		var b struct {
			Base string `json:"base_tree"`
			Tree []struct {
				Mode, Type, Path string
				SHA              json.RawMessage
			}
		}
		decode(&b)
		s.git("", "read-tree", b.Base)
		for _, entry := range b.Tree {
			if entry.Type != "blob" {
				s.t.Fatal("expected blob")
			}
			if string(entry.SHA) == "null" {
				s.git("0 "+strings.Repeat("0", 40)+"\t"+entry.Path+"\x00", "update-index", "-z", "--index-info")
			} else {
				var id string
				if json.Unmarshal(entry.SHA, &id) != nil {
					s.t.Fatal("missing tree entry id")
				}
				s.git("", "update-index", "--add", "--cacheinfo", entry.Mode, id, entry.Path)
			}
		}
		reply(map[string]string{"sha": s.git("", "write-tree")})
	case r.Method == "POST" && path == "/git/commits":
		var b struct {
			Tree, Message     string
			Parents           []string
			Author, Committer struct {
				Name, Email string
				Date        time.Time
			}
		}
		decode(&b)
		if len(b.Parents) != 1 || b.Parents[0] != s.Base || b.Author != b.Committer || b.Author.Date.Nanosecond() != 0 || b.Author.Date.IsZero() {
			s.t.Fatal("wrong parent or commit identity")
		}
		person := fmt.Sprintf("%s <%s> %d +0000", b.Author.Name, b.Author.Email, b.Author.Date.Unix())
		raw := fmt.Sprintf("tree %s\nparent %s\nauthor %s\ncommitter %s\n\n%s\n", b.Tree, b.Parents[0], person, person, b.Message)
		id := s.git(raw, "hash-object", "-t", "commit", "-w", "--stdin")
		s.Commits[id] = true
		reply(map[string]string{"sha": id})
	case r.Method == "POST" && path == "/git/refs":
		var b struct {
			Ref, SHA string
			Force    bool
		}
		decode(&b)
		name, ok := strings.CutPrefix(b.Ref, "refs/heads/")
		if !ok || b.Force || !s.Commits[b.SHA] {
			s.t.Fatal("invalid ref creation")
		}
		if s.Refs[name] != "" {
			w.WriteHeader(422)
			return
		}
		s.Refs[name] = b.SHA
		ref(name, b.SHA)
	case r.Method == "POST" && path == "/pulls":
		var b struct {
			Head, Base, Title, Body string
			Draft                   bool
			Modify                  *bool `json:"maintainer_can_modify"`
		}
		decode(&b)
		if !b.Draft || b.Modify == nil || *b.Modify || s.Refs[b.Head] == "" || s.Refs[b.Base] == "" {
			s.t.Fatal("expected a draft between existing branches without maintainer edits")
		}
		for _, p := range s.Pulls {
			if p["state"] == "open" {
				w.WriteHeader(422)
				return
			}
		}
		side := func(name string) map[string]any {
			return map[string]any{"ref": name, "sha": s.Refs[name], "repo": map[string]int{"id": Repository}}
		}
		p := map[string]any{"number": len(s.Pulls) + 1, "draft": true, "state": "open", "head": side(b.Head), "base": side(b.Base), "title": b.Title, "body": b.Body, "html_url": "https://example.org/untrusted"}
		s.Pulls = append(s.Pulls, p)
		reply(p)
	case r.Method == "GET" && path == "/pulls":
		q := r.URL.Query()
		name, ok := strings.CutPrefix(q.Get("head"), "org:")
		if !ok || s.Refs[name] == "" || q.Get("state") != "all" || s.Refs[q.Get("base")] == "" {
			s.t.Fatal("missing head, base or state filter")
		}
		reply(append([]map[string]any{}, s.Pulls...))
	default:
		s.t.Fatalf("unexpected GitHub request: %s %s", r.Method, path)
	}
}
