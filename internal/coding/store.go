package coding

import (
	"cmp"
	"context"
	"crypto/hmac"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	tasksTable = "coding_tasks"
	textsTable = "coding_texts"
	keysTable  = "coding_keys"
)

// Tables hold what the coding tasks of the projects leave, each row with its projectId, in the order of a deletion: a run
// writes its texts while it holds its task's row. They exist only where coding tasks were once switched on.
var Tables = []string{tasksTable, textsTable, keysTable}

// States of a task. The first four are of a turn that has not ended.
const (
	Queued    = "queued"
	Starting  = "starting"
	Working   = "working"
	Saving    = "saving"
	Ready     = "ready"
	Failed    = "failed"
	Stopped   = "stopped"
	Published = "published"
)

// Kinds of a turn's texts.
const (
	TextMessage = "message"
	TextAnswer  = "answer"
	TextPatch   = "patch"
	TextError   = "error"
)

var (
	ErrNotFound   = errors.New("coding task or key not found")
	ErrStartKey   = errors.New("start key was used with a different request")
	ErrPublishing = errors.New("coding task publication in progress")
	ErrKeyInUse   = errors.New("model key is in use by a run")
)

// Task is a row of coding_tasks. The words of the person and of the agent are not in it: see PutText.
type Task struct {
	ID           string      `json:"id"`
	ProjectID    string      `json:"projectId"`
	ServiceID    string      `json:"serviceId"`
	Title        string      `json:"title"`
	Agent        string      `json:"agent"`
	Model        string      `json:"model,omitempty"`
	KeyID        string      `json:"keyId"`
	CreatedBy    string      `json:"createdBy"`
	StartKey     string      `json:"startKey"`
	StartHash    string      `json:"startHash"`
	RepositoryID int64       `json:"repositoryId"`
	Repository   string      `json:"repository"`
	Branch       string      `json:"branch"`
	Base         string      `json:"base,omitempty"`       // commit, read once in the first turn
	Minutes      int         `json:"minutes"`              // as asked for
	RunMinutes   int         `json:"runMinutes,omitempty"` // what the provider's limit leaves of them in this turn
	Turn         int         `json:"turn"`
	State        string      `json:"state"`
	Reason       string      `json:"reason,omitempty"`
	StartedBy    string      `json:"startedBy"` // who sent the last message
	SandboxID    string      `json:"sandboxId,omitempty"`
	StartSeconds int         `json:"startSeconds,omitempty"` // spent on starts of this turn that failed
	Dispatched   bool        `json:"dispatched,omitempty"`
	StopAsked    bool        `json:"stopAsked,omitempty"`
	Deadline     *time.Time  `json:"deadline,omitempty"`
	PollFailedAt *time.Time  `json:"pollFailedAt,omitempty"` // start of consecutive unreadable looks
	Change       *ChangeInfo `json:"change,omitempty"`
	DraftTitle   string      `json:"draftTitle,omitempty"`
	DraftAt      time.Time   `json:"draftAt,omitzero"`  // start of the current publication attempt
	CommitAt     time.Time   `json:"commitAt,omitzero"` // stable across a refusal and a new attempt
	DraftDigest  string      `json:"draftDigest,omitempty"`
	Pull         *PullInfo   `json:"pull,omitempty"`
	CreatedAt    time.Time   `json:"createdAt"`
	UpdatedAt    time.Time   `json:"updatedAt"`
	Revision     int64       `json:"revision"`
}

type ChangeInfo struct {
	Turn    int    `json:"turn"`
	Digest  string `json:"digest"`
	Files   int    `json:"files"`
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
}

type PullInfo struct {
	Number    int    `json:"number"`
	URL       string `json:"url"`
	Branch    string `json:"branch"`
	Commit    string `json:"commit"`
	BaseMoved bool   `json:"baseMoved,omitempty"`
}

// Publishing stays true across retries, until the result of the write is known.
func (t *Task) Publishing() bool { return t.DraftDigest != "" && t.Pull == nil }

