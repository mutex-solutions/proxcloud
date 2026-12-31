package client

// objectstore_access.go — what a bucket gives to somebody without a key. The answer comes from the whole policy (and the
// bucket ACL on a store that has one), whoever wrote it: a customer can publish a bucket with any S3 client, and a bucket
// that the internet can read must never be reported as private.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// States of BucketAccess. AccessCustom is a policy that cannot be judged for sure (conditions, NotPrincipal, NotAction,
// patterns in a principal), or that gives everybody an action other than read, list and write: the bucket may be public.
const (
	AccessPrivate = "private"
	AccessPublic  = "public"
	AccessCustom  = "custom"
)

// BucketAccess says what a caller without a key can do with a bucket. Read, List and Write are "no", "maybe" or "yes".
type BucketAccess struct {
	State string `json:"state"`
	Read  string `json:"read"`
	List  string `json:"list"`
	Write string `json:"write"`
	// Statements names what gives, or may give, something without a key. Making the bucket private takes it out.
	Statements []string `json:"statements"`
}

// Public is true for everything that is not proven private.
func (a BucketAccess) Public() bool { return a.State != AccessPrivate }

// ErrBucketStillPublic is the answer to "make private" when the policy read back afterwards is not private.
var ErrBucketStillPublic = errors.New("the bucket may still be public")

type verdict int

const (
	no verdict = iota
	maybe
	yes
)

func (v verdict) String() string { return [...]string{"no", "maybe", "yes"}[v] }

type accessAction struct {
	kind   int // 0 read, 1 list, 2 write
	name   string
	object bool // the resource is an object, else the bucket
}

// accessActions are the actions the three answers rest on. An action given to everybody that is not here makes the state
// custom, so a new or rare action is never overlooked.
var accessActions = []accessAction{
	{0, "s3:getobject", true}, {0, "s3:getobjectversion", true},
	{1, "s3:listbucket", false}, {1, "s3:listbucketversions", false},
	{2, "s3:putobject", true}, {2, "s3:deleteobject", true}, {2, "s3:deleteobjectversion", true}, {2, "s3:putobjectacl", true},
	{2, "s3:putbucketpolicy", false}, {2, "s3:putbucketacl", false}, {2, "s3:deletebucket", false},
}

// accessStmt is a policy statement as far as it concerns a caller without a key.
type accessStmt struct {
	deny      bool
	who       verdict  // does it apply to such a caller
	actions   []string // lower case; nil = not known
	resources []string // nil = not known
}

func parseAccessStmt(raw json.RawMessage) accessStmt {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return accessStmt{who: maybe}
	}
	var effect string
	_ = json.Unmarshal(m["Effect"], &effect)
	s := accessStmt{deny: strings.EqualFold(effect, "Deny"), who: principalIsAnyone(m["Principal"])}
	limit := yes
	if effect != "Allow" && effect != "Deny" {
		limit = maybe
	}
	for k, v := range m {
		switch k {
		case "Sid", "Effect", "Principal", "Action", "Resource":
		case "Condition":
			if c := strings.TrimSpace(string(v)); c != "null" && c != "{}" {
				limit = maybe
			}
		case "NotAction", "NotResource":
			limit = maybe
		default: // NotPrincipal, or a key this code does not know
			s.who, limit = maybe, maybe
		}
	}
	s.who = min(s.who, limit)
	for _, a := range stringOrList(m["Action"]) {
		s.actions = append(s.actions, strings.ToLower(a))
	}
	s.resources = stringOrList(m["Resource"])
	return s
}

// stringOrList reads the two forms a policy element may have. nil = absent or something else.
func stringOrList(raw json.RawMessage) []string {
	var one string
	if json.Unmarshal(raw, &one) == nil && one != "" {
		return []string{one}
	}
	var list []string
	_ = json.Unmarshal(raw, &list)
	return list
}

// principalIsAnyone reports whether a Principal covers a caller without a key.
func principalIsAnyone(raw json.RawMessage) verdict {
	if names := stringOrList(raw); len(names) > 0 {
		return namesAnyone(names)
	}
	var kinds map[string]json.RawMessage
	if json.Unmarshal(raw, &kinds) != nil || len(kinds) == 0 {
		return maybe
	}
	out := no
	for kind, v := range kinds {
		got := maybe
		if names := stringOrList(v); len(names) > 0 {
			got = namesAnyone(names)
		}
		if kind != "AWS" {
			got = min(got, maybe)
		}
		out = max(out, got)
	}
	return out
}

func namesAnyone(names []string) verdict {
	out := no
	for _, n := range names {
		switch {
		case n == "*":
			return yes
		// Ceph calls a caller without a key the user "anonymous", and puts it in the account with the empty name.
		case n == "", strings.ContainsAny(n, "*?$"), strings.HasSuffix(n, "::root"), n[strings.LastIndexAny(n, "/:")+1:] == "anonymous":
			out = maybe
		}
	}
	return out
}

// globMatch matches a policy pattern, whose * also covers a slash.
func globMatch(pattern, s string) bool {
	ok, err := regexp.MatchString("(?s)^"+strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(pattern))+"$", s)
	return ok && err == nil
}

// objectsCovered says whether a resource pattern covers no object of the bucket, some (maybe) or every one (yes).
func objectsCovered(pattern, bucket string) verdict {
	prefix := bucket + "/"
	for i := range len(prefix) {
		if i == len(pattern) {
			return no
		}
		if pattern[i] == '*' {
			prefix = prefix[:i]
			break
		}
		if pattern[i] != '?' && pattern[i] != prefix[i] {
			return no
		}
	}
	if rest := pattern[len(prefix):]; rest != "" && strings.Trim(rest, "*") == "" {
		return yes
	}
	return maybe
}

