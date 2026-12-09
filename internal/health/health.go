// Package health expone /health (base de datos, para Railway) y /health/whatsapp
// (estado de WhatsApp, para monitoreo externo). Son públicos: no incluyen números
// de teléfono ni códigos.
package health

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gianfrancocespedes/whatsapp-mcp/internal/whatsapp"
)

// Pinger comprueba la base de datos.
type Pinger interface {
	Ping(ctx context.Context) error
}

// StatusSource da el estado de WhatsApp.
type StatusSource interface {
	Status() whatsapp.Status
}

type waSummary struct {
	Ready     bool           `json:"ready"`
	State     whatsapp.State `json:"state"`
	Connected bool           `json:"connected"`
	Problems  []string       `json:"problems,omitempty"`
}

func summarize(s whatsapp.Status) waSummary {
	return waSummary{Ready: s.Ready(), State: s.State, Connected: s.Connected, Problems: s.Problems()}
}

// Register monta los endpoints de salud.
func Register(mux *http.ServeMux, db Pinger, wa StatusSource) {
	// /health solo depende de la base: el servidor debe poder desplegarse aunque
	// WhatsApp no esté vinculado. El estado de WhatsApp va como dato informativo.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		status, dbState := http.StatusOK, "ok"
		if err := db.Ping(ctx); err != nil {
			status, dbState = http.StatusServiceUnavailable, "error"
		}
		write(w, status, map[string]any{
			"status":   map[bool]string{true: "ok", false: "error"}[status == http.StatusOK],
			"database": dbState,
			"whatsapp": summarize(wa.Status()),
		})
	})

	// /health/whatsapp responde 200 solo si se puede enviar.
	mux.HandleFunc("GET /health/whatsapp", func(w http.ResponseWriter, r *http.Request) {
		s := summarize(wa.Status())
		status := http.StatusOK
		if !s.Ready {
			status = http.StatusServiceUnavailable
		}
		write(w, status, s)
	})
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
