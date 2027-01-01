package audit

import (
	"context"
	"net/http"
	"regexp"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Repo backs the auditEvent table (write + cursor-paginated read).
type Repo struct{ col *pgdoc.Store }

func NewRepo(db *pgdoc.DB) *Repo { return &Repo{col: db.C("auditEvent")} }

// Indexes serve the log of an organization, of an account, and the operator's view of a project, each newest first. The
// timestamp is in them for from and to: PostgreSQL looks at it in the index and reads the events of the period only. The
// table can hold millions of events, so pgdoc.BuildIndexes builds them beside the running portal.
var Indexes = []pgdoc.Index{
	{Table: "auditEvent", Name: "organizationId_id", Fields: []pgdoc.IndexField{pgdoc.F("organizationId"), pgdoc.F("_id"), byTime}},
	{Table: "auditEvent", Name: "actorId_id", Fields: []pgdoc.IndexField{pgdoc.F("actor.id"), pgdoc.F("_id"), byTime}},
	{Table: "auditEvent", Name: "projectId_id", Fields: []pgdoc.IndexField{pgdoc.F("projectId"), pgdoc.F("_id"), byTime}},
}

var byTime = pgdoc.IndexField{Field: "timestamp", Kind: pgdoc.KTime}

// queryLimit ends a read of an organization's or an account's log. Filters that match nothing read all its events: three
// seconds for a million of them, in which everybody else's requests are slower.
const queryLimit = 10 * time.Second

// ErrTooSlow is the answer after queryLimit. A shorter period helps: it limits what is read (Indexes).
var ErrTooSlow = httpx.NewError(http.StatusUnprocessableEntity, http.StatusUnprocessableEntity,
	"The search in the audit log took too long. Choose a shorter period with from and to, or fewer filters")

// find is col.Find, for the log of an organization or an account within queryLimit. An operator's reads have no limit.
func (r *Repo) find(ctx context.Context, f Filter, q pgdoc.M, docs *[]AuditEvent, opts ...pgdoc.FindOpt) error {
	if f.Operator || f.OrganizationID == "" && f.ActorID == "" {
		return r.col.Find(ctx, q, docs, opts...)
	}
	limited, cancel := context.WithTimeout(ctx, queryLimit)
	defer cancel()
	err := r.col.Find(limited, q, docs, opts...)
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		return ErrTooSlow
	}
	return err
}

// Insert persists an event, stamping the timestamp on write.
func (r *Repo) Insert(ctx context.Context, ev AuditEvent) error {
	now := time.Now().UTC()
	ev.Timestamp = &now
	_, err := r.col.InsertOne(ctx, ev)
	return err
}

// Filter mirrors AuditQueryFilter (the AND-combined query fields).
type Filter struct {
	OrganizationID   string
	ProjectID        string
	ActorID          string
	RequestInterface string
	// A non-nil allowlist further restricts the interface; an empty list matches nothing.
	RequestInterfaces []string
	EventContext      string
	ResourceType      string
	ResourceID        string
	Action            string
	Outcome           string
	From              *time.Time
	To                *time.Time
	Search            string
	// Operator keeps AuditEvent.InternalReason and AuditActor.Role in the answer. Not a criterion: the organization and account readers
	// leave it false, so a reader added later does not show a tenant a backend's error.
	Operator bool
}

// redact takes out of docs what f's reader must not see.
func (f Filter) redact(docs []AuditEvent) {
	if f.Operator {
		return
	}
	for i := range docs {
		docs[i].InternalReason = ""
		if docs[i].Actor != nil {
			docs[i].Actor.Role = ""
		}
	}
}

