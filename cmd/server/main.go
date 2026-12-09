// Comando server: servidor MCP de WhatsApp para Claude.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gianfrancocespedes/whatsapp-mcp/internal/assets"
	"github.com/gianfrancocespedes/whatsapp-mcp/internal/config"
	"github.com/gianfrancocespedes/whatsapp-mcp/internal/db"
	"github.com/gianfrancocespedes/whatsapp-mcp/internal/health"
	"github.com/gianfrancocespedes/whatsapp-mcp/internal/mcpserver"
	"github.com/gianfrancocespedes/whatsapp-mcp/internal/oauth"
	"github.com/gianfrancocespedes/whatsapp-mcp/internal/whatsapp"
)

// version se fija al compilar con -ldflags "-X main.version=...".
var version = "dev"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(log); err != nil {
		log.Error("el servidor terminó con error", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("configuración inválida:\n%w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	database, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		return err
	}
	go database.RunCleanup(ctx, time.Hour, log)

	wa := newLazyManager()
	oauthSrv := oauth.New(cfg, database.Pool, log)

	mux := http.NewServeMux()
	oauthSrv.Register(mux)
	mux.Handle("/mcp", mcpserver.NewHandler(wa, oauthSrv.Verifier(), oauthSrv.ResourceMetadataURL(), version))
	health.Register(mux, database, wa)
	assets.Register(mux)

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           logRequests(log, mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("servidor HTTP escuchando", "port", cfg.Port, "version", version, "public_url", cfg.PublicBaseURL)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	// WhatsApp se inicia después de obtener el lock de instancia, en segundo plano:
	// mientras tanto el servidor HTTP y /health ya responden.
	lockCh := make(chan *db.InstanceLock, 1)
	go func() {
		lock, err := database.AcquireInstanceLock(ctx, 5*time.Second, log)
		if err != nil {
			if ctx.Err() == nil {
				errCh <- fmt.Errorf("obteniendo el lock de instancia: %w", err)
			}
			return
		}
		lockCh <- lock
		log.Info("lock de instancia obtenido; iniciando WhatsApp")
		container, err := whatsapp.NewStore(ctx, database.SQLDB, log)
		if err != nil {
			errCh <- err
			return
		}
		m := whatsapp.New(container, database.SQLDB, whatsapp.Options{
			Sender:           cfg.WASender,
			Recipient:        cfg.WARecipient,
			MaxMessageLength: cfg.MaxMessageLength,
		}, log)
		if err := m.Start(ctx); err != nil {
			errCh <- fmt.Errorf("iniciando WhatsApp: %w", err)
			return
		}
		wa.set(m)
	}()

	var runErr error
	select {
	case runErr = <-errCh:
		log.Error("error fatal; apagando", "error", runErr)
	case <-ctx.Done():
		log.Info("señal de apagado recibida")
	}

	// Apagado ordenado: HTTP, WhatsApp, lock y base de datos (esta última con defer).
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn("cerrando el servidor HTTP", "error", err)
	}
	wa.shutdown()
	select {
	case lock := <-lockCh:
		if err := lock.Release(shutdownCtx); err != nil {
			log.Warn("liberando el lock de instancia", "error", err)
		}
	default:
	}
	log.Info("apagado completo")
	return runErr
}

// logRequests registra las peticiones, salvo los healthchecks.
func logRequests(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/health") {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Info("petición", "method", r.Method, "path", r.URL.Path, "status", rec.status, "duration_ms", time.Since(start).Milliseconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Flush permite respuestas en streaming (SSE) a través del middleware.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
