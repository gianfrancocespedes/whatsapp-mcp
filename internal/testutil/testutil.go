// Package testutil contiene ayudas compartidas por los tests de integración.
package testutil

import (
	"context"
	"os"
	"testing"
)

// Closer es lo mínimo que necesita OpenTestDB del tipo de base de datos.
type Closer interface{ Close() }

// OpenTestDB abre la base de TEST_DATABASE_URL con la función open dada y la cierra
// al terminar el test. Si la variable no está definida, el test se omite.
func OpenTestDB[T Closer](t *testing.T, open func(context.Context, string) (T, error)) T {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL no definida; se omite el test de integración")
	}
	d, err := open(context.Background(), url)
	if err != nil {
		t.Fatalf("abriendo la base de pruebas: %v", err)
	}
	t.Cleanup(d.Close)
	return d
}
