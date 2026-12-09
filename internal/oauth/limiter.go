package oauth

import (
	"sync"
	"time"
)

// limiter cuenta los fallos de contraseña de forma global (no por IP). Tras maxFails
// fallos seguidos bloquea los intentos durante lockFor. Vive en memoria: se reinicia
// con cada despliegue, lo cual es aceptable.
type limiter struct {
	mu          sync.Mutex
	maxFails    int
	lockFor     time.Duration
	now         func() time.Time
	fails       int
	lockedUntil time.Time
}

func newLimiter(maxFails int, lockFor time.Duration) *limiter {
	return &limiter{maxFails: maxFails, lockFor: lockFor, now: time.Now}
}

// locked indica si los intentos están bloqueados y por cuánto tiempo más.
func (l *limiter) locked() (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Before(l.lockedUntil) {
		return true, l.lockedUntil.Sub(now)
	}
	if !l.lockedUntil.IsZero() {
		// El bloqueo terminó: se empieza de cero.
		l.lockedUntil = time.Time{}
		l.fails = 0
	}
	return false, 0
}

// fail registra un fallo. Devuelve true si este fallo activó el bloqueo.
func (l *limiter) fail() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails++
	if l.fails >= l.maxFails {
		l.lockedUntil = l.now().Add(l.lockFor)
		return true
	}
	return false
}

// reset borra el contador tras un acierto.
func (l *limiter) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails = 0
	l.lockedUntil = time.Time{}
}