var unfinished = []string{Queued, Starting, Working, Saving}

func (t *Task) Unfinished() bool { return slices.Contains(unfinished, t.State) }

// TurnMinutes is the time limit of the present turn. Until its sandbox is ordered that is what was asked for.
func (t *Task) TurnMinutes() int { return cmp.Or(t.RunMinutes, t.Minutes) }

// AskStop says whether a turn or its sandbox is left to stop, and whether this is the first request for it. A turn that no
// run has begun ends at once.
func (t *Task) AskStop() (left, first bool) {
	if !t.Unfinished() && t.SandboxID == "" {
		return false, false
	}
	first, t.StopAsked = !t.StopAsked, true
	if t.State == Queued && t.SandboxID == "" {
		t.State = Stopped
	}
	return true, first
}

// Key is a model key of a project, without its value.
type Key struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	CreatedAt time.Time `json:"createdAt"`
}

type sealed struct {
	SealedBy string `json:"sealedBy"` // id of the encryption key
	Sealed   []byte `json:"sealed"`
}

type keyRow struct {
	Key
	ProjectID string `json:"projectId"`
	CreatedBy string `json:"createdBy"`
	sealed
}

type textRow struct {
	ProjectID string    `json:"projectId"`
	TaskID    string    `json:"taskId"`
	Turn      int       `json:"turn"`
	Kind      string    `json:"kind"`
	At        time.Time `json:"at"`
	sealed
}

// Store keeps tasks, texts and model keys. Texts and key values are encrypted and bound to their row.
type Store struct {
	db                 *pgdoc.DB
	keys               *textcrypt.BlobKeys
	tasks, texts, vals *pgdoc.Store
}

func NewStore(db *pgdoc.DB, keys *textcrypt.BlobKeys) *Store {
	return &Store{db: db, keys: keys, tasks: db.C(tasksTable), texts: db.C(textsTable), vals: db.C(keysTable)}
}

func (s *Store) Ensure(ctx context.Context) error {
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.db.LockXact(ctx, "coding-schema-v1"); err != nil {
			return err
		}
		for _, table := range Tables {
			if err := s.db.C(table).Ensure(ctx); err != nil {
				return err
			}
		}
		return errors.Join(
			s.tasks.EnsureIndex(ctx, "start", true, pgdoc.F("projectId"), pgdoc.F("startKey")),
			s.texts.EnsureIndex(ctx, "task", false, pgdoc.F("projectId"), pgdoc.F("taskId")),
			s.vals.EnsureIndex(ctx, "project", false, pgdoc.F("projectId")))
	})
}

func aad(parts ...any) []byte {
	b, _ := json.Marshal(parts)
	return b
}

func (s *Store) seal(value, aad []byte) (sealed, error) {
	id, blob, err := s.keys.Seal(value, aad)
	return sealed{id, blob}, err
}

// --- tasks ---

// Started is the task that a request with this start key and body made, nil when there is none.
func (s *Store) Started(ctx context.Context, project, startKey string, body []byte) (*Task, error) {
	var t Task
	ok, err := s.tasks.FindOne(ctx, pgdoc.M{"projectId": project, "startKey": startKey}, &t)
	if err != nil || !ok {
		return nil, err
	}
	by, _, _ := strings.Cut(t.StartHash, ":")
	hash, err := s.startHash(by, body)
	if err != nil {
		return nil, err
	}
	if !hmac.Equal([]byte(hash), []byte(t.StartHash)) {
		return nil, ErrStartKey
	}
	return &t, nil
}

// startHash is keyed: the body has the person's text, and a plain hash would let a reader of the table test guesses.
func (s *Store) startHash(by string, body []byte) (string, error) {
	sum, err := s.keys.Fingerprint(by, append([]byte("coding/start/v1\x00"), body...))
	return by + ":" + hex.EncodeToString(sum), err
}

