package health

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gianfrancocespedes/whatsapp-mcp/internal/whatsapp"
)

type pinger struct{ err error }

func (p pinger) Ping(context.Context) error { return p.err }

type source struct{ s whatsapp.Status }

func (s source) Status() whatsapp.Status { return s.s }

var (
	unpaired = whatsapp.Status{State: whatsapp.StateUnpaired, ExpectedSender: "51900000001"}
	ready    = whatsapp.Status{State: whatsapp.StatePaired, Connected: true, RecipientChecked: true,
		RecipientValid: true, SessionNumber: "51900000001", ExpectedSender: "51900000001"}
)

func get(t *testing.T, db Pinger, st whatsapp.Status, path string) (int, string) {
	t.Helper()
	mux := http.NewServeMux()
	Register(mux, db, source{st})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestHealthIgnoresWhatsApp(t *testing.T) {
	code, body := get(t, pinger{}, unpaired, "/health")
	if code != http.StatusOK {
		t.Errorf("con WhatsApp sin vincular /health debe dar 200, dio %d", code)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil || out["database"] != "ok" {
		t.Errorf("cuerpo = %s", body)
	}
}

func TestHealthFailsWithoutDatabase(t *testing.T) {
	if code, _ := get(t, pinger{errors.New("caída")}, ready, "/health"); code != http.StatusServiceUnavailable {
		t.Errorf("status = %d", code)
	}
}

func TestHealthWhatsApp(t *testing.T) {
	if code, body := get(t, pinger{}, unpaired, "/health/whatsapp"); code != http.StatusServiceUnavailable || !strings.Contains(body, "sin vincular") {
		t.Errorf("sin vincular: %d %s", code, body)
	}
	code, body := get(t, pinger{}, ready, "/health/whatsapp")
	if code != http.StatusOK {
		t.Errorf("listo: %d %s", code, body)
	}
	if strings.Contains(body, "51900000001") {
		t.Error("el endpoint público no debe exponer números de teléfono")
	}
}
