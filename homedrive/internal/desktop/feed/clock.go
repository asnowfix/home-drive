package feed

import "time"

// Timer is the part of *time.Timer the feed uses.
type Timer interface {
	Stop() bool
}

// Clock abstracts time so tests drive the coalescing window, the activity
// ticker and the long-poll deadline without sleeping.
type Clock interface {
	Now() time.Time
	// AfterFunc runs f in its own goroutine once d has elapsed.
	AfterFunc(d time.Duration, f func()) Timer
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) AfterFunc(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }
