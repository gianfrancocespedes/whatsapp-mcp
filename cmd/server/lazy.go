package main

import (
	"context"
	"sync"

	"github.com/gianfrancocespedes/whatsapp-mcp/internal/whatsapp"
)

// lazyManager permite servir MCP y /health antes de obtener el lock de instancia.
// Hasta que se asigna el Manager real, todo responde "esperando turno de instancia".
type lazyManager struct {
	mu sync.RWMutex
	m  *whatsapp.Manager
}

func newLazyManager() *lazyManager { return &lazyManager{} }

func (l *lazyManager) set(m *whatsapp.Manager) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.m = m
}

func (l *lazyManager) get() *whatsapp.Manager {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.m
}

func (l *lazyManager) Send(ctx context.Context, text string) (whatsapp.SendResult, error) {
	if m := l.get(); m != nil {
		return m.Send(ctx, text)
	}
	return whatsapp.SendResult{}, whatsapp.ErrNotReady
}

func (l *lazyManager) Status() whatsapp.Status {
	if m := l.get(); m != nil {
		return m.Status()
	}
	return whatsapp.Status{State: whatsapp.StateWaitingLock}
}

func (l *lazyManager) Pair(ctx context.Context) (whatsapp.PairResult, error) {
	if m := l.get(); m != nil {
		return m.Pair(ctx)
	}
	return whatsapp.PairResult{}, whatsapp.ErrNotReady
}

func (l *lazyManager) Logout(ctx context.Context) (string, error) {
	if m := l.get(); m != nil {
		return m.Logout(ctx)
	}
	return "", whatsapp.ErrNotReady
}

func (l *lazyManager) shutdown() {
	if m := l.get(); m != nil {
		m.Shutdown()
	}
}
