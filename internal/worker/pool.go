// Package worker consumes the job queue: verification runs and webhook
// deliveries. Any number of instances can run against the Postgres queue.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"verifiedpoc/internal/blob"
	"verifiedpoc/internal/model"
	"verifiedpoc/internal/queue"
	"verifiedpoc/internal/store"
	"verifiedpoc/internal/verify"
	"verifiedpoc/internal/webhook"
)

type Config struct {
	// When the only open issues are registry outages, re-run automatically
	// up to SourceRetryMax times, SourceRetryDelay apart, before handing the
	// application to a human.
	SourceRetryMax   int
	SourceRetryDelay time.Duration
}

type Pool struct {
	store   store.Store
	blobs   blob.Store
	queue   queue.Queue
	engine  *verify.Engine
	webhook *webhook.Sender // nil = disabled
	cfg     Config
	wg      sync.WaitGroup
}

func New(s store.Store, b blob.Store, q queue.Queue, e *verify.Engine, wh *webhook.Sender, cfg Config) *Pool {
	return &Pool{store: s, blobs: b, queue: q, engine: e, webhook: wh, cfg: cfg}
}

func (p *Pool) Start(ctx context.Context, workers int) {
	for range workers {
		p.wg.Go(func() {
			for {
				j, err := p.queue.Dequeue(ctx)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					slog.Error("dequeue", "err", err)
					select {
					case <-time.After(2 * time.Second):
					case <-ctx.Done():
						return
					}
					continue
				}
				p.run(ctx, j)
			}
		})
	}
}

// Wait blocks until all workers have exited (after the Start context is cancelled).
func (p *Pool) Wait() { p.wg.Wait() }

func (p *Pool) run(ctx context.Context, j *queue.Job) {
	err := p.handle(ctx, j)
	// Use a fresh context so shutdown doesn't prevent recording the outcome.
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err == nil {
		if err := p.queue.Complete(bg, j); err != nil {
			slog.Error("complete job", "job", j.ID, "err", err)
		}
		return
	}
	dead, ferr := p.queue.Fail(bg, j, err)
	if ferr != nil {
		slog.Error("fail job", "job", j.ID, "err", ferr)
	}
	slog.Warn("job failed", "job", j.ID, "kind", j.Kind, "app", j.ApplicationID, "attempt", j.Attempts, "dead", dead, "err", err)
	if dead && j.Kind == queue.KindVerify {
		p.giveUp(bg, j.ApplicationID, err)
	}
}

func (p *Pool) handle(ctx context.Context, j *queue.Job) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
			slog.Error("job panic", "job", j.ID, "panic", r, "stack", string(debug.Stack()))
		}
	}()
	switch j.Kind {
	case queue.KindVerify:
		return p.verify(ctx, j.ApplicationID)
	case queue.KindWebhook:
		return p.deliver(ctx, j)
	}
	return fmt.Errorf("unknown job kind %q", j.Kind)
}

var errSkip = errors.New("skip")

var decisionStatus = map[model.Decision]model.AppStatus{
	model.DecisionApprove: model.StatusApproved,
	model.DecisionReject:  model.StatusRejected,
	model.DecisionManual:  model.StatusManualReview,
}

