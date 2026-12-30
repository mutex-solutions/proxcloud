package runners

import "context"

// JIT is memory-only. String, GoString and JSON never expose the encoded config.
type JIT struct {
	ID      int64
	Name    string
	Encoded string `json:"-"`
}

func (JIT) String() string     { return "[runner JIT]" }
func (j JIT) GoString() string { return j.String() }

// Registration is an authoritative observation within the frozen installation,
// organization, group and scale set. Absent requires an exact, complete lookup.
type Registration struct {
	ID                   int64
	Name                 string
	Online, Busy, Absent bool
	StatusKnown          bool // SDK registration presence alone proves neither online nor idle
}
type RunnerRegistrar interface {
	Mint(context.Context, Pool, VM) (JIT, error)
	Observed(context.Context, Pool, VM) (Registration, error)
	Remove(context.Context, Pool, VM) error
}
