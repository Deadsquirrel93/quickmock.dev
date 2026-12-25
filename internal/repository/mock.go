package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Deadsquirrel93/quickmock.dev/internal/model"
)

// ErrNotFound is returned when a row lookup matches nothing.
var ErrNotFound = errors.New("not found")

// ErrSlugConflict is returned by MockRepo.Create when the slug is held by a
// live mock.
var ErrSlugConflict = errors.New("slug already exists")

// ErrInvalidText is returned by MockRepo.Create and Update when Postgres cannot
// store a field: text and jsonb hold neither NUL nor invalid UTF-8.
var ErrInvalidText = errors.New("text cannot be stored")

// MockRepo is a thin Postgres adapter over the `mocks` table.
type MockRepo struct {
	pool *pgxpool.Pool
}

func NewMockRepo(pool *pgxpool.Pool) *MockRepo { return &MockRepo{pool: pool} }

// ErrMockLimit is returned by MockRepo.Create when the creator IP already
// holds maxPerIP live mocks.
var ErrMockLimit = errors.New("mock limit reached")

// Create inserts a new mock. An expired mock holding the same slug is
// deleted first (in the same transaction) so a custom slug can be reused
// without handing the old request_logs to the new owner. A slug held by a
// live mock yields ErrSlugConflict. With maxPerIP > 0 and a CreatorIP set,
// an IP already holding maxPerIP live mocks yields ErrMockLimit.
func (r *MockRepo) Create(ctx context.Context, m *model.Mock, maxPerIP int) error {
	headers, err := json.Marshal(m.ResponseHeaders)
	if err != nil {
		return fmt.Errorf("marshal headers: %w", err)
	}
	var suffix *string
	if m.PathSuffix != "" {
		suffix = &m.PathSuffix
	}
	var tokenHash *string
	if m.AdminTokenHash != "" {
		tokenHash = &m.AdminTokenHash
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after Commit
	if m.CreatorIP != "" && maxPerIP > 0 {
		// Serialise creates per IP until commit: without it concurrent
		// requests all count the same rows and all pass the quota.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, m.CreatorIP); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM mocks
			WHERE creator_ip = $1 AND (expires_at IS NULL OR expires_at > now())
		`, m.CreatorIP).Scan(&n); err != nil {
			return err
		}
		if n >= maxPerIP {
			return ErrMockLimit
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM mocks WHERE slug = $1 AND expires_at IS NOT NULL AND expires_at <= now()`, m.Slug); err != nil {
		return err
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO mocks (
			slug, name, method, response_body, response_status,
			response_headers, response_delay_ms, content_type,
			path_suffix, expires_at, creator_ip,
			response_delay_max_ms, error_rate_pct, error_response, response_sequence,
			cors_enabled, admin_token_hash,
			response_variants, response_rules, routes,
			logs_public, capture_body, capture_ip
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)
		RETURNING id, created_at
	`,
		m.Slug, m.Name, string(m.Method), m.ResponseBody, m.ResponseStatus,
		headers, m.ResponseDelayMS, m.ContentType,
		suffix, m.ExpiresAt, m.CreatorIP,
		m.ResponseDelayMaxMS, m.ErrorRatePct, m.ErrorResponse, m.SequenceSteps,
		m.CORSEnabled, tokenHash, m.Variants, m.Rules, m.Routes,
		m.LogsPublic, m.CaptureBody, m.CaptureIP,
	).Scan(&m.ID, &m.CreatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrSlugConflict
		}
		return textError(err)
	}
	return tx.Commit(ctx)
}

// textError maps the two SQLSTATEs Postgres uses for unstorable text (22021
// for text columns, 22P05 for jsonb) to ErrInvalidText.
func textError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "22021" || pgErr.Code == "22P05") {
		return ErrInvalidText
	}
	return err
}

// BySlug fetches a mock by its public slug. Returns ErrNotFound if missing
// or already expired.
func (r *MockRepo) BySlug(ctx context.Context, slug string) (*model.Mock, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT id, slug, name, method, response_body, response_status,
		       response_headers, response_delay_ms, content_type,
		       path_suffix, expires_at, created_at, request_count,
		       last_request_at, creator_ip,
		       response_delay_max_ms, error_rate_pct, error_response, response_sequence,
		       cors_enabled, admin_token_hash,
		       response_variants, response_rules, routes,
		       logs_public, capture_body, capture_ip
		FROM mocks
		WHERE slug = $1
		  AND (expires_at IS NULL OR expires_at > now())
	`, slug)
	return scanMock(row)
}

// Update replaces every field on an existing mock. Returns ErrNotFound if
// the slug doesn't exist or has expired.
func (r *MockRepo) Update(ctx context.Context, m *model.Mock) error {
	headers, err := json.Marshal(m.ResponseHeaders)
	if err != nil {
		return fmt.Errorf("marshal headers: %w", err)
	}
	var suffix *string
	if m.PathSuffix != "" {
		suffix = &m.PathSuffix
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE mocks SET
			name              = $2,
			method            = $3,
			response_body     = $4,
			response_status   = $5,
			response_headers  = $6,
			response_delay_ms = $7,
			content_type      = $8,
			path_suffix       = $9,
			expires_at        = $10,
			response_delay_max_ms = $11,
			error_rate_pct        = $12,
			error_response        = $13,
			response_sequence     = $14,
			cors_enabled          = $15,
			response_variants     = $16,
			response_rules        = $17,
			routes                = $18,
			logs_public           = $19,
			capture_body          = $20,
			capture_ip            = $21
		WHERE slug = $1
		  AND (expires_at IS NULL OR expires_at > now())
	`,
		m.Slug, m.Name, string(m.Method), m.ResponseBody, m.ResponseStatus,
		headers, m.ResponseDelayMS, m.ContentType, suffix, m.ExpiresAt,
		m.ResponseDelayMaxMS, m.ErrorRatePct, m.ErrorResponse, m.SequenceSteps,
		m.CORSEnabled, m.Variants, m.Rules, m.Routes,
		m.LogsPublic, m.CaptureBody, m.CaptureIP,
	)
	if err != nil {
		return textError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteBySlug removes a mock. Cascades to request_logs via FK.
func (r *MockRepo) DeleteBySlug(ctx context.Context, slug string) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM mocks WHERE slug = $1`, slug)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListBySlugs returns the live mocks among slugs, in no particular order, in
// one query. Only the fields the /my cards show are loaded: response bodies
// and routes can run to megabytes per mock.
func (r *MockRepo) ListBySlugs(ctx context.Context, slugs []string) ([]*model.Mock, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT slug, name, method, response_status, request_count,
		       created_at, expires_at, path_suffix
		FROM mocks
		WHERE slug = ANY($1)
		  AND (expires_at IS NULL OR expires_at > now())
	`, slugs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*model.Mock, error) {
		var (
			m            model.Mock
			name, suffix *string
		)
		err := row.Scan(&m.Slug, &name, &m.Method, &m.ResponseStatus, &m.RequestCount,
			&m.CreatedAt, &m.ExpiresAt, &suffix)
		if name != nil {
			m.Name = *name
		}
		if suffix != nil {
			m.PathSuffix = *suffix
		}
		return &m, err
	})
}

// RecordHit atomically increments the request counter and updates the
// last-request timestamp. Best-effort: errors are logged but not surfaced.
func (r *MockRepo) RecordHit(ctx context.Context, id string) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE mocks
		SET request_count = request_count + 1,
		    last_request_at = now()
		WHERE id = $1
	`, id)
	return err
}

// DeleteExpired removes mocks whose TTL has elapsed. Called periodically by
// a goroutine in main.go. Returns the number of deleted rows.
func (r *MockRepo) DeleteExpired(ctx context.Context) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM mocks
		WHERE expires_at IS NOT NULL AND expires_at <= now()
	`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// SlugExists is a cheap existence check used by the service-layer slug
// generator. It includes expired rows on purpose: re-using a slug that
// belonged to a freshly-expired mock would surprise the previous owner.
func (r *MockRepo) SlugExists(ctx context.Context, slug string) (bool, error) {
	var exists bool
	err := r.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM mocks WHERE slug = $1)`,
		slug,
	).Scan(&exists)
	return exists, err
}

