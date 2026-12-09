// Package db gestiona la conexión a PostgreSQL, las migraciones de la aplicación
// y el advisory lock que garantiza una única instancia con WhatsApp conectado.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// DB agrupa el pool de pgx (usado por la aplicación) y un *sql.DB construido
// sobre el mismo pool (usado por el sqlstore de whatsmeow).
type DB struct {
	Pool  *pgxpool.Pool
	SQLDB *sql.DB
}

// Open conecta con PostgreSQL y verifica la conexión.
func Open(ctx context.Context, url string) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL inválida: %w", err)
	}
	if cfg.MaxConns < 5 {
		cfg.MaxConns = 5 // una conexión queda reservada para el advisory lock
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("creando el pool de PostgreSQL: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("conectando con PostgreSQL: %w", err)
	}
	return &DB{Pool: pool, SQLDB: stdlib.OpenDBFromPool(pool)}, nil
}

// Ping comprueba que la base responde.
func (d *DB) Ping(ctx context.Context) error { return d.Pool.Ping(ctx) }

// Close cierra el *sql.DB y el pool.
func (d *DB) Close() {
	_ = d.SQLDB.Close()
	d.Pool.Close()
}
