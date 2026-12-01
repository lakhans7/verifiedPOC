package queue

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Postgres struct {
	db           *pgxpool.Pool
	PollInterval time.Duration
	// LockTimeout: a running job whose worker died is re-queued after this.
	LockTimeout time.Duration
	lastReap    time.Time
}

func NewPostgres(db *pgxpool.Pool) *Postgres {
	return &Postgres{db: db, PollInterval: time.Second, LockTimeout: 5 * time.Minute}
}

func (p *Postgres) Enqueue(ctx context.Context, j Job) error {
	if j.MaxAttempts == 0 {
		j.MaxAttempts = DefaultMaxAttempts
	}
	if j.RunAt.IsZero() {
		j.RunAt = time.Now()
	}
	_, err := p.db.Exec(ctx, `INSERT INTO jobs (kind, application_id, payload, max_attempts, run_at) VALUES ($1, $2, $3, $4, $5)`,
		j.Kind, j.ApplicationID, nullRaw(j.Payload), j.MaxAttempts, j.RunAt)
	return err
}

func nullRaw(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func (p *Postgres) reap(ctx context.Context) {
	if time.Since(p.lastReap) < 30*time.Second {
		return
	}
	p.lastReap = time.Now()
	p.db.Exec(ctx, `UPDATE jobs SET status = 'queued', locked_at = NULL, updated_at = now(), last_error = 'lock expired'
		WHERE status = 'running' AND locked_at < now() - make_interval(secs => $1)`, p.LockTimeout.Seconds())
}

func (p *Postgres) Dequeue(ctx context.Context) (*Job, error) {
	for {
		p.reap(ctx)
		var j Job
		var payload []byte
		err := p.db.QueryRow(ctx, `
			UPDATE jobs SET status = 'running', locked_at = now(), attempts = attempts + 1, updated_at = now()
			WHERE id = (
				SELECT id FROM jobs WHERE status = 'queued' AND run_at <= now()
				ORDER BY run_at, id FOR UPDATE SKIP LOCKED LIMIT 1
			)
			RETURNING id, kind, application_id, payload, attempts, max_attempts, run_at`).
			Scan(&j.ID, &j.Kind, &j.ApplicationID, &payload, &j.Attempts, &j.MaxAttempts, &j.RunAt)
		if err == nil {
			j.Payload = payload
			return &j, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(p.PollInterval):
		}
	}
}

func (p *Postgres) Complete(ctx context.Context, j *Job) error {
	_, err := p.db.Exec(ctx, `UPDATE jobs SET status = 'done', locked_at = NULL, updated_at = now() WHERE id = $1`, j.ID)
	return err
}

func (p *Postgres) Fail(ctx context.Context, j *Job, cause error) (bool, error) {
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	if j.Attempts >= j.MaxAttempts {
		_, err := p.db.Exec(ctx, `UPDATE jobs SET status = 'dead', locked_at = NULL, last_error = $2, updated_at = now() WHERE id = $1`, j.ID, msg)
		return true, err
	}
	_, err := p.db.Exec(ctx, `UPDATE jobs SET status = 'queued', locked_at = NULL, last_error = $2, run_at = $3, updated_at = now() WHERE id = $1`,
		j.ID, msg, time.Now().Add(Backoff(j.Attempts)))
	return false, err
}