// Create saves a new task in its first turn, and its message.
func (s *Store) Create(ctx context.Context, t *Task, body, message []byte) error {
	var err error
	if t.StartHash, err = s.startHash(s.keys.ActiveID(), body); err != nil {
		return err
	}
	t.ID, t.Turn, t.State, t.StartedBy = pgdoc.NewID(), 1, Queued, t.CreatedBy
	t.CreatedAt = time.Now().UTC()
	t.UpdatedAt, t.Revision = t.CreatedAt, 1
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := s.tasks.InsertOne(ctx, t); err != nil {
			return err
		}
		return s.PutText(ctx, t.ProjectID, t.ID, t.Turn, TextMessage, message)
	})
}

// Counts are the project's tasks, and those whose turn has not ended.
func (s *Store) Counts(ctx context.Context, project string) (all, running int64, err error) {
	if all, err = s.tasks.Count(ctx, pgdoc.M{"projectId": project}); err == nil {
		running, err = s.tasks.Count(ctx, pgdoc.M{"projectId": project, "state": pgdoc.M{"$in": unfinished}})
	}
	return all, running, err
}

func (s *Store) Tasks(ctx context.Context, project string) ([]Task, error) {
	var tasks []Task
	err := s.tasks.Find(ctx, pgdoc.M{"projectId": project}, &tasks, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime)))
	return tasks, err
}

func (s *Store) Task(ctx context.Context, project, task string) (*Task, error) {
	var t Task
	ok, err := s.tasks.Get(ctx, task, &t)
	if err == nil && (!ok || t.ProjectID != project) {
		err = ErrNotFound
	}
	return &t, err
}

// Change lets fn change the task while its row is locked, in the caller's transaction when there is one. An error of fn
// leaves the task as it was.
func (s *Store) Change(ctx context.Context, project, task string, fn func(ctx context.Context, t *Task) error) (*Task, error) {
	var t Task
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		ok, err := s.tasks.GetForUpdate(ctx, task, &t)
		if err != nil {
			return err
		}
		if !ok || t.ProjectID != project {
			return ErrNotFound
		}
		if err := fn(ctx, &t); err != nil {
			return err
		}
		t.UpdatedAt = time.Now().UTC()
		t.Revision++
		_, err = s.tasks.Replace(ctx, t.ID, &t)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// Remove deletes a task and its texts. While a turn or its sandbox is left it asks for the stop instead: removed is false
// then, and asked says whether this was the first request to stop.
func (s *Store) Remove(ctx context.Context, project, task string) (t *Task, removed, asked bool, err error) {
	err = s.db.WithTx(ctx, func(ctx context.Context) (err error) {
		if t, err = s.Change(ctx, project, task, func(_ context.Context, t *Task) error {
			if t.Publishing() {
				return ErrPublishing
			}
			var left bool
			left, asked = t.AskStop()
			removed = !left
			return nil
		}); err != nil || !removed {
			return err
		}
		if _, err := s.texts.DeleteMany(ctx, pgdoc.M{"projectId": project, "taskId": task}); err != nil {
			return err
		}
		_, err = s.tasks.DeleteByID(ctx, task)
		return err
	})
	if err != nil {
		return nil, false, false, err
	}
	return t, removed, asked, nil
}

// --- texts ---

func textAAD(project, task string, turn int, kind string) []byte {
	return aad("coding/text/v1", project, task, turn, kind)
}

func textID(task string, turn int, kind string) string {
	return string(aad(task, turn, kind))
}

// PutText saves the one text of its kind that a turn has. A run calls it in Change, so that none is left of a task that is
// deleted meanwhile.
func (s *Store) PutText(ctx context.Context, project, task string, turn int, kind string, text []byte) error {
	box, err := s.seal(text, textAAD(project, task, turn, kind))
	if err != nil {
		return err
	}
	return s.texts.Upsert(ctx, textID(task, turn, kind), textRow{project, task, turn, kind, time.Now().UTC(), box})
}

// Text is ErrNotFound when the turn has no text of this kind.
func (s *Store) Text(ctx context.Context, project, task string, turn int, kind string) ([]byte, error) {
	var row textRow
	ok, err := s.texts.Get(ctx, textID(task, turn, kind), &row)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotFound
	}
	return s.keys.Open(row.SealedBy, row.Sealed, textAAD(project, task, turn, kind))
}