// scanMock reads one mocks row. pgx decodes the JSONB columns straight into
// their Go types; SQL NULL leaves the optional config nil.
func scanMock(row pgx.Row) (*model.Mock, error) {
	var (
		m         model.Mock
		name      *string
		suffix    *string
		tokenHash *string
	)
	err := row.Scan(
		&m.ID, &m.Slug, &name, &m.Method, &m.ResponseBody, &m.ResponseStatus,
		&m.ResponseHeaders, &m.ResponseDelayMS, &m.ContentType, &suffix,
		&m.ExpiresAt, &m.CreatedAt, &m.RequestCount, &m.LastRequestAt, &m.CreatorIP,
		&m.ResponseDelayMaxMS, &m.ErrorRatePct, &m.ErrorResponse, &m.SequenceSteps,
		&m.CORSEnabled, &tokenHash, &m.Variants, &m.Rules, &m.Routes,
		&m.LogsPublic, &m.CaptureBody, &m.CaptureIP,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if name != nil {
		m.Name = *name
	}
	if suffix != nil {
		m.PathSuffix = *suffix
	}
	if tokenHash != nil {
		m.AdminTokenHash = *tokenHash
	}
	if m.ResponseHeaders == nil {
		m.ResponseHeaders = map[string]string{}
	}
	return &m, nil
}
