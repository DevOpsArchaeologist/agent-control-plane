// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

//go:embed migrations/001_agent_registry.sql
var migrations embed.FS

// PostgresStore persists the agent catalog and its write audit trail.
type PostgresStore struct {
	db *sql.DB
}

// OpenPostgres connects to PostgreSQL and applies pending schema migrations.
func OpenPostgres(ctx context.Context, dsn string) (*PostgresStore, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open registry database: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(5 * time.Minute)
	db.SetConnMaxLifetime(30 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect to registry database: %w", err)
	}
	store := &PostgresStore{db: db}
	if err := store.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate registry database: %w", err)
	}
	return store, nil
}

// Close releases the database pool.
func (s *PostgresStore) Close() error {
	return s.db.Close()
}

func (s *PostgresStore) migrate(ctx context.Context) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("rollback registry migration: %w", rollbackErr))
		}
	}()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(719284015)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS agentgw_schema_migrations (
			version integer PRIMARY KEY,
			applied_at timestamptz NOT NULL DEFAULT now()
		)`); err != nil {
		return err
	}
	var applied bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM agentgw_schema_migrations WHERE version = 1)`,
	).Scan(&applied); err != nil {
		return err
	}
	if !applied {
		migration, err := migrations.ReadFile("migrations/001_agent_registry.sql")
		if err != nil {
			return err
		}
		for _, statement := range strings.Split(string(migration), ";") {
			statement = strings.TrimSpace(statement)
			if statement == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO agentgw_schema_migrations (version) VALUES (1)`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Create adds an agent and its audit event in one transaction.
func (s *PostgresStore) Create(ctx context.Context, a Agent) (result Agent, err error) {
	if err := Validate(a); err != nil {
		return Agent{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Agent{}, err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("rollback registry transaction: %w", rollbackErr))
		}
	}()

	err = tx.QueryRowContext(ctx, `
		INSERT INTO agent_registry
			(tenant_id, agent_id, application_id, display_name, description, status)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, agent_id) DO NOTHING
		RETURNING tenant_id, agent_id, application_id, display_name, description,
			status, created_at, updated_at`,
		a.TenantID, a.ID, a.ApplicationID, a.DisplayName, a.Description, a.Status,
	).Scan(&a.TenantID, &a.ID, &a.ApplicationID, &a.DisplayName, &a.Description,
		&a.Status, &a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Agent{}, ErrAlreadyExists
	}
	if err != nil {
		return Agent{}, fmt.Errorf("insert registry agent: %w", err)
	}
	if err := insertAudit(ctx, tx, a.TenantID, a.ID, "created"); err != nil {
		return Agent{}, err
	}
	if err := tx.Commit(); err != nil {
		return Agent{}, fmt.Errorf("commit registry agent: %w", err)
	}
	return a, nil
}

// Get returns an agent only when it belongs to the requested tenant.
func (s *PostgresStore) Get(ctx context.Context, tenantID, id string) (Agent, error) {
	var a Agent
	err := s.db.QueryRowContext(ctx, `
		SELECT tenant_id, agent_id, application_id, display_name, description,
			status, created_at, updated_at
		FROM agent_registry
		WHERE tenant_id = $1 AND agent_id = $2`,
		tenantID, id,
	).Scan(&a.TenantID, &a.ID, &a.ApplicationID, &a.DisplayName, &a.Description,
		&a.Status, &a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Agent{}, ErrNotFound
	}
	if err != nil {
		return Agent{}, fmt.Errorf("read registry agent: %w", err)
	}
	return a, nil
}

// List returns catalog entries matching the tenant and filter.
func (s *PostgresStore) List(ctx context.Context, tenantID string, f Filter) ([]Agent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tenant_id, agent_id, application_id, display_name, description,
			status, created_at, updated_at
		FROM agent_registry
		WHERE tenant_id = $1
			AND ($2 = '' OR status = $2)
			AND ($3 = '' OR agent_id ILIKE '%' || $3 || '%'
				OR display_name ILIKE '%' || $3 || '%'
				OR application_id ILIKE '%' || $3 || '%')
		ORDER BY updated_at DESC, agent_id
		LIMIT $4 OFFSET $5`,
		tenantID, f.Status, f.Query, f.Limit, f.Offset,
	)
	if err != nil {
		return nil, fmt.Errorf("list registry agents: %w", err)
	}
	defer rows.Close()
	agents := make([]Agent, 0)
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.TenantID, &a.ID, &a.ApplicationID, &a.DisplayName,
			&a.Description, &a.Status, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, fmt.Errorf("read registry agent row: %w", err)
		}
		agents = append(agents, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate registry agents: %w", err)
	}
	return agents, nil
}

// Update changes an agent and records the change in the audit trail.
func (s *PostgresStore) Update(ctx context.Context, a Agent) (result Agent, err error) {
	if err := Validate(a); err != nil {
		return Agent{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Agent{}, err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("rollback registry transaction: %w", rollbackErr))
		}
	}()

	err = tx.QueryRowContext(ctx, `
		UPDATE agent_registry
		SET application_id = $3, display_name = $4, description = $5,
			status = $6, updated_at = now()
		WHERE tenant_id = $1 AND agent_id = $2
		RETURNING tenant_id, agent_id, application_id, display_name, description,
			status, created_at, updated_at`,
		a.TenantID, a.ID, a.ApplicationID, a.DisplayName, a.Description, a.Status,
	).Scan(&a.TenantID, &a.ID, &a.ApplicationID, &a.DisplayName, &a.Description,
		&a.Status, &a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Agent{}, ErrNotFound
	}
	if err != nil {
		return Agent{}, fmt.Errorf("update registry agent: %w", err)
	}
	if err := insertAudit(ctx, tx, a.TenantID, a.ID, "updated"); err != nil {
		return Agent{}, err
	}
	if err := tx.Commit(); err != nil {
		return Agent{}, fmt.Errorf("commit registry update: %w", err)
	}
	return a, nil
}

func insertAudit(ctx context.Context, tx *sql.Tx, tenantID, agentID, action string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO agent_registry_audit (tenant_id, agent_id, action, actor)
		VALUES ($1, $2, $3, 'configured-admin')`,
		tenantID, agentID, action,
	); err != nil {
		return fmt.Errorf("write registry audit event: %w", err)
	}
	return nil
}