func (f Filter) criteria() pgdoc.M {
	m := pgdoc.M{}
	if f.RequestInterfaces != nil {
		allowed := pgdoc.M{"$in": f.RequestInterfaces}
		if f.RequestInterface != "" {
			allowed["$eq"] = f.RequestInterface
		}
		m["requestInterface"] = allowed
	} else if f.RequestInterface != "" {
		m["requestInterface"] = f.RequestInterface
	}
	if f.EventContext != "" {
		m["eventContext"] = f.EventContext
	}
	if f.OrganizationID != "" {
		m["organizationId"] = f.OrganizationID
	}
	if f.ProjectID != "" {
		m["projectId"] = f.ProjectID
	}
	if f.ActorID != "" {
		m["actor.id"] = f.ActorID
	}
	if f.ResourceType != "" {
		m["resourceType"] = f.ResourceType
	}
	if f.ResourceID != "" {
		m["resourceId"] = f.ResourceID
	}
	if f.Action != "" {
		m["action"] = f.Action
	}
	if f.Outcome != "" {
		m["outcome"] = f.Outcome
	}
	if f.From != nil || f.To != nil {
		ts := pgdoc.M{}
		bound := func(t time.Time) any {
			if f.OrganizationID == "" && f.ActorID == "" && f.ProjectID == "" {
				return t // no index holds it then
			}
			return pgdoc.IndexedTime(t)
		}
		if f.From != nil {
			ts["$gte"] = bound(*f.From)
		}
		if f.To != nil {
			ts["$lte"] = bound(*f.To)
		}
		m["timestamp"] = ts
	}
	if f.Search != "" {
		esc := regexp.QuoteMeta(f.Search)
		m["$or"] = []pgdoc.M{
			{"resourceDisplayName": pgdoc.M{"$regex": esc, "$options": "i"}},
			{"actor.displayName": pgdoc.M{"$regex": esc, "$options": "i"}},
			{"resourceId": pgdoc.M{"$regex": esc, "$options": "i"}},
		}
	}
	return m
}

// Query runs a cursor-paginated query (sort _id DESC): forward via `after`
// (_id < cursor), backward via `before` (_id > cursor, fetched ASC then reversed).
// Returns events + next/prev markers. Ids are time-prefixed, so id order ≈ recency.
func (r *Repo) Query(ctx context.Context, f Filter, after, before string, limit int) ([]AuditEvent, *string, *string, error) {
	q := f.criteria()
	fetch := int64(limit + 1)

	if before != "" {
		q["_id"] = pgdoc.M{"$gt": before}
		var docs []AuditEvent
		if err := r.find(ctx, f, q, &docs, pgdoc.Sort(pgdoc.Asc("_id")), pgdoc.Limit(fetch)); err != nil {
			return nil, nil, nil, err
		}
		hasMore := len(docs) > limit
		if hasMore {
			docs = docs[:limit] // ascending: the extra row is the last one, farthest from the cursor
		}
		reverse(docs)
		f.redact(docs)
		var prev, next *string
		if hasMore && len(docs) > 0 {
			prev = &docs[0].ID
		}
		if len(docs) > 0 {
			next = &docs[len(docs)-1].ID
		}
		return docs, next, prev, nil
	}

	if after != "" {
		q["_id"] = pgdoc.M{"$lt": after}
	}
	var docs []AuditEvent
	if err := r.find(ctx, f, q, &docs, pgdoc.Sort(pgdoc.Desc("_id")), pgdoc.Limit(fetch)); err != nil {
		return nil, nil, nil, err
	}
	var next, prev *string
	if len(docs) > limit {
		next = &docs[limit-1].ID
		docs = docs[:limit]
	}
	if after != "" && len(docs) > 0 {
		prev = &docs[0].ID
	}
	f.redact(docs)
	return docs, next, prev, nil
}

// QueryAll returns all events matching the filter (sort _id DESC), capped at limit — backs the
// admin audit export (limit 10000).
func (r *Repo) QueryAll(ctx context.Context, f Filter, limit int) ([]AuditEvent, error) {
	out := []AuditEvent{}
	if err := r.find(ctx, f, f.criteria(), &out, pgdoc.Sort(pgdoc.Desc("_id")), pgdoc.Limit(int64(limit))); err != nil {
		return nil, err
	}
	f.redact(out)
	return out, nil
}

func reverse(s []AuditEvent) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}
