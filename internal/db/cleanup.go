package db

import (
	"context"
	"log/slog"
	"time"
)

// CleanupExpired borra los códigos y tokens OAuth vencidos, y los clientes sin uso.
// Conserva un margen de un día para que la detección de reutilización de refresh
// tokens siga funcionando poco después de su vencimiento.
func (d *DB) CleanupExpired(ctx context.Context) (int64, error) {
	var total int64
	for _, q := range []string{
		`DELETE FROM oauth_codes WHERE expires_at < now() - interval '1 day'`,
		`DELETE FROM oauth_tokens WHERE expires_at < now() - interval '1 day'`,
		// El registro dinámico es abierto: se borran los clientes que nunca obtuvieron tokens.
		`DELETE FROM oauth_clients c WHERE c.created_at < now() - interval '1 day'
		   AND NOT EXISTS (SELECT 1 FROM oauth_tokens t WHERE t.client_id = c.client_id)`,
	} {
		tag, err := d.Pool.Exec(ctx, q)
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
	}
	return total, nil
}

// RunCleanup ejecuta CleanupExpired cada interval hasta que se cancele ctx.
func (d *DB) RunCleanup(ctx context.Context, interval time.Duration, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := d.CleanupExpired(ctx)
			if err != nil {
				log.Error("limpiando datos OAuth vencidos", "error", err)
			} else if n > 0 {
				log.Info("datos OAuth vencidos eliminados", "filas", n)
			}
		}
	}
}
