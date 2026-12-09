package whatsapp

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// purgeFunc borra todos los datos de WhatsApp guardados. Devuelve cuántas tablas vació.
type purgeFunc func(ctx context.Context) (int, error)

// PurgeStore vacía todas las tablas de whatsmeow salvo whatsmeow_version (la versión
// del esquema, que whatsmeow necesita para no volver a migrar). Se usa al cerrar la
// sesión: además de la sesión, whatsmeow guarda datos que no se borran en cascada
// (relaciones número↔LID, tokens de privacidad) y que pertenecen a otras personas.
//
// La lista de tablas se obtiene en el momento, así también cubre tablas que añadan
// futuras versiones de whatsmeow. Solo debe llamarse cuando no hay sesión activa.
func PurgeStore(ctx context.Context, db *sql.DB) (int, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT tablename FROM pg_tables
		 WHERE schemaname = current_schema()
		   AND tablename LIKE 'whatsmeow\_%'
		   AND tablename <> 'whatsmeow_version'
		 ORDER BY tablename`)
	if err != nil {
		return 0, fmt.Errorf("listando las tablas de whatsmeow: %w", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return 0, err
		}
		tables = append(tables, `"`+strings.ReplaceAll(name, `"`, `""`)+`"`)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(tables) == 0 {
		return 0, nil
	}
	// Un solo TRUNCATE con todas las tablas respeta las claves foráneas entre ellas.
	if _, err := db.ExecContext(ctx, "TRUNCATE "+strings.Join(tables, ", ")); err != nil {
		return 0, fmt.Errorf("vaciando las tablas de whatsmeow: %w", err)
	}
	return len(tables), nil
}
