// Package db encapsula o acesso ao PostgreSQL.
//
// Dois pools:
//   - App: conecta como app_user (sem BYPASSRLS). Todo acesso a dados de
//     negócio passa por WithTenantTx, que injeta app.tenant_id/app.user_id/
//     app.role de forma transacional, ativando as policies de RLS.
//   - Svc: conecta como service_role (BYPASSRLS), restrito a autenticação,
//     resolução de tenant, storage e rotinas de plataforma.
//
// O tipo TenantDB expõe apenas WithTenantTx; o pool privilegiado não vaza para
// os handlers de negócio (RFC v3.1, Bloco A3).
package db

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Tenant struct {
	ID     string
	UserID string
	Role   string
}

type DB struct {
	App    *pgxpool.Pool
	Svc    *pgxpool.Pool
	svcDSN string
}

func Open(ctx context.Context, appDSN, svcDSN string) (*DB, error) {
	app, err := newPool(ctx, appDSN)
	if err != nil {
		return nil, fmt.Errorf("pool app_user: %w", err)
	}
	svc, err := newPool(ctx, svcDSN)
	if err != nil {
		app.Close()
		return nil, fmt.Errorf("pool service_role: %w", err)
	}
	return &DB{App: app, Svc: svc, svcDSN: svcDSN}, nil
}

func newPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.HealthCheckPeriod = 30 * time.Second
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func (d *DB) Close() {
	if d.App != nil {
		d.App.Close()
	}
	if d.Svc != nil {
		d.Svc.Close()
	}
}

// SvcDSN devolve a DSN da role de serviço (usada pelo listener de eventos).
func (d *DB) SvcDSN() string { return d.svcDSN }

func (d *DB) Ping(ctx context.Context) error {
	if err := d.App.Ping(ctx); err != nil {
		return fmt.Errorf("app: %w", err)
	}
	return d.Svc.Ping(ctx)
}

// WithTenantTx executa fn numa transação com o contexto de tenant injetado.
// É o ÚNICO caminho de acesso a dados de negócio.
func (d *DB) WithTenantTx(ctx context.Context, t Tenant, fn func(pgx.Tx) error) error {
	return d.withTx(ctx, d.App, t, fn)
}

// WithServiceTx é para autenticação, provisionamento e storage (service_role).
func (d *DB) WithServiceTx(ctx context.Context, fn func(pgx.Tx) error) error {
	var zero Tenant
	return d.withTx(ctx, d.Svc, zero, fn)
}

func (d *DB) withTx(ctx context.Context, pool *pgxpool.Pool, t Tenant, fn func(pgx.Tx) error) error {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if t.ID != "" {
		if _, err := tx.Exec(ctx,
			`select set_config('app.tenant_id', $1, true),
			        set_config('app.user_id',   $2, true),
			        set_config('app.role',      $3, true),
			        set_config('lock_timeout','2s', true),
			        set_config('statement_timeout','5s', true)`,
			t.ID, t.UserID, t.Role); err != nil {
			return err
		}
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