// covers says whether the statement's resources hold the bucket itself, or its objects. An Allow on some objects opens
// the bucket; a Deny on some objects does not close it.
func (s accessStmt) covers(bucket string, object bool) verdict {
	if s.resources == nil {
		return maybe
	}
	out := no
	for _, r := range s.resources {
		if strings.HasPrefix(r, "arn:") {
			parts := strings.SplitN(r, ":", 6)
			if len(parts) < 6 {
				out = max(out, maybe)
				continue
			}
			r = parts[5]
		}
		objects := objectsCovered(r, bucket)
		got := objects
		switch {
		case strings.Contains(r, "$"): // a policy variable
			got = maybe
		case !object && globMatch(r, bucket):
			got = yes
		case !object: // a store may take "bucket/*" for the bucket too
			got = min(objects, maybe)
		case !s.deny && objects == maybe:
			got = yes
		}
		out = max(out, got)
	}
	return out
}

func (s accessStmt) allowsAction(name string) verdict {
	if s.actions == nil {
		return maybe
	}
	for _, a := range s.actions {
		if globMatch(a, name) {
			return yes
		}
	}
	return no
}

// gives reports whether an Allow statement gives, or may give, a caller without a key anything on the bucket.
func (s accessStmt) gives(bucket string) bool {
	return !s.deny && s.who != no && max(s.covers(bucket, true), s.covers(bucket, false)) != no
}

// unlisted reports whether the statement gives more than accessActions. A pattern and a NotAction always do.
func (s accessStmt) unlisted() bool {
	for _, a := range s.actions {
		if !slices.ContainsFunc(accessActions, func(p accessAction) bool { return p.name == a }) {
			return true
		}
	}
	return s.actions == nil
}

// judgeAccess weighs every statement: an Allow opens unless a Deny that certainly applies closes it.
func judgeAccess(bucket string, stmts []json.RawMessage) BucketAccess {
	parsed := make([]accessStmt, len(stmts))
	names := []string{}
	state := no
	for i, raw := range stmts {
		parsed[i] = parseAccessStmt(raw)
		if parsed[i].gives(bucket) {
			names = append(names, stmtName(raw, i))
			if parsed[i].unlisted() {
				state = maybe
			}
		}
	}
	var can [3]verdict
	for _, a := range accessActions {
		allow, deny := no, no
		for _, s := range parsed {
			got := min(s.who, s.allowsAction(a.name), s.covers(bucket, a.object))
			if s.deny {
				deny = max(deny, got)
			} else {
				allow = max(allow, got)
			}
		}
		can[a.kind] = max(can[a.kind], min(allow, yes-deny))
	}
	state = max(state, can[0], can[1], can[2])
	return BucketAccess{
		State: [...]string{AccessPrivate, AccessCustom, AccessPublic}[state],
		Read:  can[0].String(), List: can[1].String(), Write: can[2].String(), Statements: names,
	}
}

func stmtName(raw json.RawMessage, i int) string {
	if sid := sidOf(raw); sid != "" {
		return sid
	}
	return fmt.Sprintf("statement %d (no Sid)", i+1)
}

// aclStmts reads the bucket ACL as statements, so one judge weighs both. A group grant is the only one that reaches a
// caller without a key.
func (b *cephBackend) aclStmts(ctx context.Context, bucket string) ([]json.RawMessage, error) {
	out, err := b.s3.GetBucketAcl(ctx, &s3.GetBucketAclInput{Bucket: &bucket})
	if err != nil {
		return nil, err
	}
	actions := map[s3types.Permission][]string{
		s3types.PermissionRead:        {"s3:ListBucket"},
		s3types.PermissionWrite:       {"s3:PutObject", "s3:DeleteObject"},
		s3types.PermissionReadAcp:     {"s3:GetBucketAcl"},
		s3types.PermissionWriteAcp:    {"s3:PutBucketAcl"},
		s3types.PermissionFullControl: {"s3:*"},
	}
	var stmts []json.RawMessage
	for _, g := range out.Grants {
		if g.Grantee == nil || g.Grantee.URI == nil || !strings.HasSuffix(*g.Grantee.URI, "/global/AllUsers") {
			continue
		}
		stmts = append(stmts, mustRaw(policyStmt{
			Sid: "bucket ACL (" + string(g.Permission) + " for everybody)", Effect: "Allow", Principal: principalAnyone(),
			Action: rawJSONList(actions[g.Permission]...), Resource: rawJSONList("arn:aws:s3:::"+bucket, b.bucketARN(bucket)),
		}))
	}
	return stmts, nil
}

// BucketAccess says what a caller without a key can do with the bucket. An error means not known, never private.
func (b *cephBackend) BucketAccess(ctx context.Context, bucket string) (BucketAccess, error) {
	doc, err := b.getPolicyDoc(ctx, bucket)
	if err != nil {
		return BucketAccess{}, err
	}
	if b.ignoresACL {
		return judgeAccess(bucket, doc.Statement), nil
	}
	acl, err := b.aclStmts(ctx, bucket)
	if err != nil {
		return BucketAccess{}, err
	}
	return judgeAccess(bucket, append(doc.Statement, acl...)), nil
}
