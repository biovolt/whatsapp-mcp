package main

import (
	"sync"
	"time"
)

// Limiter is a sliding-log rate limiter, safe for concurrent use.
type Limiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	hits   map[string][]time.Time
}

func NewLimiter(max int, window time.Duration) *Limiter {
	return &Limiter{max: max, window: window, hits: map[string][]time.Time{}}
}

// prune drops hits that left the window and deletes idle keys. Caller holds mu.
func (l *Limiter) prune(now time.Time) {
	for k, ts := range l.hits {
		i := 0
		for i < len(ts) && now.Sub(ts[i]) >= l.window {
			i++
		}
		if i == len(ts) {
			delete(l.hits, k)
		} else if i > 0 {
			l.hits[k] = ts[i:]
		}
	}
}

// check reports whether key may hit now. Caller holds mu and has pruned.
func (l *Limiter) check(key string, now time.Time) (bool, time.Duration) {
	ts := l.hits[key]
	if len(ts) < l.max {
		return true, 0
	}
	return false, ts[len(ts)-l.max].Add(l.window).Sub(now)
}

// Check gives the same answer as Allow but records nothing.
func (l *Limiter) Check(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune(now)
	return l.check(key, now)
}

// Record adds one hit unconditionally.
func (l *Limiter) Record(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune(now)
	l.hits[key] = append(l.hits[key], now)
}

// Allow is Check followed by Record when ok, atomically.
func (l *Limiter) Allow(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune(now)
	ok, retry := l.check(key, now)
	if ok {
		l.hits[key] = append(l.hits[key], now)
	}
	return ok, retry
}
