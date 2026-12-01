package store

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"verifiedpoc/internal/model"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Postgres struct{ db *pgxpool.Pool }

func NewPostgres(db *pgxpool.Pool) *Postgres { return &Postgres{db: db} }

// Migrate applies pending migrations in order, serialised across instances
// with an advisory lock.
func Migrate(ctx context.Context, db *pgxpool.Pool) error {
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	slices.Sort(files)
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(727274)`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version int PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	for _, f := range files {
		base := strings.TrimPrefix(f, "migrations/")
		v, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("migration %s: bad version prefix", base)
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, v).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		sql, _ := migrations.ReadFile(f)
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			return fmt.Errorf("migration %s: %w", base, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, v); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

const appCols = `id, status, input, result, review, source_retries, created_at, updated_at, decided_at, purged_at`

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func scanApp(row pgx.Row) (*model.Application, error) {
	var a model.Application
	var input, result, review []byte
	if err := row.Scan(&a.ID, &a.Status, &input, &result, &review, &a.SourceRetries, &a.CreatedAt, &a.UpdatedAt, &a.DecidedAt, &a.PurgedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if err := json.Unmarshal(input, &a.Input); err != nil {
		return nil, err
	}
	if result != nil {
		if err := json.Unmarshal(result, &a.Result); err != nil {
			return nil, err
		}
	}
	if review != nil {
		if err := json.Unmarshal(review, &a.Review); err != nil {
			return nil, err
		}
	}
	return &a, nil
}

func loadEvents(ctx context.Context, q querier, a *model.Application) error {
	rows, err := q.Query(ctx, `SELECT at, type, message FROM application_events WHERE application_id = $1 ORDER BY id`, a.ID)
	if err != nil {
		return err
	}
	evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (model.Event, error) {
		var e model.Event
		return e, r.Scan(&e.At, &e.Type, &e.Message)
	})
	a.Events = evs
	return err
}

func nullJSON(v any) ([]byte, error) {
	switch t := v.(type) {
	case *model.Result:
		if t == nil {
			return nil, nil
		}
	case *model.Review:
		if t == nil {
			return nil, nil
		}
	}
	return json.Marshal(v)
}

func insertEvents(ctx context.Context, tx pgx.Tx, id string, evs []model.Event) error {
	for _, e := range evs {
		if _, err := tx.Exec(ctx, `INSERT INTO application_events (application_id, at, type, message) VALUES ($1, $2, $3, $4)`, id, e.At, e.Type, e.Message); err != nil {
			return err
		}
	}
	return nil
}

func (p *Postgres) Create(ctx context.Context, a *model.Application) error {
	input, err := json.Marshal(a.Input)
	if err != nil {
		return err
	}
	result, _ := nullJSON(a.Result)
	review, _ := nullJSON(a.Review)
	return pgx.BeginFunc(ctx, p.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO applications (`+appCols+`, gstin) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
			a.ID, a.Status, input, result, review, a.SourceRetries, a.CreatedAt, a.UpdatedAt, a.DecidedAt, a.PurgedAt, a.Input.GSTIN); err != nil {
			return err
		}
		return insertEvents(ctx, tx, a.ID, a.Events)
	})
}

func (p *Postgres) Get(ctx context.Context, id string) (*model.Application, error) {
	a, err := scanApp(p.db.QueryRow(ctx, `SELECT `+appCols+` FROM applications WHERE id = $1`, id))
	if err != nil {
		return nil, err
	}
	return a, loadEvents(ctx, p.db, a)
}

func (p *Postgres) Update(ctx context.Context, id string, fn func(*model.Application) error) (*model.Application, error) {
	var out *model.Application
	err := pgx.BeginFunc(ctx, p.db, func(tx pgx.Tx) error {
		a, err := scanApp(tx.QueryRow(ctx, `SELECT `+appCols+` FROM applications WHERE id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if err := loadEvents(ctx, tx, a); err != nil {
			return err
		}
		before := len(a.Events)
		if err := fn(a); err != nil {
			return err
		}
		input, err := json.Marshal(a.Input)
		if err != nil {
			return err
		}
		result, err := nullJSON(a.Result)
		if err != nil {
			return err
		}
		review, err := nullJSON(a.Review)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE applications SET status=$2, input=$3, result=$4, review=$5, source_retries=$6,
			updated_at=$7, decided_at=$8, purged_at=$9, gstin=$10 WHERE id=$1`,
			a.ID, a.Status, input, result, review, a.SourceRetries, a.UpdatedAt, a.DecidedAt, a.PurgedAt, a.Input.GSTIN); err != nil {
			return err
		}
		if len(a.Events) > before {
			if err := insertEvents(ctx, tx, a.ID, a.Events[before:]); err != nil {
				return err
			}
		}
		out = a
		return nil
	})
	return out, err
}

func (p *Postgres) List(ctx context.Context, f ListFilter) ([]*model.Application, error) {
	q := `SELECT ` + appCols + ` FROM applications`
	args := []any{limit(f.Limit)}
	if f.Status != "" {
		q += ` WHERE status = $2`
		args = append(args, f.Status)
	}
	rows, err := p.db.Query(ctx, q+` ORDER BY created_at LIMIT $1`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*model.Application, error) { return scanApp(r) })
}

func (p *Postgres) Stats(ctx context.Context) (Stats, error) {
	st := Stats{ByStatus: map[model.AppStatus]int{}}
	rows, err := p.db.Query(ctx, `SELECT status, count(*), count(*) FILTER (WHERE review IS NOT NULL) FROM applications GROUP BY status`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var s model.AppStatus
		var n, manual int
		if err := rows.Scan(&s, &n, &manual); err != nil {
			return st, err
		}
		st.ByStatus[s] = n
		st.Total += n
		st.ManualDecisions += manual
	}
	return st, rows.Err()
}

func (p *Postgres) ids(ctx context.Context, sql string, args ...any) ([]string, error) {
	rows, err := p.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (p *Postgres) FindByGSTIN(ctx context.Context, gstin, excludeID string) ([]string, error) {
	return p.ids(ctx, `SELECT id FROM applications WHERE gstin = $1 AND id <> $2 AND status <> 'rejected' ORDER BY id`, gstin, excludeID)
}

const docCols = `id, application_id, type, filename, content_type, size, sha256, blob_key, created_at`

func scanDoc(r pgx.CollectableRow) (*model.Document, error) {
	var d model.Document
	return &d, r.Scan(&d.ID, &d.ApplicationID, &d.Type, &d.Filename, &d.ContentType, &d.Size, &d.SHA256, &d.BlobKey, &d.CreatedAt)
}

func (p *Postgres) AddDocument(ctx context.Context, d *model.Document) error {
	_, err := p.db.Exec(ctx, `INSERT INTO documents (`+docCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		d.ID, d.ApplicationID, d.Type, d.Filename, d.ContentType, d.Size, d.SHA256, d.BlobKey, d.CreatedAt)
	if err != nil && strings.Contains(err.Error(), "foreign key") {
		return ErrNotFound
	}
	return err
}

func (p *Postgres) Documents(ctx context.Context, appID string) ([]*model.Document, error) {
	rows, err := p.db.Query(ctx, `SELECT `+docCols+` FROM documents WHERE application_id = $1 ORDER BY created_at, id`, appID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanDoc)
}

func (p *Postgres) Document(ctx context.Context, appID, docID string) (*model.Document, error) {
	rows, err := p.db.Query(ctx, `SELECT `+docCols+` FROM documents WHERE application_id = $1 AND id = $2`, appID, docID)
	if err != nil {
		return nil, err
	}
	d, err := pgx.CollectExactlyOneRow(rows, scanDoc)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return d, err
}

func (p *Postgres) FindDocumentsBySHA(ctx context.Context, sha, excludeAppID string) ([]string, error) {
	return p.ids(ctx, `SELECT DISTINCT application_id FROM documents WHERE sha256 = $1 AND application_id <> $2 ORDER BY 1`, sha, excludeAppID)
}

func (p *Postgres) DeleteDocuments(ctx context.Context, appID string) ([]*model.Document, error) {
	rows, err := p.db.Query(ctx, `DELETE FROM documents WHERE application_id = $1 RETURNING `+docCols, appID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanDoc)
}

func (p *Postgres) PurgeCandidates(ctx context.Context, before time.Time, n int) ([]string, error) {
	return p.ids(ctx, `SELECT id FROM applications WHERE purged_at IS NULL AND status IN ('approved','rejected')
		AND decided_at < $1 ORDER BY decided_at LIMIT $2`, before, limit(n))
}