func (p *Pool) verify(ctx context.Context, id string) error {
	app, err := p.store.Update(ctx, id, func(a *model.Application) error {
		if a.Status != model.StatusPending && a.Status != model.StatusProcessing {
			return errSkip // already decided (duplicate or stale job)
		}
		a.Status = model.StatusProcessing
		a.AddEvent("processing", "verification started")
		return nil
	})
	if errors.Is(err, errSkip) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}

	extra, err := p.extra(ctx, app)
	if err != nil {
		return err
	}

	start := time.Now()
	res := p.engine.Verify(ctx, app.Input, extra)
	if ctx.Err() != nil {
		return ctx.Err() // shutting down: don't record a result built from cancelled lookups
	}

	if onlySourceErrors(res) && app.SourceRetries < p.cfg.SourceRetryMax {
		runAt := time.Now().Add(p.cfg.SourceRetryDelay)
		if _, err := p.store.Update(ctx, id, func(a *model.Application) error {
			a.Status = model.StatusPending
			a.SourceRetries++
			a.Result = res
			a.AddEvent("source_retry", "registry unavailable; automatic re-run %d/%d at %s", a.SourceRetries, p.cfg.SourceRetryMax, runAt.Format(time.RFC3339))
			return nil
		}); err != nil {
			return err
		}
		slog.Info("registry outage, re-run scheduled", "id", id, "at", runAt)
		return p.queue.Enqueue(ctx, queue.Job{Kind: queue.KindVerify, ApplicationID: id, RunAt: runAt})
	}

	app, err = p.store.Update(ctx, id, func(a *model.Application) error {
		a.Result = res
		a.Status = decisionStatus[res.Decision]
		if a.Status.Final() {
			now := time.Now().UTC()
			a.DecidedAt = &now
		}
		a.AddEvent("auto_decision", "%s", res.Decision)
		return nil
	})
	if err != nil {
		return err
	}
	// Log IDs and outcomes only — never PII.
	slog.Info("verified", "id", id, "decision", res.Decision, "checks", len(res.Checks), "docs", len(extra.Documents), "took", time.Since(start).Round(time.Millisecond))
	if err := Notify(ctx, p.queue, p.webhook != nil, app, "auto"); err != nil {
		// The decision is saved; retrying the job would skip it anyway.
		slog.Error("enqueue webhook", "id", id, "err", err)
	}
	return nil
}

func (p *Pool) extra(ctx context.Context, a *model.Application) (verify.Extra, error) {
	var ex verify.Extra
	var err error
	if ex.SameGSTIN, err = p.store.FindByGSTIN(ctx, a.Input.GSTIN, a.ID); err != nil {
		return ex, err
	}
	docs, err := p.store.Documents(ctx, a.ID)
	if err != nil {
		return ex, err
	}
	for _, d := range docs {
		data, err := p.blobs.Get(ctx, d.BlobKey)
		if err != nil {
			return ex, fmt.Errorf("load document %s: %w", d.ID, err)
		}
		dups, err := p.store.FindDocumentsBySHA(ctx, d.SHA256, a.ID)
		if err != nil {
			return ex, err
		}
		ex.Documents = append(ex.Documents, verify.Document{ID: d.ID, Type: d.Type, ContentType: d.ContentType, Data: data, DuplicateOf: dups})
	}
	return ex, nil
}

func onlySourceErrors(res *model.Result) bool {
	if res.Decision != model.DecisionManual {
		return false
	}
	sawError := false
	for _, c := range res.Checks {
		switch c.Status {
		case model.CheckError:
			sawError = true
		case model.CheckFail, model.CheckWarn:
			return false
		}
	}
	return sawError
}

// giveUp hands an application to a human after its verify job died.
func (p *Pool) giveUp(ctx context.Context, id string, cause error) {
	app, err := p.store.Update(ctx, id, func(a *model.Application) error {
		if a.Status.Final() || a.Status == model.StatusManualReview {
			return errSkip
		}
		a.Status = model.StatusManualReview
		if a.Result == nil {
			a.Result = &model.Result{Decision: model.DecisionManual, CompletedAt: time.Now().UTC()}
		}
		a.Result.Reasons = append(a.Result.Reasons, "automatic verification failed repeatedly: "+cause.Error())
		a.AddEvent("verification_failed", "%v", cause)
		return nil
	})
	if err == nil {
		Notify(ctx, p.queue, p.webhook != nil, app, "auto")
	}
}

// Notify enqueues a webhook delivery for the application's current status.
func Notify(ctx context.Context, q queue.Queue, enabled bool, a *model.Application, decidedBy string) error {
	if !enabled || (!a.Status.Final() && a.Status != model.StatusManualReview) {
		return nil
	}
	b, err := json.Marshal(webhook.NewEvent(a, decidedBy))
	if err != nil {
		return err
	}
	return q.Enqueue(ctx, queue.Job{Kind: queue.KindWebhook, ApplicationID: a.ID, Payload: b, MaxAttempts: 10})
}

func (p *Pool) deliver(ctx context.Context, j *queue.Job) error {
	if p.webhook == nil {
		return nil
	}
	var ev webhook.Event
	if err := json.Unmarshal(j.Payload, &ev); err != nil {
		return fmt.Errorf("bad webhook payload: %w", err)
	}
	return p.webhook.Send(ctx, ev.EventID, j.Payload)
}
