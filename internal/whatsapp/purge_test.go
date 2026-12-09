package whatsapp

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/gianfrancocespedes/whatsapp-mcp/internal/db"
	"github.com/gianfrancocespedes/whatsapp-mcp/internal/testutil"
)

func TestPurgeStoreEmptiesEverythingButVersion(t *testing.T) {
	d := testutil.OpenTestDB(t, db.Open)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(ctx, d.SQLDB, log); err != nil {
		t.Fatal(err)
	}
	// Datos que whatsmeow no borra en cascada al cerrar la sesión.
	for _, q := range []string{
		`INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('111', '51900000009') ON CONFLICT DO NOTHING`,
		`INSERT INTO whatsmeow_privacy_tokens (our_jid, their_jid, token, timestamp) VALUES ('x@s.whatsapp.net', 'y@lid', 'tok', 1) ON CONFLICT DO NOTHING`,
	} {
		if _, err := d.SQLDB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	n, err := PurgeStore(ctx, d.SQLDB)
	if err != nil {
		t.Fatal(err)
	}
	if n < 10 {
		t.Errorf("se vaciaron %d tablas; se esperaban todas las de whatsmeow", n)
	}
	for _, table := range []string{"whatsmeow_lid_map", "whatsmeow_privacy_tokens", "whatsmeow_device"} {
		var count int
		if err := d.SQLDB.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Errorf("%s tiene %d filas tras la limpieza", table, count)
		}
	}
	var versions int
	if err := d.SQLDB.QueryRowContext(ctx, "SELECT count(*) FROM whatsmeow_version").Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if versions == 0 {
		t.Error("whatsmeow_version no debe vaciarse")
	}
	// Las tablas de la aplicación (OAuth, migraciones) no se tocan.
	var migrations int
	if err := d.SQLDB.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&migrations); err != nil {
		t.Fatal(err)
	}
	if migrations == 0 {
		t.Error("PurgeStore vació schema_migrations, que no es de whatsmeow")
	}
}
