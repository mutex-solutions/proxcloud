package httpx

import (
	"sync"
	"time"
)

// limiterKeys caps the keys a Limiter remembers; past it they are all forgotten at once.
const limiterKeys = 50000

// Limiter is a fixed window of time per key.
// ponytail: per replica, so the effective limit is limit*replicas; a shared store if abuse shows up.
type Limiter struct {
	mu    sync.Mutex
	limit int
	every time.Duration
	hits  map[string]*window
}

type window struct {
	start time.Time
	n     int
}

// NewLimiter allows perMinute calls a minute per key.
func NewLimiter(perMinute int) *Limiter { return NewLimiterPer(perMinute, time.Minute) }

// NewLimiterPer allows limit calls per key in each window of the length every.
func NewLimiterPer(limit int, every time.Duration) *Limiter {
	return &Limiter{limit: limit, every: every, hits: map[string]*window{}}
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
	if w == nil || now.Sub(w.start) >= l.every {
		l.hits[key] = &window{start: now, n: 1}
		return true
	}
	w.n++
	return w.n <= l.limit
}
