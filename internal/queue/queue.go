// Package queue виконує завдання одного ключа (сесії) строго по черзі, а різних — паралельно.
package queue

import (
	"runtime/debug"
	"sync"
	"time"

	"termigram-server/internal/logger"
)

type Keyed struct {
	mu      sync.Mutex
	pending map[string][]func() // ключ є, поки його завдання виконує горутина
	wg      sync.WaitGroup
}

func New() *Keyed { return &Keyed{pending: map[string][]func(){}} }

// Do ставить fn у чергу і не блокує.
func (q *Keyed) Do(key string, fn func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	tasks, running := q.pending[key]
	if running {
		q.pending[key] = append(tasks, fn)
		return
	}
	q.pending[key] = nil
	q.wg.Add(1)
	go q.run(key, fn)
}

func (q *Keyed) run(key string, fn func()) {
	defer q.wg.Done()
	for {
		protect(fn)
		q.mu.Lock()
		tasks := q.pending[key]
		if len(tasks) == 0 {
			delete(q.pending, key)
			q.mu.Unlock()
			return
		}
		fn, q.pending[key] = tasks[0], tasks[1:]
		q.mu.Unlock()
	}
}

// Помилка в одному запиті не має зупиняти сервер
func protect(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("[Queue] Panic: %v\n%s", r, debug.Stack())
		}
	}()
	fn()
}

// Wait чекає завершення всіх завдань, але не довше за timeout. Нових після нього бути не повинно.
func (q *Keyed) Wait(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() { q.wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}
