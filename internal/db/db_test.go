package db

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/gianfrancocespedes/whatsapp-mcp/internal/testutil"
)

func TestMigrateIsIdempotent(t *testing.T) {
	d := testutil.OpenTestDB(t, Open)
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("primera migración: %v", err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("segunda migración: %v", err)
	}
	var n int
	if err := d.Pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("no se registró ninguna migración")
	}
}

func TestInstanceLockIsExclusive(t *testing.T) {
	d1 := testutil.OpenTestDB(t, Open)
	d2 := testutil.OpenTestDB(t, Open)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	l1, err := d1.AcquireInstanceLock(ctx, 50*time.Millisecond, log)
	if err != nil {
		t.Fatalf("primer lock: %v", err)
	}

	// La segunda "instancia" no debe obtenerlo mientras la primera lo tenga.
	waitCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if _, err := d2.AcquireInstanceLock(waitCtx, 50*time.Millisecond, log); err == nil {
		t.Fatal("la segunda instancia obtuvo el lock mientras la primera lo tenía")
	}

	// Al liberarlo, la segunda lo obtiene.
	if err := l1.Release(ctx); err != nil {
		t.Fatalf("liberando: %v", err)
	}
	l2, err := d2.AcquireInstanceLock(ctx, 50*time.Millisecond, log)
	if err != nil {
		t.Fatalf("segundo lock tras liberar: %v", err)
	}
	_ = l2.Release(ctx)
}