// Message is what a person or the agent said in a turn.
type Message struct {
	Turn int       `json:"turn"`
	From string    `json:"from"` // person or agent
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

func (s *Store) Messages(ctx context.Context, project, task string) ([]Message, error) {
	var rows []textRow
	if err := s.texts.Find(ctx, pgdoc.M{"projectId": project, "taskId": task, "kind": pgdoc.M{"$in": []string{TextMessage, TextAnswer}}}, &rows); err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b textRow) int { return cmp.Or(a.Turn-b.Turn, strings.Compare(b.Kind, a.Kind)) })
	out := make([]Message, 0, len(rows))
	for _, row := range rows {
		text, err := s.keys.Open(row.SealedBy, row.Sealed, textAAD(project, task, row.Turn, row.Kind))
		if err != nil {
			return nil, err
		}
		from := "person"
		if row.Kind == TextAnswer {
			from = "agent"
		}
		out = append(out, Message{row.Turn, from, string(text), row.At})
	}
	return out, nil
}

// --- keys ---

func keyAAD(project, id, kind string) []byte { return aad("coding/key/v1", project, id, kind) }

func (s *Store) AddKey(ctx context.Context, project, name, kind, value, by string) (Key, error) {
	k := Key{pgdoc.NewID(), name, kind, time.Now().UTC()}
	box, err := s.seal([]byte(value), keyAAD(project, k.ID, kind))
	if err == nil {
		_, err = s.vals.InsertOne(ctx, keyRow{k, project, by, box})
	}
	return k, err
}

func (s *Store) Keys(ctx context.Context, project string) ([]Key, error) {
	var keys []Key
	err := s.vals.Find(ctx, pgdoc.M{"projectId": project}, &keys, pgdoc.Sort(pgdoc.AscK("createdAt", pgdoc.KTime)))
	return keys, err
}

func (s *Store) key(ctx context.Context, project, key string) (keyRow, error) {
	var row keyRow
	ok, err := s.vals.Get(ctx, key, &row)
	if err == nil && (!ok || row.ProjectID != project) {
		err = ErrNotFound
	}
	return row, err
}

// KeyKind is the kind of a key of the project.
func (s *Store) KeyKind(ctx context.Context, project, key string) (string, error) {
	row, err := s.key(ctx, project, key)
	return row.Kind, err
}

// OpenKey is for the run alone: nothing else needs the value.
func (s *Store) OpenKey(ctx context.Context, project, key string) (kind, value string, err error) {
	row, err := s.key(ctx, project, key)
	if err != nil {
		return "", "", err
	}
	b, err := s.keys.Open(row.SealedBy, row.Sealed, keyAAD(project, key, row.Kind))
	return row.Kind, string(b), err
}

// RemoveKey gives the kind of the key it deleted. It is ErrKeyInUse while a turn with the key is unfinished: what the run
// leaves is saved only after the key's value has been looked for in it. Call it with the project's row locked, as every start
// of a turn does.
func (s *Store) RemoveKey(ctx context.Context, project, key string) (kind string, err error) {
	row, err := s.key(ctx, project, key)
	if err != nil {
		return "", err
	}
	running, err := s.tasks.Count(ctx, pgdoc.M{"projectId": project, "keyId": key, "state": pgdoc.M{"$in": unfinished}})
	if err != nil {
		return "", err
	}
	if running > 0 {
		return "", ErrKeyInUse
	}
	ok, err := s.vals.DeleteOne(ctx, pgdoc.M{"_id": key, "projectId": project})
	if err == nil && !ok {
		err = ErrNotFound
	}
	return row.Kind, err
}
