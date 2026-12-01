// Package store persists applications and document metadata. Memory is for
// tests and local runs; Postgres is the production implementation.
package store

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"verifiedpoc/internal/model"
)

var ErrNotFound = errors.New("not found")

type Stats struct {
	Total           int                     `json:"total"`
	ByStatus        map[model.AppStatus]int `json:"by_status"`
	ManualDecisions int                     `json:"manual_decisions"` // approved/rejected by a reviewer
}

type ListFilter struct {
	Status model.AppStatus // empty = all
	Limit  int             // 0 = default (200)
}

type Store interface {
	Create(ctx context.Context, a *model.Application) error
	Get(ctx context.Context, id string) (*model.Application, error)
	// Update applies fn atomically (row-locked in Postgres). Events appended
	// by fn are persisted; existing events are never rewritten.
	Update(ctx context.Context, id string, fn func(*model.Application) error) (*model.Application, error)
	List(ctx context.Context, f ListFilter) ([]*model.Application, error)
	Stats(ctx context.Context) (Stats, error)
	// FindByGSTIN returns other non-rejected applications with this GSTIN.
	FindByGSTIN(ctx context.Context, gstin, excludeID string) ([]string, error)

	AddDocument(ctx context.Context, d *model.Document) error
	Documents(ctx context.Context, appID string) ([]*model.Document, error)
	Document(ctx context.Context, appID, docID string) (*model.Document, error)
	// FindDocumentsBySHA returns other applications that uploaded an identical file.
	FindDocumentsBySHA(ctx context.Context, sha, excludeAppID string) ([]string, error)
	// DeleteDocuments removes document rows and returns them so blobs can be deleted.
	DeleteDocuments(ctx context.Context, appID string) ([]*model.Document, error)

	// PurgeCandidates returns decided, not-yet-purged applications decided before t.
	PurgeCandidates(ctx context.Context, before time.Time, limit int) ([]string, error)
}

func limit(n int) int {
	if n <= 0 || n > 1000 {
		return 200
	}
	return n
}

type Memory struct {
	mu   sync.RWMutex
	apps map[string]*model.Application
	docs map[string][]*model.Document
}

func NewMemory() *Memory {
	return &Memory{apps: map[string]*model.Application{}, docs: map[string][]*model.Document{}}
}

func clone(a *model.Application) *model.Application {
	c := *a
	c.Events = slices.Clone(a.Events)
	return &c
}

func (m *Memory) Create(_ context.Context, a *model.Application) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.apps[a.ID]; ok {
		return errors.New("duplicate id")
	}
	m.apps[a.ID] = clone(a)
	return nil
}

func (m *Memory) Get(_ context.Context, id string) (*model.Application, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.apps[id]
	if !ok {
		return nil, ErrNotFound
	}
	return clone(a), nil
}

func (m *Memory) Update(_ context.Context, id string, fn func(*model.Application) error) (*model.Application, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.apps[id]
	if !ok {
		return nil, ErrNotFound
	}
	c := clone(a)
	if err := fn(c); err != nil {
		return nil, err
	}
	m.apps[id] = c
	return clone(c), nil
}

func (m *Memory) List(_ context.Context, f ListFilter) ([]*model.Application, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*model.Application
	for _, a := range m.apps {
		if f.Status == "" || a.Status == f.Status {
			out = append(out, clone(a))
		}
	}
	slices.SortFunc(out, func(a, b *model.Application) int { return a.CreatedAt.Compare(b.CreatedAt) })
	if n := limit(f.Limit); len(out) > n {
		out = out[:n]
	}
	return out, nil
}

func (m *Memory) Stats(_ context.Context) (Stats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st := Stats{ByStatus: map[model.AppStatus]int{}}
	for _, a := range m.apps {
		st.Total++
		st.ByStatus[a.Status]++
		if a.Review != nil {
			st.ManualDecisions++
		}
	}
	return st, nil
}

func (m *Memory) FindByGSTIN(_ context.Context, gstin, excludeID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []string
	for _, a := range m.apps {
		if a.ID != excludeID && a.Input.GSTIN == gstin && a.Status != model.StatusRejected {
			out = append(out, a.ID)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (m *Memory) AddDocument(_ context.Context, d *model.Document) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.apps[d.ApplicationID]; !ok {
		return ErrNotFound
	}
	c := *d
	m.docs[d.ApplicationID] = append(m.docs[d.ApplicationID], &c)
	return nil
}

func (m *Memory) Documents(_ context.Context, appID string) ([]*model.Document, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*model.Document
	for _, d := range m.docs[appID] {
		c := *d
		out = append(out, &c)
	}
	return out, nil
}

func (m *Memory) Document(_ context.Context, appID, docID string) (*model.Document, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, d := range m.docs[appID] {
		if d.ID == docID {
			c := *d
			return &c, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) FindDocumentsBySHA(_ context.Context, sha, excludeAppID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []string
	for appID, ds := range m.docs {
		if appID == excludeAppID {
			continue
		}
		for _, d := range ds {
			if d.SHA256 == sha {
				out = append(out, appID)
				break
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

func (m *Memory) DeleteDocuments(_ context.Context, appID string) ([]*model.Document, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ds := m.docs[appID]
	delete(m.docs, appID)
	return ds, nil
}

func (m *Memory) PurgeCandidates(_ context.Context, before time.Time, n int) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []string
	for _, a := range m.apps {
		if a.Status.Final() && a.PurgedAt == nil && a.DecidedAt != nil && a.DecidedAt.Before(before) {
			out = append(out, a.ID)
		}
	}
	slices.Sort(out)
	if len(out) > limit(n) {
		out = out[:limit(n)]
	}
	return out, nil
}
