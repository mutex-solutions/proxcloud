package kamaji

import (
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// How often a repeated Kubernetes 403 from the later prune pass is logged for one cluster of one provider, and how
// many such clusters its warning state keeps. The state is in process memory only; the oldest entry is evicted at the
// cap, so a warning is delayed, never dropped for good.
const (
	pruneForbiddenWarnEvery = 15 * time.Minute
	pruneForbiddenWarnMax   = 1024
)

type pruneForbiddenWarnEntry struct {
	at         time.Time
	suppressed int
}

type pruneForbiddenWarnTable struct {
	sync.Mutex
	entries map[string]pruneForbiddenWarnEntry
}

// pruneForbiddenWarns is the bounded log throttle of pruneReplaced's 403 warning. Key is serviceID + "/" + clusterID.
var pruneForbiddenWarns = pruneForbiddenWarnTable{entries: map[string]pruneForbiddenWarnEntry{}}

// due reports whether the 403 warning for key may be logged at now, and how many repetitions were suppressed since
// the previous one. A first 403 is emitted at once; the next within pruneForbiddenWarnEvery is counted and suppressed;
// after that interval it is emitted again. A clock that went backwards is due at once rather than suppressing until it
// catches up. When the bounded table is full the oldest entry is evicted first.
func (m *pruneForbiddenWarnTable) due(key string, now time.Time) (bool, int) {
	m.Lock()
	defer m.Unlock()
	if m.entries == nil {
		m.entries = map[string]pruneForbiddenWarnEntry{}
	}
	if e, ok := m.entries[key]; ok {
		if !now.Before(e.at) && now.Sub(e.at) < pruneForbiddenWarnEvery {
			e.suppressed++
			m.entries[key] = e
			return false, 0
		}
		suppressed := e.suppressed
		m.entries[key] = pruneForbiddenWarnEntry{at: now}
		return true, suppressed
	}
	if len(m.entries) >= pruneForbiddenWarnMax {
		var oldest string
		var oldestAt time.Time
		first := true
		for k, e := range m.entries {
			if first || e.at.Before(oldestAt) || (e.at.Equal(oldestAt) && k < oldest) {
				oldest, oldestAt, first = k, e.at, false
			}
		}
		delete(m.entries, oldest)
	}
	m.entries[key] = pruneForbiddenWarnEntry{at: now}
	return true, 0
}

// clear removes key's history after a delete that succeeded, so a later 403 is warned at once. It must not be called
// for a pass that merely did nothing.
func (m *pruneForbiddenWarnTable) clear(key string) {
	m.Lock()
	delete(m.entries, key)
	m.Unlock()
}

// pruneErrorKinds reports whether err (including an errors.Join) contains a Kubernetes 403 and whether it contains any
// other failure. A mixed error is not throttled: other failures are always logged in full.
func pruneErrorKinds(err error) (forbidden, other bool) {
	if err == nil {
		return false, false
	}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		for _, e := range joined.Unwrap() {
			f, o := pruneErrorKinds(e)
			forbidden, other = forbidden || f, other || o
		}
		return forbidden, other
	}
	var ae *kamajik8s.APIError
	if errors.As(err, &ae) && ae.Status == http.StatusForbidden {
		return true, false
	}
	return false, true
}
