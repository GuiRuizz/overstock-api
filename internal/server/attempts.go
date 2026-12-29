package server

import (
	"sync"
	"time"
)

const (
	maxAttempts    = 10
	attemptsWindow = 15 * time.Minute
)

// attempts counts recent sign-in attempts per username, whether or not the user exists.
// shortcut: kept in memory, so a restart clears it; move it to the database if several API processes run.
type attempts struct {
	mu   sync.Mutex
	byID map[string]attemptCount
}

type attemptCount struct {
	n     int
	since time.Time
}

// add records an attempt. If there were too many, it returns how long to wait instead.
func (a *attempts) add(username string, now time.Time) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	for name, c := range a.byID {
		if now.Sub(c.since) >= attemptsWindow {
			delete(a.byID, name)
		}
	}
	c, ok := a.byID[username]
	if !ok {
		c.since = now
	}
	if c.n >= maxAttempts {
		return attemptsWindow - now.Sub(c.since)
	}
	c.n++
	a.byID[username] = c
	return 0
}

func (a *attempts) clear(username string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.byID, username)
}
