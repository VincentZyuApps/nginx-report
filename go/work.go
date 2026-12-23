package main

import (
	"context"
	"sync"
	"time"
)

// One slot per admitted request, including waiters. Never hand a token to
// a particular waiter: cancellation cannot lose or double-release it.
type sem struct{ workers, admitted chan struct{} }

func newSem(workers, queue int) *sem {
	return &sem{make(chan struct{}, workers), make(chan struct{}, workers+queue)}
}
func (s *sem) acquire(ctx context.Context, timeout time.Duration) (func(), bool) {
	select {
	case s.admitted <- struct{}{}:
	default:
		return nil, false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	release := func() { <-s.workers; <-s.admitted }
	select {
	case s.workers <- struct{}{}:
		if ctx.Err() != nil {
			release()
			return nil, false
		}
		return release, true
	case <-ctx.Done():
	case <-timer.C:
	}
	<-s.admitted
	return nil, false
}

// Waiters own their deadlines. A cancelled owner hands off to a live waiter.
type flight[T any] struct {
	done   chan struct{}
	result *T
}
type flights[T any] struct{ active sync.Map }

func (g *flights[T]) do(ctx context.Context, key string, run func() *T) *T {
	for ctx.Err() == nil {
		f := &flight[T]{done: make(chan struct{})}
		v, loaded := g.active.LoadOrStore(key, f)
		if !loaded {
			defer close(f.done)
			defer g.active.Delete(key)
			f.result = run()
			return f.result
		}
		other := v.(*flight[T])
		select {
		case <-ctx.Done():
			return nil
		case <-other.done:
			if other.result != nil {
				return other.result
			}
		}
	}
	return nil
}
