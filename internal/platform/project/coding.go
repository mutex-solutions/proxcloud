package project

// coding.go: the coding tasks of a project (/project/{id}/coding). A task is an agent's work on one repository, in turns:
// each message of a person starts one. The request saves the message and queues the turn's job (durablejobs.CodingTurn) in
// one transaction. Keys are in coding_keys.go, the connected repositories in github_coding_links.go.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/coding"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	codingCPU, codingMemoryGiB = 2, 4
	codingMinMinutes           = 10
	codingMaxMinutes           = 60
	codingMinutes              = 30
	codingMaxText              = 32 << 10
	codingMaxTasks             = 50
	codingMaxRunning           = 2
	codingMaxTurns             = 100 // every read of a task has all its texts
	codingMaxKeys              = 20
)

// codingTasks is nil while the operator has coding tasks off.
type codingTasks struct {
	store  *coding.Store
	jobs   *durablejobs.Store
	drafts chan struct{}
}

// ConfigureCoding opens the store of the coding tasks. Empty allow: nothing is made and no route answers.
func (h *Handler) ConfigureCoding(ctx context.Context, db *pgdoc.DB, keys *textcrypt.BlobKeys, jobs *durablejobs.Store, allow string) error {
	h.coding = nil
	if projects, all := linkProjects(allow, true); !all && len(projects) == 0 {
		return nil
	}
	if keys == nil {
		return errors.New("PROXCLOUD_CODING_PROJECTS needs PROXCLOUD_ENCRYPTION_DEFAULT_KEY with at least 32 characters")
	}
	store := coding.NewStore(db, keys)
	if err := store.Ensure(ctx); err != nil {
		return err
	}
	h.coding = &codingTasks{store: store, jobs: jobs, drafts: make(chan struct{}, 2)}
	return nil
}

func (h *Handler) offersCoding(projectID string) bool {
	return h.coding != nil && h.codingLinks.offers(projectID)
}

// codingPerson says whether a person asks: a session or a personal access token.
func codingPerson(rc *httpx.RequestContext) bool {
	return rc != nil && rc.ProjectToken == nil && rc.SigV4KeyID == ""
}

var errCodingOff = httpx.NotFound("Coding tasks are not offered here")

func (h *Handler) codingRoutes(r chi.Router) {
	const base = "/project/{id}/coding"
	r.Get(base+"/options", h.codingRoute(h.codingOptions))
	r.Get(base+"/keys", h.codingRoute(h.codingKeyList))
	r.Post(base+"/keys", h.codingRoute(h.codingKeyCreate))
	r.Delete(base+"/keys/{key}", h.codingRoute(h.codingKeyDelete))
	r.Get(base+"/tasks", h.codingRoute(h.codingTaskList))
	r.Post(base+"/tasks", h.codingRoute(h.codingTaskCreate))
	r.Get(base+"/tasks/{task}", h.codingRoute(h.codingTaskGet))
	r.Delete(base+"/tasks/{task}", h.codingRoute(h.codingTaskDelete))
	r.With(httpx.GzipJSON).Get(base+"/tasks/{task}/change", h.codingRoute(h.codingTaskChange))
	r.Post(base+"/tasks/{task}/draft", h.codingRoute(h.codingTaskDraft))
	r.Post(base+"/tasks/{task}/messages", h.codingRoute(h.codingTaskMessage))
	r.Post(base+"/tasks/{task}/stop", h.codingRoute(h.codingTaskStop))
}

// codingRoute lets in the people who may change the project's resources, for the reads too: this is private code.
func (h *Handler) codingRoute(serve func(w http.ResponseWriter, r *http.Request, u *user.User, p *Project) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !h.offersCoding(chi.URLParam(r, "id")) {
			h.fail(w, errCodingOff)
			return
		}
		if !codingPerson(httpx.FromRequest(r)) {
			h.fail(w, httpx.Forbidden("Coding tasks are for people: use your sign-in or a personal access token"))
			return
		}
		u, ok := h.principal(w, r)
		if !ok {
			return
		}
		p, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
		if !ok {
			return
		}
		if err := serve(w, r, u, p); err != nil {
			h.sandboxFail(w, err)
		}
	}
}

func codingDecode(w http.ResponseWriter, r *http.Request, out any) error {
	// Each byte of a text can come as \u00xx.
	if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 6*codingMaxText+4<<10), out, json.RejectUnknownMembers(true)) != nil {
		return httpx.BadRequest("Invalid request body")
	}
	return nil
}

// codingNoBody refuses what a caller may believe to be a condition, such as the turn to stop. {} is no body.
func codingNoBody(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<10))
	if body = bytes.TrimSpace(body); err != nil || len(body) > 0 && string(body) != "{}" {
		return httpx.BadRequest("This request takes no body")
	}
	return nil
}

func (h *Handler) codingAudit(u *user.User, p *Project, action string, ids map[string]any) {
	ev := newProjectEvent(u, p, action)
	ev.ResourceMetadata = ids
	h.audit.LogAsync(ev)
}

// --- what can be chosen ---

type CodingPlace struct {
	ServiceID string   `json:"serviceId"`
	Name      string   `json:"name"`
	Agents    []string `json:"agents"`
}

type CodingRepository struct {
	ID            int64  `json:"id"`
	FullName      string `json:"fullName"`
	DefaultBranch string `json:"defaultBranch"`
	Private       bool   `json:"private"`
}

type CodingMinutes struct {
	Min     int `json:"min"`
	Max     int `json:"max"`
	Default int `json:"default"`
}

type CodingOptions struct {
	Agents       []coding.Agent     `json:"agents"`
	KeyKinds     []coding.KeyKind   `json:"keyKinds"`
	Places       []CodingPlace      `json:"places"`
	Repositories []CodingRepository `json:"repositories"`
	CPU          int                `json:"cpu"`
	MemoryGiB    int                `json:"memoryGiB"`
	Minutes      CodingMinutes      `json:"minutes"`
}

// codingLive says whether a task can start on this provider. A start checks the release gates too.
func codingLive(es *externalservice.ExternalService) bool {
	_, off := es.SandboxOffSince()
	return es.IsSandbox() && !es.IsDisabled() && !off
}

func codingHasAgent(es *externalservice.ExternalService, a coding.Agent) bool {
	_, ok := es.SandboxConfig().Templates[a.Template]
	return ok
}

func (h *Handler) codingOptions(w http.ResponseWriter, r *http.Request, _ *user.User, p *Project) error {
	out := CodingOptions{Agents: coding.Agents(), KeyKinds: coding.KeyKinds(), Places: []CodingPlace{}, Repositories: []CodingRepository{},
		CPU: codingCPU, MemoryGiB: codingMemoryGiB, Minutes: CodingMinutes{codingMinMinutes, codingMaxMinutes, codingMinutes}}
	provs, err := h.sandboxProviders(r.Context(), p)
	if err != nil {
		return err
	}
	for _, es := range provs {
		if !codingLive(es) {
			continue
		}
		place := CodingPlace{es.ID, es.Name, []string{}}
		for _, a := range out.Agents {
			if codingHasAgent(es, a) {
				place.Agents = append(place.Agents, a.ID)
			}
		}
		out.Places = append(out.Places, place)
	}
	repos, err := h.codingRepositories(r.Context(), p.ID)
	if err != nil {
		return err
	}
	for _, repo := range repos {
		out.Repositories = append(out.Repositories, CodingRepository{repo.ID, repo.FullName, repo.DefaultBranch, repo.Private})
	}
	httpx.OK(w, out)
	return nil
}

// --- answers ---

type CodingTaskRepository struct {
	ID       int64  `json:"id"`
	FullName string `json:"fullName"`
}

type CodingPull struct {
	Number    int    `json:"number"`
	URL       string `json:"url"`
	Branch    string `json:"branch"`
	BaseMoved bool   `json:"baseMoved,omitempty"`
}

// CodingTask is a task in the list. It has no base and no messages.
type CodingTask struct {
	ID         string               `json:"id"`
	Title      string               `json:"title"`
	State      string               `json:"state"`
	Reason     string               `json:"reason,omitempty"`
	Turn       int                  `json:"turn"`
	Agent      string               `json:"agent"`
	Model      string               `json:"model,omitempty"`
	KeyID      string               `json:"keyId"`
	Repository CodingTaskRepository `json:"repository"`
	Branch     string               `json:"branch"`
	Minutes    int                  `json:"minutes"`
	SandboxID  string               `json:"sandboxId,omitempty"`
	ServiceID  string               `json:"serviceId"`
	CreatedBy  string               `json:"createdBy"`
	CreatedAt  time.Time            `json:"createdAt"`
	Deadline   *time.Time           `json:"deadline,omitempty"`
	Change     *coding.ChangeInfo   `json:"change,omitempty"`
	Publishing bool                 `json:"publishing,omitempty"`
	Pull       *CodingPull          `json:"pull,omitempty"`
}

type CodingTaskDetail struct {
	CodingTask
	Base     string           `json:"base,omitempty"` // absent until the first turn has read it
	Messages []coding.Message `json:"messages"`
	Error    string           `json:"error,omitempty"` // end of the agent's error output, when the last turn failed
}

func codingView(t *coding.Task) CodingTask {
	v := CodingTask{ID: t.ID, Title: t.Title, State: t.State, Reason: t.Reason, Turn: t.Turn, Agent: t.Agent, Model: t.Model, KeyID: t.KeyID,
		Repository: CodingTaskRepository{t.RepositoryID, t.Repository}, Branch: t.Branch, Minutes: t.TurnMinutes(), SandboxID: t.SandboxID,
		ServiceID: t.ServiceID, CreatedBy: t.CreatedBy, CreatedAt: t.CreatedAt, Deadline: t.Deadline, Change: t.Change, Publishing: t.Publishing()}
	if t.Pull != nil {
		v.Pull = &CodingPull{t.Pull.Number, t.Pull.URL, t.Pull.Branch, t.Pull.BaseMoved}
	}
	return v
}

func (h *Handler) answerCodingTask(ctx context.Context, w http.ResponseWriter, t *coding.Task) error {
	messages, err := h.coding.store.Messages(ctx, t.ProjectID, t.ID)
	if err != nil {
		return err
	}
	var tail []byte
	if t.State == coding.Failed {
		if tail, err = h.coding.store.Text(ctx, t.ProjectID, t.ID, t.Turn, coding.TextError); err != nil && !errors.Is(err, coding.ErrNotFound) {
			return err
		}
	}
	httpx.OK(w, CodingTaskDetail{codingView(t), t.Base, messages, string(tail)})
	return nil
}

func codingTaskErr(err error) error {
	if errors.Is(err, coding.ErrPublishing) {
		return conflict("Publication is in progress. Retry the draft with the same title and digest")
	}
	if errors.Is(err, coding.ErrNotFound) {
		return httpx.NotFound("The coding task was not found")
	}
	return err
}

func (h *Handler) codingTaskList(w http.ResponseWriter, r *http.Request, _ *user.User, p *Project) error {
	tasks, err := h.coding.store.Tasks(r.Context(), p.ID)
	if err != nil {
		return err
	}
	out := make([]CodingTask, len(tasks))
	for i := range tasks {
		out[i] = codingView(&tasks[i])
	}
	httpx.List(w, r, out)
	return nil
}

func (h *Handler) codingTaskGet(w http.ResponseWriter, r *http.Request, _ *user.User, p *Project) error {
	t, err := h.coding.store.Task(r.Context(), p.ID, chi.URLParam(r, "task"))
	if err != nil {
		return codingTaskErr(err)
	}
	return h.answerCodingTask(r.Context(), w, t)
}

// --- starting a turn ---

type codingStart struct {
	ServiceID    string `json:"serviceId"`
	RepositoryID int64  `json:"repositoryId"`
	Branch       string `json:"branch"`
	Agent        string `json:"agent"`
	Model        string `json:"model"`
	KeyID        string `json:"keyId"`
	Minutes      int    `json:"minutes"`
	Text         string `json:"text"`
}

// codingTurnPayload is the payload of durablejobs.CodingTurn.
type codingTurnPayload struct {
	ProjectID string `json:"projectId"`
	TaskID    string `json:"taskId"`
	Turn      int    `json:"turn"`
}

func (h *Handler) queueCodingTurn(ctx context.Context, t *coding.Task) error {
	payload, err := json.Marshal(codingTurnPayload{t.ProjectID, t.ID, t.Turn})
	if err != nil {
		return err
	}
	_, err = h.coding.jobs.EnqueueTx(ctx, durablejobs.CodingTurn, t.ID+"/"+strconv.Itoa(t.Turn), payload, 10)
	return err
}

// codingLocked runs fn in a transaction that holds the project's row: one request at a time, over all replicas.
func (h *Handler) codingLocked(ctx context.Context, projectID string, fn func(ctx context.Context, p *Project) error) error {
	db := h.cloud.DB()
	return db.WithTx(ctx, func(ctx context.Context) error {
		var p Project
		ok, err := db.C("project").GetForUpdate(ctx, projectID, &p)
		if err != nil {
			return err
		}
		if !ok {
			return errNoProject(projectID)
		}
		return fn(ctx, &p)
	})
}

