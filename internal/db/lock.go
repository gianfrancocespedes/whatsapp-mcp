package db

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Clave del advisory lock de sesión que garantiza una única instancia con WhatsApp conectado.
const instanceLockKey int64 = 0x7761_6d63_7000 // "wamcp"

// InstanceLock es un advisory lock de sesión retenido en una conexión dedicada.
// Mientras la conexión siga abierta, ninguna otra instancia puede obtenerlo.
type InstanceLock struct {
	conn *pgxpool.Conn
}

// AcquireInstanceLock intenta obtener el lock cada retry hasta conseguirlo o hasta
// que se cancele ctx. Mientras espera, registra en el log que otra instancia lo tiene.
func (d *DB) AcquireInstanceLock(ctx context.Context, retry time.Duration, log *slog.Logger) (*InstanceLock, error) {
	conn, err := d.Pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("reservando conexión para el lock: %w", err)
	}
	warned := false
	for {
		var ok bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, instanceLockKey).Scan(&ok); err != nil {
			conn.Release()
			return nil, fmt.Errorf("pidiendo el advisory lock: %w", err)
		}
		if ok {
			return &InstanceLock{conn: conn}, nil
		}
		if !warned {
			log.Warn("otra instancia tiene el lock de WhatsApp; esperando turno")
			warned = true
		}
		select {
		case <-ctx.Done():
			conn.Release()
			return nil, ctx.Err()
		case <-time.After(retry):
		}
	}
}

// Release libera el lock y devuelve la conexión al pool.
func (l *InstanceLock) Release(ctx context.Context) error {
	if l == nil || l.conn == nil {
		return nil
	}
	defer func() {
		l.conn.Release()
		l.conn = nil
	}()
	_, err := l.conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, instanceLockKey)
	return err
}
