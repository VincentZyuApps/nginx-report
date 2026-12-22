package main

import (
	"container/list"
	"errors"
	"sync"
	"time"
)

var errBusy = errors.New("server busy, retry later")
var errTimeout = errors.New("report computation timed out")
var errCanceled = errors.New("request canceled")

// flight 合并相同 key 的并发计算（singleflight 语义）。
// owner 执行计算；等待者各自可取消，不影响共享结果。
type flight struct {
	done chan struct{}
}

type flightGroup struct {
	mu      sync.Mutex
	entries map[string]*flight
}

func newFlightGroup() *flightGroup {
	return &flightGroup{entries: map[string]*flight{}}
}

// start 返回 (现有任务, true) 或 (新任务, false)。新任务由调用方完成后 finish。
func (g *flightGroup) start(key string) (*flight, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f, ok := g.entries[key]; ok {
		return f, true
	}
	f := &flight{done: make(chan struct{})}
	g.entries[key] = f
	return f, false
}

func (g *flightGroup) finish(key string, f *flight) {
	g.mu.Lock()
	close(f.done)
	if g.entries[key] == f {
		delete(g.entries, key)
	}
	g.mu.Unlock()
}

// sem 是带等待上限的信号量：acquire 超过容量立即返回 errBusy。
type sem struct {
	mu    sync.Mutex
	cur   int
	cap   int
	wait  list.List // of chan struct{}
	queue int
	maxQ  int
}

func newSem(capacity, maxQueue int) *sem { return &sem{cap: capacity, maxQ: maxQueue} }

// acquire 成功返回 release 函数；队列满或超时返回错误。
func (s *sem) acquire(timeout time.Duration) (func(), error) {
	s.mu.Lock()
	if s.cur < s.cap {
		s.cur++
		s.mu.Unlock()
		return s.release, nil
	}
	if s.queue >= s.maxQ {
		s.mu.Unlock()
		return nil, errBusy
	}
	ch := make(chan struct{}, 1)
	el := s.wait.PushBack(ch)
	s.queue++
	s.mu.Unlock()

	var timer *time.Timer
	var timeC <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		timeC = timer.C
	}
	select {
	case <-ch:
		return s.release, nil
	case <-timeC:
		s.mu.Lock()
		s.wait.Remove(el)
		s.queue--
		s.mu.Unlock()
		return nil, errBusy
	}
}

// acquireCtx 同 acquire，但响应 ctx 取消（客户端断开时不再排队）。
func (s *sem) acquireCtx(c *workCtx) (func(), error) {
	s.mu.Lock()
	if s.cur < s.cap {
		s.cur++
		s.mu.Unlock()
		return s.release, nil
	}
	if s.queue >= s.maxQ {
		s.mu.Unlock()
		return nil, errBusy
	}
	ch := make(chan struct{}, 1)
	el := s.wait.PushBack(ch)
	s.queue++
	s.mu.Unlock()

	select {
	case <-ch:
		return s.release, nil
	case <-c.done():
		s.mu.Lock()
		s.wait.Remove(el)
		s.queue--
		s.mu.Unlock()
		return nil, c.err()
	}
}

func (s *sem) release() {
	s.mu.Lock()
	if el := s.wait.Front(); el != nil {
		ch := s.wait.Remove(el).(chan struct{})
		s.queue--
		s.mu.Unlock()
		ch <- struct{}{}
		return
	}
	s.cur--
	s.mu.Unlock()
}

// workCtx 携带超时与手动取消，供报表计算链路检查。
type workCtx struct {
	doneCh chan struct{}
	once   sync.Once
}

func newWorkCtx(timeout time.Duration) *workCtx {
	c := &workCtx{doneCh: make(chan struct{})}
	if timeout > 0 {
		time.AfterFunc(timeout, func() { c.cancel() })
	}
	return c
}

func (c *workCtx) cancel() { c.once.Do(func() { close(c.doneCh) }) }

func (c *workCtx) done() <-chan struct{} { return c.doneCh }

// err 返回取消原因；未取消返回 nil。
func (c *workCtx) err() error {
	select {
	case <-c.doneCh:
		return errCanceled
	default:
		return nil
	}
}

// check 在计算循环中周期调用；超时与取消均视为中断。
func (c *workCtx) check() error { return c.err() }