// codingAdd is codingLocked for what counts against a limit of the project, and never for a project that is suspended or
// whose deletion has begun.
func (h *Handler) codingAdd(ctx context.Context, projectID string, fn func(ctx context.Context) error) error {
	return h.codingLocked(ctx, projectID, func(ctx context.Context, p *Project) error {
		if err := refuseNewUsage(p); err != nil {
			return err
		}
		return fn(ctx)
	})
}

// codingRoom refuses one more turn, and one more task, over the project's limits. Call it in codingAdd.
func (h *Handler) codingRoom(ctx context.Context, projectID string, newTask bool) error {
	all, running, err := h.coding.store.Counts(ctx, projectID)
	switch {
	case err != nil:
		return err
	case newTask && all >= codingMaxTasks:
		return conflict(fmt.Sprintf("This project has %d coding tasks, which is the limit. Delete one first", codingMaxTasks))
	case running >= codingMaxRunning:
		return conflict(fmt.Sprintf("%d coding tasks of this project are running, which is the limit. Wait for one to end, or stop it", codingMaxRunning))
	}
	return nil
}

func validCodingText(text string) error {
	if strings.TrimSpace(text) == "" || len(text) > codingMaxText || strings.ContainsRune(text, 0) {
		return httpx.BadRequest(fmt.Sprintf("text: write 1 to %d bytes of text", codingMaxText))
	}
	return nil
}

// codingTitle is the first line of the text, also when that is blank: the title is not encrypted, the rest of the text is.
func codingTitle(text string) string {
	line := text
	if i := strings.IndexAny(text, "\n\v\f\r\u0085\u2028\u2029"); i >= 0 {
		line = text[:i]
	}
	line = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, line))
	if runes := []rune(line); len(runes) > 80 {
		line = string(runes[:80])
	}
	return cmp.Or(line, "Coding task")
}

// codingKeyFits checks that agent, kind of key and model go together. Call it in codingAdd: until then the key can be deleted.
func (h *Handler) codingKeyFits(ctx context.Context, projectID, keyID string, a coding.Agent, model string) (kind string, err error) {
	if err := coding.ValidModel(a.ID, model); err != nil {
		return "", httpx.BadRequest("model: " + err.Error())
	}
	kind, err = h.coding.store.KeyKind(ctx, projectID, keyID)
	switch {
	case errors.Is(err, coding.ErrNotFound):
		return "", httpx.BadRequest("keyId: this project has no such key")
	case err != nil:
		return "", err
	case !slices.Contains(a.Keys, kind):
		return "", httpx.BadRequest("keyId: " + a.Title + " cannot use a key of this kind")
	case a.ModelRequired && !strings.HasPrefix(model, kind+"/"): // the vendor in front of the model is the one that gets the key
		return "", httpx.BadRequest("model: with this key the model must begin with " + kind + "/")
	}
	return kind, nil
}

// codingUsage refuses a turn on a provider that cannot run the agent or may start nothing for the project now.
func (h *Handler) codingUsage(ctx context.Context, p *Project, serviceID string, a coding.Agent) error {
	noAgent := conflict(a.Title + " is not offered at the location of this project")
	if serviceID == "" || !p.HasService(serviceID) {
		return noAgent
	}
	es, err := h.esSvc.Get(ctx, serviceID)
	if errors.Is(err, externalservice.ErrNotFound) {
		return noAgent
	}
	if err != nil {
		return err
	}
	if err := requireOffer(es, "sandbox"); err != nil { // every turn orders a new sandbox
		return err
	}
	if err := h.sandboxUsageGate(ctx, p, es); err != nil {
		return err
	}
	if !codingLive(es) || !codingHasAgent(es, a) {
		return noAgent
	}
	return nil
}

func (h *Handler) codingTaskCreate(w http.ResponseWriter, r *http.Request, u *user.User, p *Project) error {
	ctx, store := r.Context(), h.coding.store
	key := r.Header.Get(IdempotencyKeyHeader)
	if len(r.Header.Values(IdempotencyKeyHeader)) != 1 || !validIdempotencyKey(key) {
		return httpx.BadRequest("A start needs an Idempotency-Key of 1 to 255 printable ASCII characters without spaces. Send the same one with a retry")
	}
	in := codingStart{Minutes: codingMinutes} // stays when the body has none
	if err := codingDecode(w, r, &in); err != nil {
		return err
	}
	if err := validCodingText(in.Text); err != nil {
		return err
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	startKey := idempotencyID(p.ID, httpx.RC(ctx), key)
	// A repeat gets its task whatever changed since: a limit, the key, the repository or the billing.
	replay := func(ctx context.Context) (*coding.Task, error) {
		t, err := store.Started(ctx, p.ID, startKey, body)
		if errors.Is(err, coding.ErrStartKey) {
			err = conflict("This Idempotency-Key was used with a different request")
		}
		return t, err
	}
	old, err := replay(ctx)
	if err != nil {
		return err
	}
	var t *coding.Task
	var kind string
	if old == nil {
		var agent coding.Agent
		if t, agent, err = h.codingNewTask(r, p, in); err != nil {
			return err
		}
		t.CreatedBy, t.StartKey = u.Sub, startKey
		if err := h.codingAdd(ctx, p.ID, func(ctx context.Context) error {
			if old, err = replay(ctx); err != nil || old != nil {
				return err
			}
			if err := h.codingRoom(ctx, p.ID, true); err != nil {
				return err
			}
			if kind, err = h.codingKeyFits(ctx, p.ID, t.KeyID, agent, t.Model); err != nil {
				return err
			}
			if err := store.Create(ctx, t, body, []byte(in.Text)); err != nil {
				return err
			}
			return h.queueCodingTurn(ctx, t)
		}); err != nil {
			return err
		}
	}
	if old != nil {
		w.Header().Set(IdempotencyReplayedHeader, "true")
		return h.answerCodingTask(ctx, w, old)
	}
	h.codingAudit(u, p, "CODING_TASK_CREATE", map[string]any{"taskId": t.ID, "agent": t.Agent, "keyId": t.KeyID, "keyKind": kind})
	return h.answerCodingTask(ctx, w, t)
}

// codingNewTask checks a start against what the project has now, except for the key.
func (h *Handler) codingNewTask(r *http.Request, p *Project, in codingStart) (*coding.Task, coding.Agent, error) {
	ctx := r.Context()
	agent, ok := coding.AgentByID(in.Agent)
	if !ok {
		return nil, agent, httpx.BadRequest("agent: choose one of the agents in the options")
	}
	if in.Minutes < codingMinMinutes || in.Minutes > codingMaxMinutes {
		return nil, agent, httpx.BadRequest(fmt.Sprintf("minutes: choose %d to %d", codingMinMinutes, codingMaxMinutes))
	}
	if !validSourceBranch(in.Branch) {
		return nil, agent, httpx.BadRequest("branch: give the name of a branch")
	}
	named := r.Clone(ctx)
	if in.ServiceID != "" {
		named.Header.Set("x-service-id", in.ServiceID)
	}
	place, err := h.sandboxPlace(named, p, agent.Title, func(es *externalservice.ExternalService) bool { return codingHasAgent(es, agent) })
	if err != nil {
		return nil, agent, err
	}
	if in.ServiceID != "" && place != in.ServiceID {
		return nil, agent, httpx.BadRequest("serviceId: choose one of the places in the options")
	}
	if err := h.codingUsage(ctx, p, place, agent); err != nil {
		return nil, agent, err
	}
	source, err := h.codingSource(ctx, p.ID, in.RepositoryID)
	if errors.Is(err, errCodingNoGrant) {
		return nil, agent, httpx.BadRequest("repositoryId: this repository is not connected to the project")
	}
	if err != nil {
		return nil, agent, err
	}
	return &coding.Task{ProjectID: p.ID, ServiceID: place, Title: codingTitle(in.Text), Agent: agent.ID, Model: in.Model, KeyID: in.KeyID,
		RepositoryID: source.repo.ID, Repository: source.repo.FullName, Branch: in.Branch, Minutes: in.Minutes}, agent, nil
}

// codingMayFollow says why a task takes no message for its turn now.
func codingMayFollow(t *coding.Task, turn int) error {
	switch {
	case t.Publishing():
		return codingTaskErr(coding.ErrPublishing)
	case t.State == coding.Published:
		return conflict("This task is published. Start a new one")
	case t.Unfinished():
		return conflict("The agent is still working. Wait for the end of the run, or stop it")
	case t.Turn != turn:
		return conflict("The task has a newer turn. Reload it first")
	case t.Turn >= codingMaxTurns:
		return conflict(fmt.Sprintf("This task has %d turns, which is the limit. Start a new one", codingMaxTurns))
	case t.SandboxID != "":
		return conflict("The sandbox of the last run is still being removed. Try again in a moment").WithRetryAfter(10)
	}
	return nil
}

func (h *Handler) codingTaskMessage(w http.ResponseWriter, r *http.Request, u *user.User, p *Project) error {
	ctx, store := r.Context(), h.coding.store
	t, err := store.Task(ctx, p.ID, chi.URLParam(r, "task"))
	if err != nil {
		return codingTaskErr(err)
	}
	var in struct {
		Turn  int    `json:"turn"`
		Text  string `json:"text"`
		KeyID string `json:"keyId"`
	}
	if err := codingDecode(w, r, &in); err != nil {
		return err
	}
	if err := validCodingText(in.Text); err != nil {
		return err
	}
	if err := codingMayFollow(t, in.Turn); err != nil {
		return err
	}
	agent, ok := coding.AgentByID(t.Agent)
	if !ok {
		return conflict("The agent of this task is not offered any more. Start a new task")
	}
	keyID := cmp.Or(in.KeyID, t.KeyID)
	var kind string
	if err := h.codingUsage(ctx, p, t.ServiceID, agent); err != nil {
		return err
	}
	if err := h.codingAdd(ctx, p.ID, func(ctx context.Context) error {
		if err := h.codingRoom(ctx, p.ID, false); err != nil {
			return err
		}
		if kind, err = h.codingKeyFits(ctx, p.ID, keyID, agent, t.Model); err != nil {
			return err
		}
		t, err = store.Change(ctx, p.ID, t.ID, func(ctx context.Context, t *coding.Task) error {
			if err := codingMayFollow(t, in.Turn); err != nil {
				return err
			}
			t.Turn++
			t.State, t.Reason, t.KeyID, t.StartedBy = coding.Queued, "", keyID, u.Sub
			t.Dispatched, t.StopAsked, t.Deadline, t.StartSeconds, t.RunMinutes = false, false, nil, 0, 0
			if err := store.PutText(ctx, p.ID, t.ID, t.Turn, coding.TextMessage, []byte(in.Text)); err != nil {
				return err
			}
			return h.queueCodingTurn(ctx, t)
		})
		return codingTaskErr(err)
	}); err != nil {
		return err
	}
	h.codingAudit(u, p, "CODING_TASK_MESSAGE", map[string]any{"taskId": t.ID, "turn": t.Turn, "agent": t.Agent, "keyId": t.KeyID, "keyKind": kind})
	return h.answerCodingTask(ctx, w, t)
}

// --- ending ---

func (h *Handler) codingTaskStop(w http.ResponseWriter, r *http.Request, u *user.User, p *Project) error {
	if err := codingNoBody(w, r); err != nil {
		return err
	}
	var asked bool
	t, err := h.coding.store.Change(r.Context(), p.ID, chi.URLParam(r, "task"), func(_ context.Context, t *coding.Task) error {
		_, asked = t.AskStop()
		return nil
	})
	if err != nil {
		return codingTaskErr(err)
	}
	if asked {
		h.codingStopAudit(u, p, t)
	}
	return h.answerCodingTask(r.Context(), w, t)
}

func (h *Handler) codingStopAudit(u *user.User, p *Project, t *coding.Task) {
	h.codingAudit(u, p, "CODING_TASK_STOP", map[string]any{"taskId": t.ID, "turn": t.Turn, "agent": t.Agent})
}

func (h *Handler) codingTaskDelete(w http.ResponseWriter, r *http.Request, u *user.User, p *Project) error {
	if err := codingNoBody(w, r); err != nil {
		return err
	}
	t, removed, asked, err := h.coding.store.Remove(r.Context(), p.ID, chi.URLParam(r, "task"))
	if err != nil {
		return codingTaskErr(err)
	}
	if asked {
		h.codingStopAudit(u, p, t)
	}
	if !removed {
		return conflict("The task is stopping. Delete it again in a moment").WithRetryAfter(10)
	}
	h.codingAudit(u, p, "CODING_TASK_DELETE", map[string]any{"taskId": t.ID})
	httpx.Empty(w)
	return nil
}
