// Package queue is a durable job queue. Postgres uses FOR UPDATE SKIP LOCKED
// so several server instances can share it; Memory is for tests/local runs.
package queue

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"sync"
	"time"
)

type Kind string

const (
	KindVerify  Kind = "verify"
	KindWebhook Kind = "webhook"
)

type Job struct {
	ID            int64           `json:"id"`
	Kind          Kind            `json:"kind"`
	ApplicationID string          `json:"application_id"`
	Payload       json.RawMessage `json:"payload,omitempty"`
	Attempts      int             `json:"attempts"` // including the current one
	MaxAttempts   int             `json:"max_attempts"`
	RunAt         time.Time       `json:"run_at"`
}

type Queue interface {
	Enqueue(ctx context.Context, j Job) error
	// Dequeue blocks until a job is ready or ctx is done.
	Dequeue(ctx context.Context) (*Job, error)
	Complete(ctx context.Context, j *Job) error
	// Fail reschedules with backoff, or marks the job dead after MaxAttempts.
	// It reports whether the job is dead.
	Fail(ctx context.Context, j *Job, cause error) (dead bool, err error)
}

const DefaultMaxAttempts = 5

// Backoff for attempt n (1-based): 5s, 20s, 80s, 5m20s, capped at 30m.
func Backoff(n int) time.Duration {
	d := time.Duration(5*math.Pow(4, float64(n-1))) * time.Second
	return min(d, 30*time.Minute)
}

type Memory struct {
	mu     sync.Mutex
	nextID int64
	jobs   []*Job
	wake   chan struct{}
	Dead   []*Job
}

func NewMemory() *Memory { return &Memory{wake: make(chan struct{}, 1)} }

func (m *Memory) Enqueue(_ context.Context, j Job) error {
	m.mu.Lock()
	m.nextID++
	j.ID = m.nextID
	if j.RunAt.IsZero() {
		j.RunAt = time.Now()
	}
	if j.MaxAttempts == 0 {
		j.MaxAttempts = DefaultMaxAttempts
	}
	m.jobs = append(m.jobs, &j)
	m.mu.Unlock()
	m.notify()
	return nil
}

func (m *Memory) notify() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Memory) Dequeue(ctx context.Context) (*Job, error) {
	for {
		m.mu.Lock()
		sort.SliceStable(m.jobs, func(a, b int) bool { return m.jobs[a].RunAt.Before(m.jobs[b].RunAt) })
		wait := time.Second
		if len(m.jobs) > 0 {
			if d := time.Until(m.jobs[0].RunAt); d <= 0 {
				j := m.jobs[0]
				m.jobs = m.jobs[1:]
				j.Attempts++
				m.mu.Unlock()
				if len(m.jobs) > 0 {
					m.notify() // let another worker pick the next one
				}
				return j, nil
			} else {
				wait = min(wait, d)
			}
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-m.wake:
		case <-time.After(wait):
		}
	}
}

func (m *Memory) Complete(context.Context, *Job) error { return nil }

func (m *Memory) Fail(_ context.Context, j *Job, _ error) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j.Attempts >= j.MaxAttempts {
		m.Dead = append(m.Dead, j)
		return true, nil
	}
	j.RunAt = time.Now().Add(Backoff(j.Attempts))
	m.jobs = append(m.jobs, j)
	return false, nil
}

// Len reports queued (not running) jobs; for tests.
func (m *Memory) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.jobs)
}
