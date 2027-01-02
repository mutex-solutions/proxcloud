//go:build integration

package project

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/coding"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type codingSite struct {
	*testing.T
	h      *Handler
	ctx    context.Context
	router chi.Router
	out    strings.Builder // every answer
	mu     sync.Mutex
}

func (s *codingSite) must(err error) {
	s.Helper()
	if err != nil {
		s.Fatal(err)
	}
}

// do sends a request as the person of rc and returns the data of the answer.
func (s *codingSite) do(rc httpx.RequestContext, method, path, body string, want int, headers ...string) map[string]any {
	s.Helper()
	code, data := s.send(rc, method, path, body, headers...)
	if code != want {
		s.Fatalf("%s %s: got %d, want %d: %v", method, path, code, want, data)
	}
	return data
}

func (s *codingSite) send(rc httpx.RequestContext, method, path, body string, headers ...string) (int, map[string]any) {
	r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(httpx.WithRC(s.ctx, &rc))
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, r)
	if strings.Contains(path, "/coding") && w.Header().Get("Cache-Control") != "no-store" {
		s.Errorf("%s %s: no no-store", method, path)
	}
	s.mu.Lock()
	s.out.WriteString(w.Body.String())
	s.mu.Unlock()
	var got struct {
		Data   any
		Errors any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		s.Errorf("%s %s: %v", method, path, err)
	}
	switch data := got.Data.(type) {
	case map[string]any:
		data["replayed"] = w.Header().Get(IdempotencyReplayedHeader) == "true"
		return w.Code, data
	default:
		return w.Code, map[string]any{"list": data, "errors": got.Errors}
	}
}

func (s *codingSite) count(query string, args ...any) (n int) {
	s.Helper()
	s.must(s.h.cloud.DB().Pool.QueryRow(s.ctx, query, args...).Scan(&n))
	return n
}

func newCodingSite(t *testing.T) *codingSite {
	h, ctx, router := consoleSessionFixture(t)
	s := &codingSite{T: t, h: h, ctx: ctx, router: router}
	db := h.cloud.DB()
	h.audit = audit.NewService(audit.NewRepo(db), nil)
	h.sandboxGates = func(context.Context, *externalservice.ExternalService) []sandbox.Gate {
		return []sandbox.Gate{{Name: "fixture", OK: true}}
	}
	s.must(db.C("externalService").Upsert(ctx, "svc", &externalservice.ExternalService{ID: "svc", Name: "Hanoi", Type: "CLOUD", Config: map[string]any{"provider": "sandbox",
		"sandbox": map[string]any{"templates": map[string]any{"claude": map[string]any{"image": "c"}, "opencode": map[string]any{"image": "o"}, "my-codex": map[string]any{"image": "x"}}}}}))
	// p and foreign are of one organization, outside is a customer of another one.
	s.must(db.C("project").Upsert(ctx, "outside", &Project{ID: "outside", Status: StatusEnabled, OrganizationID: "org-2",
		Memberships: []Membership{{Sub: "owner-outside", Role: RoleOwner}}, Services: []any{map[string]any{"serviceId": "svc"}}}))
	_, err := db.C("organization_members").InsertOne(ctx, pgdoc.M{"organizationId": "org-2", "sub": "owner-outside", "roles": []string{"MEMBER"}})
	s.must(err)
	s.must(durablejobs.New(db).Ensure(ctx))
	return s
}

// grant connects one repository to the project in the name of linker.
func (s *codingSite) grant(project, linker string, repo int64) {
	s.Helper()
	g := s.h.codingLinks
	sel := githubapp.Selection{UserID: 42, Installations: []githubapp.Installation{{ID: 12, Account: "org",
		Repositories: []githubapp.Repository{{ID: repo, FullName: "org/" + project, DefaultBranch: "main", Private: true}}}}}
	choices, err := g.seal(sel, g.aad("grant", githubapp.LinkScope{Project: project, Subject: linker, Generation: "g"}, ""))
	s.must(err)
	s.must(s.h.cloud.DB().C(codingGrants).Upsert(s.ctx, project, ghGrant{Revision: "1", Generation: "g", LinkedBy: linker, GrantedAt: time.Now(), Choices: choices}))
}

// on switches coding tasks on for the projects p, foreign and outside, each with its own connected repository.
func (s *codingSite) on() {
	s.Helper()
	db := s.h.cloud.DB()
	enc := textcrypt.New("registration-key")
	keys, err := textcrypt.NewBlobKeys("fixture", map[string]string{"fixture": strings.Repeat("x", 32)})
	s.must(err)
	s.must(s.h.ConfigureCoding(s.ctx, db, keys, durablejobs.New(db), "p, foreign, outside"))
	s.must(s.h.ConfigureCodingLinks(s.ctx, db, enc, keys, "https://console.example.org", "p, foreign, outside"))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	s.must(err)
	app := ghRegistration{ThirdParty: "GitHubApp", Generation: "g", Config: githubapp.Config{Purpose: githubapp.Agents, AppID: 7, ClientID: "agents", Slug: "agents"}}
	app.Secret.ClientSecret = enc.Encrypt("client-secret")
	app.Secret.PrivateKey = enc.Encrypt(string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	s.must(db.C(ghApps).Upsert(s.ctx, "github-app-agents", app))
	for project, repo := range map[string]int64{"p": 35, "foreign": 99, "outside": 98} {
		s.grant(project, "owner-"+project, repo)
	}
}

// end is what a run does when it is over.
func (s *codingSite) end(project, task, state, sandboxID string) {
	s.Helper()
	_, err := s.h.coding.store.Change(s.ctx, project, task, func(_ context.Context, t *coding.Task) error {
		t.State, t.SandboxID, t.Dispatched = state, sandboxID, true
		return nil
	})
	s.must(err)
}

var codingRouteList = [][2]string{{"GET", "/options"}, {"GET", "/keys"}, {"POST", "/keys"}, {"DELETE", "/keys/KEYID"}, {"GET", "/tasks"}, {"POST", "/tasks"},
	{"GET", "/tasks/TASKID"}, {"DELETE", "/tasks/TASKID"}, {"POST", "/tasks/TASKID/messages"}, {"POST", "/tasks/TASKID/stop"},
	{"GET", "/tasks/TASKID/change"}, {"POST", "/tasks/TASKID/draft"}}

const (
	codingBase    = "/project/p/coding"
	codingKeyMark = "sk-ant-MARKERvalue"
	codingMark    = "MARKERtext"
)

// codingStranger has another project of the same organization, codingOutsider one of another organization.
var codingOwner, codingStranger, codingOutsider = httpx.RequestContext{Sub: "owner-p"}, httpx.RequestContext{Sub: "owner-foreign"}, httpx.RequestContext{Sub: "owner-outside"}

func codingStartBody(key, text string) string {
	return fmt.Sprintf(`{"repositoryId":35,"branch":"main","agent":"claude","keyId":%q,"text":%q}`, key, text)
}

func TestCodingTasksOff(t *testing.T) {
	s := newCodingSite(t)
	db := s.h.cloud.DB()
	// An empty setting of every spelling makes nothing.
	for _, allow := range []string{"", " , "} {
		s.must(s.h.ConfigureCoding(s.ctx, db, nil, nil, allow))
		s.must(s.h.ConfigureCodingLinks(s.ctx, db, nil, nil, "", allow))
	}
	for _, route := range codingRouteList {
		s.do(codingOwner, route[0], codingBase+route[1], `{}`, 404)
	}
	if n := s.count(`SELECT count(*) FROM pg_tables WHERE tablename LIKE 'coding_%' OR tablename LIKE 'github_agents%'`); n != 0 {
		t.Fatalf("%d tables made while coding tasks are off", n)
	}
	if menu := s.do(codingOwner, "GET", "/init/p", "", 200)["menu"].(map[string]any); menu["codingTasks"] != nil {
		t.Fatal("menu entry while coding tasks are off")
	}
	// With a setting but without the encryption key the start fails, and says which one.
	if err := s.h.ConfigureCoding(s.ctx, db, nil, nil, "*"); err == nil || !strings.Contains(err.Error(), "PROXCLOUD_ENCRYPTION_DEFAULT_KEY") || s.h.coding != nil {
		t.Fatalf("no clear refusal without the encryption key: %v", err)
	}

	// On for these projects only, and in the menu of those who may use it only.
	s.on()
	s.on() // a second replica
	menu := func(rc httpx.RequestContext, project string) any {
		return s.do(rc, "GET", "/init/"+project, "", 200)["menu"].(map[string]any)["codingTasks"]
	}
	if menu(codingOwner, "p") != true || menu(codingStranger, "foreign") != true {
		t.Fatal("no menu entry where coding tasks are on")
	}
	if code, data := s.send(httpx.RequestContext{Sub: "reader"}, "GET", "/init/p", ""); code == 200 && data["menu"].(map[string]any)["codingTasks"] != nil {
		t.Fatal("menu entry for somebody who may not manage the project")
	}
	s.h.codingLinks.projects = map[string]bool{"foreign": true}
	s.do(codingOwner, "GET", codingBase+"/options", "", 404)
	if menu(codingOwner, "p") != nil {
		t.Fatal("menu entry for a project that is not on the list")
	}
	s.h.codingLinks.projects["p"] = true
	s.must(db.C("externalService").Upsert(s.ctx, "svc", &externalservice.ExternalService{ID: "svc", Type: "CLOUD", Status: "DISABLED", Config: map[string]any{"provider": "sandbox"}}))
	if menu(codingOwner, "p") != nil {
		t.Fatal("menu entry without a live sandbox provider")
	}
	if places := s.do(codingOwner, "GET", codingBase+"/options", "", 200)["places"].([]any); len(places) != 0 {
		t.Fatalf("a disabled provider is offered: %v", places)
	}
}

func TestCodingTasks(t *testing.T) {
	var logged bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(before) })
	s := newCodingSite(t)
	s.on()
	db, store := s.h.cloud.DB(), s.h.coding.store

	options := s.do(codingOwner, "GET", codingBase+"/options", "", 200)
	places, _ := json.Marshal(options["places"])
	repos, _ := json.Marshal(options["repositories"])
	if string(places) != `[{"agents":["claude","opencode"],"name":"Hanoi","serviceId":"svc"}]` ||
		string(repos) != `[{"defaultBranch":"main","fullName":"org/p","id":35,"private":true}]` {
		t.Fatalf("options: %s %s", places, repos)
	}

	// Keys: the value goes in and never comes back.
	addKey := func(rc httpx.RequestContext, project, kind, value string, want int) string {
		t.Helper()
		got := s.do(rc, "POST", "/project/"+project+"/coding/keys", fmt.Sprintf(`{"name":"team","kind":%q,"value":%q}`, kind, value), want)
		id, _ := got["id"].(string)
		return id
	}
	key := addKey(codingOwner, "p", "anthropic", codingKeyMark, 200)
	foreignKey := addKey(codingStranger, "foreign", "anthropic", codingKeyMark, 200)
	openai := addKey(codingOwner, "p", "openai", "sk-"+codingMark, 200)
	addKey(codingOwner, "p", "anthropic", "sk-ant-oat01-"+codingMark, 400)
	if !strings.Contains(s.out.String(), "use an API key instead of a sign-in token") {
		t.Fatal("a sign-in token is not refused with a hint")
	}
	if strings.Contains(s.out.String(), "value: ") {
		t.Fatal("the refusal of a key names a field of the request, which the customer never sees")
	}
	addKey(codingOwner, "p", "claude-token", codingKeyMark, 400)
	s.do(codingOwner, "POST", codingBase+"/keys", `{"name":"team","kind":"anthropic","value":"`+codingKeyMark+`","personal":true}`, 400)
	s.do(codingOwner, "POST", codingBase+"/keys", `{"name":"`+strings.Repeat("n", 61)+`","kind":"anthropic","value":"`+codingKeyMark+`"}`, 400)
	if kind, value, err := store.OpenKey(s.ctx, "p", key); err != nil || kind != "anthropic" || value != codingKeyMark {
		t.Fatal("the run cannot open the key", err)
	}
	if _, _, err := store.OpenKey(s.ctx, "p", foreignKey); !errors.Is(err, coding.ErrNotFound) {
		t.Fatalf("opened a key of another project: %v", err)
	}

	// What a start refuses.
	tasks := codingBase + "/tasks"
	for name, body := range map[string]string{
		"unknown field":          strings.Replace(codingStartBody(key, "x"), `{`, `{"image":"x",`, 1),
		"foreign key":            codingStartBody(foreignKey, "x"),
		"key of another vendor":  codingStartBody(openai, "x"),
		"foreign repository":     strings.Replace(codingStartBody(key, "x"), `:35`, `:99`, 1),
		"unknown agent":          strings.Replace(codingStartBody(key, "x"), `claude`, `other`, 1),
		"bad branch":             strings.Replace(codingStartBody(key, "x"), `"main"`, `"../x"`, 1),
		"nine minutes":           strings.Replace(codingStartBody(key, "x"), `{`, `{"minutes":9,`, 1),
		"zero minutes":           strings.Replace(codingStartBody(key, "x"), `{`, `{"minutes":0,`, 1),
		"unknown place":          strings.Replace(codingStartBody(key, "x"), `{`, `{"serviceId":"other",`, 1),
		"no text":                codingStartBody(key, " \n"),
		"too long":               codingStartBody(key, strings.Repeat("x", codingMaxText+1)),
		"not UTF-8":              strings.Replace(codingStartBody(key, "@"), "@", "\xff", 1),
		"opencode without model": strings.Replace(codingStartBody(key, "x"), `claude`, `opencode`, 1),
		"model of another key":   strings.Replace(codingStartBody(key, "x"), `"claude"`, `"opencode","model":"openai/gpt"`, 1),
	} {
		if code, _ := s.send(codingOwner, "POST", tasks, body, "Idempotency-Key", "refused"); code != 400 {
			t.Errorf("%s: %d", name, code)
		}
	}
	s.do(codingOwner, "POST", tasks, strings.Replace(codingStartBody(openai, "x"), `claude`, `codex`, 1), 409, "Idempotency-Key", "refused") // only a template of another name
	s.do(codingOwner, "POST", tasks, codingStartBody(key, "x"), 400)
	if n := s.count(`SELECT (SELECT count(*) FROM coding_tasks)+(SELECT count(*) FROM durable_job)`); n != 0 {
		t.Fatalf("a refused start left %d rows", n)
	}

	// The same start twice is one task and one job; the key with another body is refused.
	text := "  Fix\tthe login " + strings.Repeat("é", 90) + "\nSecond line " + codingMark
	start := func(idempotencyKey string, want int) map[string]any {
		t.Helper()
		return s.do(codingOwner, "POST", tasks, codingStartBody(key, text), want, "Idempotency-Key", idempotencyKey)
	}
	first := start("one", 200)
	id := first["id"].(string)
	title := first["title"].(string)
	if first["state"] != "queued" || first["turn"] != 1.0 || first["minutes"] != 30.0 || first["serviceId"] != "svc" || first["replayed"] != false ||
		len([]rune(title)) != 80 || !strings.HasPrefix(title, "Fix the login é") {
		t.Fatalf("task: %v", first)
	}
	if again := start("one", 200); again["id"] != id || again["replayed"] != true {
		t.Fatalf("a repeat made another task: %v", again)
	}
	s.do(codingOwner, "POST", tasks, codingStartBody(key, "other"), 409, "Idempotency-Key", "one")
	var payload string
	s.must(db.Pool.QueryRow(s.ctx, `SELECT payload::text FROM durable_job WHERE kind=$1 AND key=$2 AND max_attempts=10`, durablejobs.CodingTurn, id+"/1").Scan(&payload))
	if want := fmt.Sprintf(`{"turn": 1, "taskId": "%s", "projectId": "p"}`, id); payload != want {
		t.Fatalf("payload %s, want %s", payload, want)
	}
	list := s.do(codingOwner, "GET", tasks, "", 200)["list"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["id"] != id || list[0].(map[string]any)["messages"] != nil {
		t.Fatalf("list: %v", list)
	}

	// Who is refused on every route, and the ids of another project in one's own path.
	project := httpx.ProjectToken{ProjectID: "p", Level: "full"}
	machine := project
	machine.ServiceAccount = &httpx.ServiceAccount{ID: "owner-p", Level: "full"}
	stop := `{"turn":1,"text":"x"}`
	for _, route := range codingRouteList {
		path := strings.NewReplacer("KEYID", key, "TASKID", id).Replace(codingBase + route[1])
		for _, who := range []struct {
			rc   httpx.RequestContext
			want int
		}{{codingStranger, 404}, {codingOutsider, 404}, {httpx.RequestContext{Sub: "reader"}, 403}, {httpx.RequestContext{Sub: "owner-p", SigV4KeyID: "k"}, 403},
			{httpx.RequestContext{Sub: "owner-p", PAT: true, ProjectToken: &project}, 403}, {httpx.RequestContext{Sub: "owner-p", PAT: true, ProjectToken: &machine}, 403}} {
			s.do(who.rc, route[0], path, stop, who.want, "Idempotency-Key", "stranger")
		}
		if strings.Contains(route[1], "ID") {
			body := stop
			if strings.HasSuffix(path, "/draft") {
				body = `{"digest":"other","title":"A change"}`
			}
			if route[0] == "DELETE" || strings.HasSuffix(path, "/stop") {
				body = "" // they take none
				s.do(codingOwner, route[0], path, stop, 400)
				s.do(codingOwner, route[0], path, `{"turn":`, 400)
			}
			for project, who := range map[string]httpx.RequestContext{"foreign": codingStranger, "outside": codingOutsider} {
				own := strings.Replace(path, "/project/p/", "/project/"+project+"/", 1)
				s.do(who, route[0], own, body, 404)
				s.do(who, route[0], strings.NewReplacer(key, "none", id, "none").Replace(own), body, 404)
			}
		}
	}
	for _, route := range [][3]string{{"GET", "?purpose=agents"}, {"GET", "/branches?purpose=agents&linkId=12&repositoryId=35"}, {"POST", "/connect", `{"purpose":"agents"}`}} {
		s.do(codingStranger, route[0], "/project/p/github"+route[1], route[2], 404)
		s.do(codingOutsider, route[0], "/project/p/github"+route[1], route[2], 404)
	}
	for project, who := range map[string]httpx.RequestContext{"p": codingOwner, "outside": codingOutsider} {
		if got := fmt.Sprint(s.do(who, "GET", "/project/"+project+"/github?purpose=agents", "", 200)); !strings.Contains(got, "org/"+project) {
			t.Fatalf("%s does not see its own connection: %s", project, got)
		}
	}
	if got := s.do(httpx.RequestContext{Sub: "owner-p", PAT: true}, "GET", tasks+"/"+id, "", 200); got["state"] != "queued" {
		t.Fatalf("a refused request stopped the task: %v", got)
	}
	if row, err := store.Task(s.ctx, "p", id); err != nil || row.StopAsked || row.Revision != 1 {
		t.Fatalf("a refused request changed the task: %+v %v", row, err)
	}
	if _, err := store.KeyKind(s.ctx, "p", key); err != nil {
		t.Fatalf("a refused request deleted the key: %v", err)
	}

	// Two starts at once with room for one.
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() {
			codes[i], _ = s.send(codingOwner, "POST", tasks, codingStartBody(key, text), "Idempotency-Key", fmt.Sprint("race-", i))
		})
	}
	wg.Wait()
	slices.Sort(codes)
	if !slices.Equal(codes, []int{200, 409}) || s.count(`SELECT count(*) FROM coding_tasks`) != 2 || s.count(`SELECT count(*) FROM durable_job`) != 2 {
		t.Fatalf("two starts at the limit: %v", codes)
	}
	// The same start at once, when there is room, is one task.
	second := s.do(codingOwner, "GET", tasks, "", 200)["list"].([]any)[0].(map[string]any)["id"].(string)
	if got := s.do(codingOwner, "POST", tasks+"/"+second+"/stop", "", 200); got["state"] != "stopped" {
		t.Fatalf("a queued task is not stopped at once: %v", got)
	}
	s.do(codingOwner, "POST", tasks+"/"+second+"/stop", "{}", 200)
	for i := range codes {
		wg.Go(func() {
			codes[i], _ = s.send(codingOwner, "POST", tasks, codingStartBody(key, text), "Idempotency-Key", "twin")
		})
	}
	wg.Wait()
	if !slices.Equal(codes, []int{200, 200}) || s.count(`SELECT count(*) FROM coding_tasks`) != 3 || s.count(`SELECT count(*) FROM durable_job`) != 3 {
		t.Fatalf("the same start twice at once: %v", codes)
	}
	twin := s.do(codingOwner, "GET", tasks, "", 200)["list"].([]any)[0].(map[string]any)["id"].(string)
	s.end("p", twin, coding.Ready, "")

	// Messages.
	message := func(turn int, keyID string, want int) map[string]any {
		t.Helper()
		return s.do(codingOwner, "POST", tasks+"/"+id+"/messages", fmt.Sprintf(`{"turn":%d,"text":"Follow %s","keyId":%q}`, turn, codingMark, keyID), want)
	}
	message(1, "", 409) // it is queued
	s.end("p", id, coding.Working, "sbx-1")
	message(1, "", 409)
	if got := s.do(codingOwner, "POST", tasks+"/"+id+"/stop", "", 200); got["state"] != "working" {
		t.Fatalf("the run ends a working task, not the request: %v", got)
	}
	s.do(codingOwner, "DELETE", tasks+"/"+id, "", 409)
	s.end("p", id, coding.Stopped, "sbx-1")
	message(1, "", 409)
	if !strings.Contains(s.out.String(), "still being removed") {
		t.Fatal("no word about the sandbox that is left")
	}
	s.do(codingOwner, "DELETE", tasks+"/"+id, "", 409)
	s.end("p", id, coding.Stopped, "")
	s.must(store.PutText(s.ctx, "p", id, 1, coding.TextAnswer, []byte("Done "+codingMark)))
	message(2, "", 409)
	message(1, openai, 400)
	got := message(1, "", 200)
	var said []string
	for _, m := range got["messages"].([]any) {
		said = append(said, fmt.Sprint(m.(map[string]any)["turn"], m.(map[string]any)["from"], m.(map[string]any)["text"]))
	}
	if want := []string{"1person" + text, "1agentDone " + codingMark, "2personFollow " + codingMark}; got["turn"] != 2.0 || got["state"] != "queued" || !slices.Equal(said, want) {
		t.Fatalf("follow-up: %v", got)
	}
	row, err := store.Task(s.ctx, "p", id)
	if s.must(err); row.StopAsked || row.Dispatched || row.StartedBy != "owner-p" {
		t.Fatalf("the new turn has the marks of the last one: %+v", row)
	}
	message(1, "", 409)
	if n := s.count(`SELECT count(*) FROM durable_job WHERE key=$1`, id+"/2"); n != 1 {
		t.Fatalf("%d jobs for the second turn", n)
	}

	// A sealed text or key does not open in another row.
	_, err = db.Pool.Exec(s.ctx, `UPDATE coding_texts SET doc=jsonb_set(doc,'{sealed}',(SELECT doc->'sealed' FROM coding_texts WHERE doc->>'taskId'=$1)) WHERE doc->>'taskId'=$2`, second, twin)
	s.must(err)
	if _, err := store.Text(s.ctx, "p", twin, 1, coding.TextMessage); !errors.Is(err, textcrypt.ErrBlob) {
		t.Fatalf("a moved text opens: %v", err)
	}
	s.do(codingOwner, "GET", tasks+"/"+twin, "", 500)
	_, err = db.Pool.Exec(s.ctx, `UPDATE coding_keys SET doc=jsonb_set(doc,'{projectId}','"p"') WHERE id=$1`, foreignKey)
	s.must(err)
	if _, _, err := store.OpenKey(s.ctx, "p", foreignKey); !errors.Is(err, textcrypt.ErrBlob) {
		t.Fatalf("a moved key opens: %v", err)
	}

	// Limits of the project.
	for i := s.count(`SELECT count(*) FROM coding_keys WHERE doc->>'projectId'='p'`); i < codingMaxKeys; i++ {
		_, err := store.AddKey(s.ctx, "p", "n", "anthropic", "sk-ant-x", "owner-p")
		s.must(err)
	}
	addKey(codingOwner, "p", "anthropic", codingKeyMark, 409)
	s.end("p", id, coding.Failed, "")
	for i := s.count(`SELECT count(*) FROM coding_tasks`); i < codingMaxTasks; i++ {
		s.must(store.Create(s.ctx, &coding.Task{ProjectID: "p", StartKey: fmt.Sprint(i)}, nil, []byte("x")))
	}
	_, err = db.Pool.Exec(s.ctx, `UPDATE coding_tasks SET doc=jsonb_set(doc,'{state}','"ready"')`)
	s.must(err)
	start("full", 409)
	start("one", 200) // a repeat is no new task
	message(2, "", 200)
	s.end("p", id, coding.Ready, "")

	// A suspended project starts nothing; what it has can be read and deleted.
	p, err := s.h.svc.GetProjectByID(s.ctx, "p")
	s.must(err)
	p.Status = StatusDisabled
	s.must(db.C("project").Upsert(s.ctx, "p", p))
	start("suspended", 409)
	message(3, "", 409)
	addKey(codingOwner, "p", "anthropic", codingKeyMark, 409)
	s.do(codingOwner, "GET", tasks+"/"+id, "", 200)
	if got := s.do(codingOwner, "DELETE", codingBase+"/keys/"+key, "", 200); !strings.Contains(fmt.Sprint(got["message"]), "at your vendor") {
		t.Fatalf("no word about the vendor: %v", got)
	}
	s.do(codingOwner, "DELETE", codingBase+"/keys/"+key, "", 404)
	s.do(codingOwner, "DELETE", tasks+"/"+id, "", 200)
	s.do(codingOwner, "GET", tasks+"/"+id, "", 404)
	if n := s.count(`SELECT count(*) FROM coding_texts WHERE doc->>'taskId'=$1`, id); n != 0 {
		t.Fatalf("%d texts of a deleted task", n)
	}

	// The customer of the other organization works in their own project all the while.
	own := strings.Replace(codingStartBody(addKey(codingOutsider, "outside", "anthropic", codingKeyMark, 200), "x"), ":35", ":98", 1)
	if got := s.do(codingOutsider, "POST", "/project/outside/coding/tasks", own, 200, "Idempotency-Key", "own"); got["state"] != "queued" {
		t.Fatalf("own task: %v", got)
	}

	// Each change has its audit row.
	want := map[string]int{"CODING_KEY_CREATE": 4, "CODING_KEY_DELETE": 1, "CODING_TASK_CREATE": 4, "CODING_TASK_MESSAGE": 2, "CODING_TASK_STOP": 2, "CODING_TASK_DELETE": 1}
	for action, n := range want {
		for end := time.Now().Add(10 * time.Second); s.count(`SELECT count(*) FROM "auditEvent" WHERE doc->>'action'=$1`, action) != n; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %d audit rows, want %d", action, s.count(`SELECT count(*) FROM "auditEvent" WHERE doc->>'action'=$1`, action), n)
			}
		}
	}

	// The marker of a key is in no answer, log or row, and that of a text in no log or row.
	if strings.Contains(s.out.String(), codingKeyMark) || strings.Contains(s.out.String(), "sk-"+codingMark) || strings.Contains(logged.String(), "MARKER") {
		t.Fatal("a key in an answer, or a key or text in the log")
	}
	rows, err := db.Pool.Query(s.ctx, `SELECT tablename FROM pg_tables WHERE schemaname='public'`)
	s.must(err)
	var tables []string
	for rows.Next() {
		var name string
		s.must(rows.Scan(&name))
		tables = append(tables, name)
	}
	s.must(rows.Err())
	if !slices.Contains(tables, "coding_keys") || !slices.Contains(tables, "durable_job") {
		t.Fatal("tables are missing from the search")
	}
	for _, name := range tables {
		if n := s.count(`SELECT count(*) FROM "` + name + `" r WHERE r::text LIKE '%MARKER%'`); n != 0 {
			t.Errorf("%d rows of %s have a key or text in clear", n, name)
		}
	}
}

