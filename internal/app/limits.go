package app

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

type limitEntry struct {
	limiter *rate.Limiter
	seen    time.Time
}

type principalLimits struct {
	mu      sync.Mutex
	entries map[[2]string]limitEntry
	lastGC  time.Time
}

func (l *principalLimits) allow(key [2]string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		l.entries = make(map[[2]string]limitEntry)
	}
	if now.Sub(l.lastGC) >= time.Minute {
		for key, entry := range l.entries {
			if now.Sub(entry.seen) > 10*time.Minute {
				delete(l.entries, key)
			}
		}
		l.lastGC = now
	}
	entry, exists := l.entries[key]
	if !exists {
		if len(l.entries) >= 4096 {
			return false
		}
		entry.limiter = rate.NewLimiter(2, 15)
	}
	entry.seen = now
	l.entries[key] = entry
	return entry.limiter.AllowN(now, 1)
}

func preAuthenticationLimiter() *rate.Limiter {
	return rate.NewLimiter(25, 50)
}
