package httpx

import (
	"sync"
	"time"
)

// limiterKeys caps the keys a Limiter remembers; past it they are all forgotten at once.
const limiterKeys = 50000

// Limiter is a fixed window of one minute per key.
// ponytail: per replica, so the effective limit is limit*replicas; a shared store if abuse shows up.
type Limiter struct {
	mu    sync.Mutex
	limit int
	hits  map[string]*window
}

type window struct {
	start time.Time
	n     int
}

// NewLimiter allows perMinute calls a minute per key.
func NewLimiter(perMinute int) *Limiter {
	return &Limiter{limit: perMinute, hits: map[string]*window{}}
}

// Allow counts one call of key and reports whether it is within the limit.
func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.hits) > limiterKeys {
		l.hits = map[string]*window{}
	}
	w := l.hits[key]
	if w == nil || now.Sub(w.start) >= time.Minute {
		l.hits[key] = &window{start: now, n: 1}
		return true
	}
	w.n++
	return w.n <= l.limit
}