// A key that is deleted while a start or a message waits for the project's row is gone for it too.
func TestCodingKeyDeletedBeforeAdmission(t *testing.T) {
	s := newCodingSite(t)
	s.on()
	db, store := s.h.cloud.DB(), s.h.coding.store
	addKey := func() string {
		key, err := store.AddKey(s.ctx, "p", "n", "anthropic", codingKeyMark, "owner-p")
		s.must(err)
		return key.ID
	}
	refused := func(key, path, body string) {
		t.Helper()
		code := make(chan int, 1)
		s.must(db.WithTx(s.ctx, func(ctx context.Context) error {
			var p Project
			if _, err := db.C("project").GetForUpdate(ctx, "p", &p); err != nil {
				return err
			}
			go func() {
				got, _ := s.send(codingOwner, "POST", path, body, "Idempotency-Key", "late")
				code <- got
			}()
			for end := time.Now().Add(10 * time.Second); s.count(`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) == 0; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(end) {
					return errors.New("the request does not wait for the project's row")
				}
			}
			_, err := store.RemoveKey(ctx, "p", key)
			return err
		}))
		if got := <-code; got != 400 {
			t.Fatalf("%s: %d with a key that was deleted", path, got)
		}
	}
	key := addKey()
	id := s.do(codingOwner, "POST", codingBase+"/tasks", codingStartBody(key, "x"), 200, "Idempotency-Key", "one")["id"].(string)
	s.end("p", id, coding.Ready, "")
	refused(key, codingBase+"/tasks/"+id+"/messages", `{"turn":1,"text":"x"}`)
	key = addKey()
	refused(key, codingBase+"/tasks", codingStartBody(key, "x"))
	if n := s.count(`SELECT count(*) FROM durable_job`); n != 1 {
		t.Fatalf("%d jobs, want that of the first turn alone", n)
	}
}

// With several places the start names one, and it runs only where its agent is offered.
func TestCodingTaskPlace(t *testing.T) {
	s := newCodingSite(t)
	s.on()
	db := s.h.cloud.DB()
	s.must(db.C("externalService").Upsert(s.ctx, "svc2", &externalservice.ExternalService{ID: "svc2", Type: "CLOUD", Config: map[string]any{"provider": "sandbox",
		"sandbox": map[string]any{"templates": map[string]any{"claude": map[string]any{"image": "c"}}}}}))
	p, err := s.h.svc.GetProjectByID(s.ctx, "p")
	s.must(err)
	p.Services = append(p.Services, map[string]any{"serviceId": "svc2"})
	s.must(db.C("project").Upsert(s.ctx, "p", p))
	key := s.do(codingOwner, "POST", codingBase+"/keys", `{"name":"team","kind":"anthropic","value":"sk-ant-value"}`, 200)["id"].(string)
	start := func(change, with string, want int) map[string]any {
		t.Helper()
		return s.do(codingOwner, "POST", codingBase+"/tasks", strings.Replace(codingStartBody(key, "x"), change, with, 1), want, "Idempotency-Key", with)
	}
	start(`{`, `{`, 400)
	if got := start(`{`, `{"serviceId":"svc2",`, 200); got["serviceId"] != "svc2" {
		t.Fatalf("started elsewhere: %v", got)
	}
	const opencode = `"opencode","model":"anthropic/claude"`
	start(`{"repositoryId":35,"branch":"main","agent":"claude"`, `{"serviceId":"svc2","repositoryId":35,"branch":"main","agent":`+opencode, 409)
	if got := start(`"claude"`, opencode, 200); got["serviceId"] != "svc" {
		t.Fatalf("the only place with the agent was not taken: %v", got)
	}
	// A provider whose gates do not hold starts nothing.
	s.h.gateCache = nil
	s.h.sandboxGates = func(context.Context, *externalservice.ExternalService) []sandbox.Gate {
		return []sandbox.Gate{{Name: "fixture", OK: false}}
	}
	start(`{`, `{"minutes":10,"serviceId":"svc2",`, http.StatusServiceUnavailable)
}

// A live provider that is closed to new sandboxes takes neither a start nor a message, since each turn orders a sandbox.
func TestCodingTaskSandboxesNotOffered(t *testing.T) {
	s := newCodingSite(t)
	s.on()
	tasks := codingBase + "/tasks"
	key := s.do(codingOwner, "POST", codingBase+"/keys", `{"name":"team","kind":"anthropic","value":"sk-ant-value"}`, 200)["id"].(string)
	id := s.do(codingOwner, "POST", tasks, codingStartBody(key, "x"), 200, "Idempotency-Key", "open")["id"].(string)
	s.end("p", id, coding.Ready, "")
	offer := func(closed ...string) {
		t.Helper()
		if ok, err := s.h.cloud.DB().C("externalService").SetByID(s.ctx, "svc", pgdoc.M{"config.notOffered": closed}, nil); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	rows := func() [3]int {
		t.Helper()
		return [3]int{s.count(`SELECT count(*) FROM coding_tasks`), s.count(`SELECT count(*) FROM coding_texts`), s.count(`SELECT count(*) FROM durable_job`)}
	}
	before := rows()
	offer("sandbox")
	for path, body := range map[string]string{tasks: codingStartBody(key, "y"), tasks + "/" + id + "/messages": `{"turn":1,"text":"more"}`} {
		if got := s.do(codingOwner, "POST", path, body, 403, "Idempotency-Key", "closed"); !strings.Contains(fmt.Sprint(got), "Sandboxes are not offered at this location.") {
			t.Fatalf("%s: %v", path, got)
		}
	}
	if after := rows(); after != before {
		t.Fatalf("tasks, texts and jobs: %v, want %v", after, before)
	}
	if got := s.do(codingOwner, "GET", tasks+"/"+id, "", 200); got["state"] != "ready" || got["turn"] != 1.0 {
		t.Fatalf("the refused message changed the task: %v", got)
	}
	offer()
	s.do(codingOwner, "POST", tasks+"/"+id+"/messages", `{"turn":1,"text":"more"}`, 200)
}

// The title is not encrypted, so it has the first line of the text alone, also when that is blank. A delete that only stops
// the turn is in the audit log as the stop that it is, once.
func TestCodingTaskTitleAndDeleteAsStop(t *testing.T) {
	s := newCodingSite(t)
	s.on()
	tasks := codingBase + "/tasks"
	key := s.do(codingOwner, "POST", codingBase+"/keys", `{"name":"team","kind":"anthropic","value":"sk-ant-value"}`, 200)["id"].(string)
	start := func(text string) string {
		t.Helper()
		body, err := json.Marshal(map[string]any{"repositoryId": 35, "branch": "main", "agent": "claude", "keyId": key, "text": text})
		s.must(err)
		got := s.do(codingOwner, "POST", tasks, string(body), 200, "Idempotency-Key", fmt.Sprintf("%x", text))
		return got["id"].(string)
	}
	for _, lineBreak := range []string{"\n", "\r\n", "\r", "\v", "\f", "\u0085", "\u2028", "\u2029"} {
		for first, want := range map[string]string{"": "Coding task", " \t": "Coding task", " Fix it ": "Fix it"} {
			id := start(first + lineBreak + codingMark)
			list, _ := json.Marshal(s.do(codingOwner, "GET", tasks, "", 200)["list"])
			if row, err := s.h.coding.store.Task(s.ctx, "p", id); err != nil || row.Title != want || strings.Contains(string(list), codingMark) {
				t.Fatalf("%q before %q: title %q, want %q: %v %s", first, lineBreak, row.Title, want, err, list)
			}
			s.do(codingOwner, "DELETE", tasks+"/"+id, "", 409)
			s.do(codingOwner, "DELETE", tasks+"/"+id, "", 200)
		}
	}
	audited := func(action, task string, want int) {
		t.Helper()
		var n int
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if n = s.count(`SELECT count(*) FROM "auditEvent" WHERE doc->>'action'=$1 AND doc::text LIKE '%'||$2||'%'`, action, task); n == want {
				return
			}
		}
		t.Fatalf("%s: %d audit rows, want %d", action, n, want)
	}

	queued, working := start("queued"), start("working")
	s.end("p", working, coding.Working, "sbx-1")
	for _, id := range []string{queued, working} {
		s.do(codingOwner, "DELETE", tasks+"/"+id, "", 409)
		audited("CODING_TASK_STOP", id, 1)
		s.do(codingOwner, "POST", tasks+"/"+id+"/stop", "", 200)
	}
	s.do(codingOwner, "DELETE", tasks+"/"+working, "", 409)
	s.end("p", working, coding.Stopped, "")
	for _, id := range []string{queued, working} {
		s.do(codingOwner, "DELETE", tasks+"/"+id, "", 200)
		audited("CODING_TASK_DELETE", id, 1)
		audited("CODING_TASK_STOP", id, 1)
	}
}
